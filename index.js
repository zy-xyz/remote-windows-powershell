/**
 * dsh-remote-windows-powershell — 把 winps CLI 的 tool 子命令注册成 DSH 原生工具。
 *
 * 分工：DSH 内部走这套原生工具，不经过 MCP；winps mcp 仍然保留，给别的 MCP 客户端用。
 * 薄封装：脚本编码、远端落 .ps1、哈希校验、行切片、截断与 artifact 落盘都在 Go 的
 * winps tool <verb> --json 里做一次，这里只负责参数检查、进程调用和文本渲染。
 *
 * 线协议（与 docs/TOOL-CONTRACT.md 一致）：
 *   winps tool <verb> --json   参数是 stdin 上的一个 JSON 对象（空 stdin 视作 {}）
 *   成功 → stdout 恰好一个 JSON 对象；远端非零退出也是成功，真实退出码在 exit_code 里
 *   本机侧失败 → 退出码非 0，stdout 写 {"error": "..."}（缺失时退回 stderr 尾部）
 *
 * 错误语义：DSH 的 isError 就是 execute 抛错——注册表捕获后把这次调用标成失败、会话继续
 * （见 dsh-tools「抛出异常或返回无效值意味着 isError」）。因此本机侧失败一律 throw；
 * 远端非零退出不 throw，照常返回结构化值。
 */
import { spawn } from 'node:child_process'
import { existsSync } from 'node:fs'
import path from 'node:path'

/** Stable loader identity. */
export const name = 'tool-remote-windows-powershell'
/** Services used by these tools. */
export const inject = ['tools']

const NL = '\n'
const CR = String.fromCharCode(13)
/** 一次调用的 stdout 上限：artifact 型负载会把整份文件带回来。 */
const MAX_OUTPUT_BYTES = 32 * 1024 * 1024
/** 在工具自己的 timeout 之外，本机再等多久才强制结束子进程。 */
const LOCAL_GRACE_MS = 30000
const DEFAULT_TIMEOUT = 300

/**
 * 二进制位置：显式配置 > WINPS_BIN > ~/workspaces/bin > 常见安装路径 > PATH 里的 winps。
 * 不写死任何人的家目录，仓库可以给别人用。
 */
function binaryOf(config) {
  if (config && typeof config.binary === 'string' && config.binary.trim()) return config.binary.trim()
  if (process.env.WINPS_BIN) return process.env.WINPS_BIN
  const candidates = [
    path.join(process.env.HOME || '', 'workspaces', 'bin', 'winps'),
    '/usr/local/bin/winps',
    '/opt/homebrew/bin/winps',
  ]
  for (const candidate of candidates) {
    if (candidate && existsSync(candidate)) return candidate
  }
  return 'winps'
}

function toolError(code, message) {
  const error = new Error(message)
  error.code = code
  return error
}

// 本机侧失败时把 CLI 的 JSON（可能带 expired / conflict / actual_sha256 等字段）挂到错误上，
// 与 MCP 侧「isError 仍给 structuredContent」的行为对齐。
function attachPayload(error, payload, verb) {
  if (payload && typeof payload === 'object') error.payload = payload
  if (verb) error.tool = verb
  return error
}

function abortError() {
  const error = new Error('工具调用被取消（signal aborted）')
  error.name = 'AbortError'
  error.code = 'ABORT_ERR'
  return error
}

/** CRLF 归一成 LF，去掉尾部空白；PowerShell 输出与 stderr 都要过这一道。 */
function normalizeText(value) {
  const text = typeof value === 'string' ? value : String(value ?? '')
  return text.split(CR).join('').trimEnd()
}

function statLine(pairs) {
  const kept = []
  for (const [key, value] of pairs) {
    if (value === undefined || value === null || value === '') continue
    kept.push(key + '=' + String(value))
  }
  return kept.join(' ')
}

function byteText(value) {
  if (typeof value !== 'number') return String(value ?? '-')
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB']
  let size = value
  let unit = 0
  while (size >= 1024 && unit < units.length - 1) {
    size = size / 1024
    unit += 1
  }
  return (unit === 0 ? String(size) : size.toFixed(1)) + ' ' + units[unit]
}

/**
 * 调一次 winps tool <verb> --json：参数走 stdin JSON（script 与 content 里可以有换行、
 * 引号和几 MiB 文本，argv 传不了），stdout 收一个 JSON 对象。
 */
function runCli(binary, verb, request, timeoutSeconds, signal) {
  return new Promise((resolve, reject) => {
    let child
    try {
      child = spawn(binary, ['tool', verb, '--json'], { stdio: ['pipe', 'pipe', 'pipe'] })
    } catch (error) {
      reject(toolError('WINPS_SPAWN_FAILED', '无法启动 ' + binary + '：' + error.message))
      return
    }

    const outChunks = []
    const errChunks = []
    let outBytes = 0
    let settled = false
    let timer

    const settle = (action, value) => {
      if (settled) return
      settled = true
      clearTimeout(timer)
      if (signal && signal.removeEventListener) signal.removeEventListener('abort', onAbort)
      action(value)
    }
    const onAbort = () => {
      child.kill('SIGKILL')
      settle(reject, abortError())
    }

    timer = setTimeout(() => {
      child.kill('SIGKILL')
      settle(reject, toolError('WINPS_LOCAL_TIMEOUT',
        '本机等待超时（' + timeoutSeconds + 's）：' + binary + ' tool ' + verb + ' --json 没有在预算内结束'))
    }, Math.max(5, timeoutSeconds) * 1000 + LOCAL_GRACE_MS)

    if (signal) {
      if (signal.aborted) {
        onAbort()
        return
      }
      signal.addEventListener('abort', onAbort, { once: true })
    }

    child.stdout.on('data', chunk => {
      outBytes += chunk.length
      if (outBytes > MAX_OUTPUT_BYTES) {
        child.kill('SIGKILL')
        settle(reject, toolError('WINPS_OUTPUT_TOO_LARGE', 'winps 输出超过 ' + MAX_OUTPUT_BYTES + ' 字节上限'))
        return
      }
      outChunks.push(chunk)
    })
    child.stderr.on('data', chunk => {
      errChunks.push(chunk)
    })
    child.on('error', error => {
      const missing = Boolean(error) && error.code === 'ENOENT'
      settle(reject, toolError(
        missing ? 'WINPS_BINARY_MISSING' : 'WINPS_SPAWN_FAILED',
        missing
          ? '找不到 winps 可执行文件：' + binary + '（用插件 config.binary、环境变量 WINPS_BIN 或 PATH 指定）'
          : '启动 winps 失败：' + (error && error.message)))
    })
    child.on('close', code => {
      settle(resolve, {
        code: typeof code === 'number' ? code : -1,
        stdout: Buffer.concat(outChunks).toString('utf8'),
        stderr: Buffer.concat(errChunks).toString('utf8'),
      })
    })

    if (child.stdin) {
      // 子进程提前退出时写入会 EPIPE；错误已经在 close/error 分支里收敛，这里只吞掉事件。
      child.stdin.on('error', () => {})
      child.stdin.end(JSON.stringify(request))
    }
  })
}

/** 从 stdout 里取那个 JSON 对象：整段优先，失败再试最后一行以 { 开头的。 */
function parseJsonObject(text) {
  if (!text) return undefined
  const attempts = [text]
  const lines = text.split(NL)
  for (let index = lines.length - 1; index >= 0; index -= 1) {
    const line = lines[index].trim()
    if (line.startsWith('{')) {
      attempts.push(line)
      break
    }
  }
  for (const attempt of attempts) {
    try {
      const value = JSON.parse(attempt)
      if (value && typeof value === 'object' && !Array.isArray(value)) return value
    } catch {
      // 换下一段再试
    }
  }
  return undefined
}

/**
 * 把一次调用的结果收敛成结构化值或工具错误。
 * 远端非零退出走成功路径（exit_code 在值里）；本机侧失败才是工具错误。
 */
function readEnvelope(verb, result) {
  const stdout = result.stdout.trim()
  const payload = parseJsonObject(stdout)
  if (payload) {
    const message = typeof payload.error === 'string' ? payload.error.trim() : ''
    if (message) {
      // 抛错也把结构化字段带上：expired / conflict / actual_sha256 这些在 MCP 侧是可取的，
      // 插件侧不该因为「错误」就全部丢掉（评审 F8）。
      throw attachPayload(toolError('WINPS_TOOL_ERROR', message), payload, verb)
    }
    return payload
  }
  const detail = [normalizeText(result.stderr), normalizeText(stdout)].filter(Boolean).join(NL)
  const head = result.code === 0
    ? 'winps tool ' + verb + ' --json 的 stdout 不是 JSON 对象'
    : 'winps tool ' + verb + ' --json 失败（退出码 ' + result.code + '）'
  const hint = NL + '这一版工具依赖 CLI 的 tool 子命令：先 winps version 确认二进制已更新，再确认它支持 tool <verb> --json（参数走 stdin JSON）。'
  throw toolError('WINPS_TOOL_PROTOCOL', head + (detail ? '：' + NL + detail.slice(0, 4000) : '') + hint)
}

// ---------------------------------------------------------------- 文本渲染
// 只做排版，不推断业务事实——所有字段都来自 CLI 的 JSON。

function renderExec(payload) {
  const parts = []
  const stdout = normalizeText(payload.stdout)
  const stderr = normalizeText(payload.stderr)
  if (stdout) parts.push(stdout)
  if (stderr) parts.push('[stderr]' + NL + stderr)
  if (payload.truncated === true) {
    const total = Number(payload.total_lines) > 0 ? '（共 ' + payload.total_lines + ' 行）' : ''
    parts.push(payload.artifact_id
      ? '[truncated] 只返回了部分行' + total + '；完整输出用 winps_output_read artifact_id=' + payload.artifact_id
      : '[truncated] 只返回了部分行' + total + '；artifact 落盘失败，完整输出不可取回')
  }
  parts.push(payload.timeout === true
    ? '[exit=timeout]'
    : '[exit=' + (payload.exit_code === undefined ? '-' : payload.exit_code) + ']')
  if (!payload.cwd) parts.push('[cwd] 未知（脚本提前退出或 raw=true）')
  return parts.join(NL)
}

function renderHosts(payload) {
  const hosts = Array.isArray(payload.hosts) ? payload.hosts : []
  const configPath = payload.config_path ? NL + '[config] ' + payload.config_path : ''
  if (hosts.length === 0) {
    return '没有配置 Windows 主机：用 WINPS_SSH=user@host，或在配置文件的 hosts 段添加一台。' + configPath
  }
  const lines = hosts.map(host => {
    const item = host && typeof host === 'object' ? host : {}
    const mark = item.default === true ? '*' : ' '
    const extra = typeof item.timeout === 'number' && item.timeout > 0 ? ' timeout=' + item.timeout : ''
    const reuse = item.reuse === false ? ' reuse=off' : ''
    return mark + ' ' + (item.name ?? '?') + '  ' + (item.ssh ?? '-') + '  ps=' + (item.ps ?? 'auto') + extra + reuse
  })
  const count = payload.count === undefined ? hosts.length : payload.count
  return lines.join(NL) + NL + '[' + count + ' 台]' + configPath
}

function renderHostTest(payload) {
  const parts = ['ok=' + (payload.ok === true ? 'true' : 'false')]
  for (const key of ['whoami', 'computer', 'powershell', 'os', 'boot_time', 'ssh_target']) {
    if (payload[key]) parts.push(key + '=' + payload[key])
  }
  if (typeof payload.elapsed_ms === 'number') parts.push('elapsed_ms=' + payload.elapsed_ms)
  const stderr = normalizeText(payload.stderr)
  // 解析字段已经覆盖探测脚本的 stdout；只有拿不到解析字段时才退回原始输出。
  if (!payload.whoami && !payload.powershell) {
    const stdout = normalizeText(payload.stdout)
    if (stdout) parts.push(stdout)
  }
  if (stderr) parts.push('[stderr]' + NL + stderr)
  if (payload.timeout === true) parts.push('[exit=timeout]')
  else if (payload.exit_code !== undefined) parts.push('[exit=' + payload.exit_code + ']')
  return parts.join(NL)
}

function renderHostStatus(payload) {
  const parts = []
  if (payload.cpu_percent !== undefined) parts.push('cpu=' + payload.cpu_percent + '%')
  if (typeof payload.mem_total_bytes === 'number') {
    const used = typeof payload.mem_free_bytes === 'number'
      ? byteText(payload.mem_total_bytes - payload.mem_free_bytes) + ' used / '
      : ''
    parts.push('mem=' + used + byteText(payload.mem_total_bytes) + ' total')
  }
  if (payload.boot_time) parts.push('boot=' + payload.boot_time)
  if (payload.ps_version) parts.push('ps=' + payload.ps_version)
  if (payload.sampled_at) parts.push('sampled_at=' + payload.sampled_at)
  if (payload.stale === true) parts.push('stale=true')
  const disks = Array.isArray(payload.disks) ? payload.disks : []
  const diskLines = disks.map(disk => {
    const item = disk && typeof disk === 'object' ? disk : {}
    return '  ' + (item.mount ?? '?') + '  free=' + byteText(item.free_bytes) + '  total=' + byteText(item.total_bytes)
  })
  const head = parts.join(' ')
  const tail = diskLines.length > 0 ? 'disks:' + NL + diskLines.join(NL) : ''
  return [head, tail].filter(Boolean).join(NL)
}

function renderContent(payload) {
  const content = normalizeText(payload.content)
  const meta = statLine([
    ['sha256', payload.sha256],
    ['bytes', payload.bytes],
    ['total_lines', payload.total_lines],
    ['offset', payload.offset],
    ['limit', payload.limit],
    ['has_more', payload.has_more === true ? 'true' : undefined],
    ['encoding', payload.encoding],
  ])
  if (!meta) return content
  return content ? content + NL + '[' + meta + ']' : '[' + meta + ']'
}

function renderEntries(payload) {
  const entries = Array.isArray(payload.entries) ? payload.entries : []
  const head = payload.path ? '[' + payload.path + ']' : ''
  const lines = entries.map(entry => {
    const item = entry && typeof entry === 'object' ? entry : {}
    const mode = item.mode || (item.is_dir === true ? 'drwx' : '-rw-')
    const size = item.is_dir === true ? '-' : String(item.bytes ?? 0)
    const when = item.mtime ? '  ' + item.mtime : ''
    const link = item.link ? ' -> ' + item.link : ''
    return mode + '  ' + size + when + '  ' + (item.name ?? '?') + link
  })
  const count = payload.count === undefined ? entries.length : payload.count
  const tail = '[' + count + ' 项' + (payload.truncated === true ? '，已截断' : '') + ']'
  return [head, lines.join(NL), tail].filter(Boolean).join(NL)
}

function renderFileWrite(payload) {
  const where = payload.path ?? ''
  if (payload.conflict === true) {
    return '[conflict] ' + where + ' 未写入：expected_sha256 与远端当前内容不一致（零写入）'
  }
  const meta = statLine([
    ['bytes', payload.bytes],
    ['sha256', payload.sha256],
    ['verified', payload.verified === true ? 'true' : 'false'],
    ['mode_applied', payload.mode_applied === true ? 'true' : undefined],
    ['non_atomic', payload.non_atomic === true ? 'true' : undefined],
  ])
  return (where ? where + ' 已写入' : '已写入') + (meta ? NL + '[' + meta + ']' : '')
}

function renderTransfer(payload) {
  const meta = statLine([
    ['bytes', payload.bytes],
    ['verified', payload.verified === true ? 'true' : 'false'],
  ])
  const where = payload.path ?? ''
  const head = where || '传输完成'
  return head + (meta ? NL + '[' + meta + ']' : '')
}

function renderValue(entry, value) {
  try {
    const text = entry.render(value && typeof value === 'object' ? value : {})
    if (typeof text === 'string' && text.trim()) return text
  } catch {
    // 渲染失败不吞结构化结果：退回原始 JSON
  }
  return JSON.stringify(value ?? null, null, 2)
}

// ---------------------------------------------------------------- 参数约束
// JSON Schema 表达不了的跨字段规则在 execute 里挡掉，其余交给 CLI（同一个 Go 实现只有一份）。

function checkExec(_args, request) {
  if (typeof request.script !== 'string' || request.script.trim() === '') {
    return 'script 不能为空：直接把要执行的 PowerShell 源码写好，不需要自己包 powershell.exe，也不需要转义'
  }
  return undefined
}

function checkFileWrite(_args, request) {
  const hasContent = typeof request.content === 'string'
  const hasLocal = typeof request.local === 'string' && request.local !== ''
  if (hasContent && hasLocal) {
    return 'content 与 local 互斥：写文本内容用 content，上传本机文件用 local（或直接用 winps_put）'
  }
  if (!hasContent && !hasLocal) {
    return '必须给 content 或 local 之一：文本用 content，二进制与大文件走 winps_put 或 local'
  }
  return undefined
}

// ---------------------------------------------------------------- 两段式披露
// 常驻只有「验主机」和「执行命令」两个工具；本会话用过其中任意一个之后，
// 其余工具才在下一个 step 出现。目的是把常驻的工具表压到最小。

/** 第一段（常驻）的工具：host_test 验环境、exec 干活。 */
const STAGE_ONE_TOOLS = new Set(['winps_host_test', 'winps_exec'])
/** 已揭示会话的上限；超了淘汰最旧的 id（残留 id 无害，只是别无限增长）。 */
const MAX_REVEALED_SESSIONS = 512

/**
 * 揭示状态以会话 id 为键：同一个会话在不同 step 未必是同一个 Session 实例，
 * 所以不能用对象做 WeakSet 的 key。拿不到字符串 id 时返回 undefined。
 */
function sessionIdOf(agent) {
  try {
    const session = agent && agent.session
    const id = session ? session.id : undefined
    return typeof id === 'string' && id !== '' ? id : undefined
  } catch {
    return undefined
  }
}

// ---------------------------------------------------------------- 工具表

const HOST_PARAM = {
  type: 'string',
  description: 'Host name from winps_hosts_list; omit for the default. An unknown name is an error, never a guess.',
}

const TIMEOUT_PARAM = {
  type: 'integer',
  description: 'Seconds before giving up (default 300, clamped to 1-600). Timing out is a result, not an error: timeout=true, exit_code=-1.',
}

const TOOLS = [
  {
    tool: 'winps_hosts_list',
    verb: 'hosts_list',
    timeout: 60,
    description: 'List the Windows hosts configured on this machine, with the SSH target, PowerShell mode, timeout and which one is the default. Call it first: every other winps tool takes a host name from this list. Hosts are not probed for liveness here because each probe would open its own SSH connection; use winps_host_test when you need current state. An empty configuration is a normal result, not an error.',
    parameters: { type: 'object', additionalProperties: false, properties: {} },
    render: renderHosts,
  },
  {
    tool: 'winps_host_test',
    verb: 'host_test',
    timeout: 60,
    description: 'Check one Windows host end to end: SSH reachability, the account it lands as (whoami), computer name, PowerShell version, OS caption and boot time. Read-only, so a green result proves only that read-only commands work. Use it before trusting a new host and as the first step when a command fails in an unexpected way; ok=false names the step that failed. This session starts with only winps_host_test and winps_exec on offer: once either one runs, the other winps tools (hosts_list, host_status, file_read, file_write, file_list, output_read, put, get) become available too.',
    parameters: {
      type: 'object',
      additionalProperties: false,
      properties: { host: HOST_PARAM },
    },
    render: renderHostTest,
  },
  {
    tool: 'winps_host_status',
    verb: 'host_status',
    timeout: 120,
    description: 'Report CPU load, memory usage, boot time and per-drive free space for a Windows host. fresh=false returns the sample this machine cached during an earlier call, marked stale once it is older than 60 seconds, and falls back to a live sample when no cache exists; fresh=true always samples now. Read-only. Process lists and network throughput are not part of this tool, use winps_exec for those.',
    parameters: {
      type: 'object',
      additionalProperties: false,
      properties: {
        host: HOST_PARAM,
        fresh: {
          type: 'boolean',
          description: 'true = sample the host now (one CIM query, tens of milliseconds to a few seconds); false = reuse the last cached sample. Default false.',
        },
      },
    },
    render: renderHostStatus,
  },
  {
    tool: 'winps_exec',
    verb: 'exec',
    timeout: DEFAULT_TIMEOUT,
    check: checkExec,
    description: 'Run PowerShell on a remote Windows host and return stdout, stderr and the remote exit code. The script is transferred as UTF-16 base64, so quotes, line breaks, dollar signs, percent signs and non-ASCII text need no escaping: write PowerShell exactly as you would run it locally. A non-zero remote exit code is a normal result, not a tool failure. Output beyond max_lines is cut with the full text kept aside for winps_output_read. Everything must finish inside timeout (max 600s), so long-running work belongs in a scheduled task rather than here. This session starts with only winps_exec and winps_host_test on offer: the first call to either one also unlocks the remaining winps tools (hosts_list, host_status, file_read, file_write, file_list, output_read, put, get).',
    parameters: {
      type: 'object',
      additionalProperties: false,
      properties: {
        script: {
          type: 'string',
          description: 'PowerShell source to run. Multi-line is fine and the text is passed through verbatim. Required and must not be empty.',
        },
        host: HOST_PARAM,
        cwd: {
          type: 'string',
          description: 'Remote directory to switch to before the script runs (Set-Location). Default: the account home. A missing directory is an error, never a silent fallback.',
        },
        timeout: TIMEOUT_PARAM,
        lax: {
          type: 'boolean',
          description: 'false = set $ErrorActionPreference to Stop so the script halts on the first non-terminating error; true = keep the remote default and run to the end. Default false.',
        },
        max_lines: {
          type: 'integer',
          description: 'Lines of output to return. Default 200, max 5000. Anything beyond is dropped and kept as artifact_id.',
        },
        tail: {
          type: 'boolean',
          description: 'false = keep the first max_lines lines; true = keep the last max_lines lines. Default false.',
        },
        ps: {
          type: 'string',
          enum: ['auto', 'ps7', 'ps5'],
          description: 'PowerShell to use on the host. auto probes for pwsh and falls back to powershell.exe; ps7 or ps5 forces one. Default auto.',
        },
        raw: {
          type: 'boolean',
          description: 'true = skip the injected preamble and the exit-code shim, so exit_code only reflects the SSH layer. Default false; only for deliberately bare runs.',
        },
      },
      required: ['script'],
    },
    render: renderExec,
  },
  {
    tool: 'winps_file_read',
    verb: 'file_read',
    timeout: 60,
    description: 'Read a text file on a Windows host and return it with right-aligned line numbers plus the SHA-256 of the whole file, which you can pass back as expected_sha256 to winps_file_write. Decoding is UTF-8; a BOM is stripped and reported. A missing path, a directory, a binary file (NUL byte present) or a file over 4 MiB is a tool error that names the alternative (winps_file_list or winps_get). Read-only.',
    parameters: {
      type: 'object',
      additionalProperties: false,
      properties: {
        path: {
          type: 'string',
          description: 'Remote path: drive path, forward slashes or UNC. Relative paths resolve against the account home. No tilde expansion (Windows has none). Required.',
        },
        host: HOST_PARAM,
        offset: {
          type: 'integer',
          description: 'First line to return, 1-based. Default 1; values below 1 are treated as 1.',
        },
        limit: {
          type: 'integer',
          description: 'Lines to return. Default 500, max 5000.',
        },
        timeout: {
          type: 'integer',
          description: 'Local wait budget in seconds. Default 60, min 1, max 600.',
        },
      },
      required: ['path'],
    },
    render: renderContent,
  },
  {
    tool: 'winps_file_write',
    verb: 'file_write',
    timeout: DEFAULT_TIMEOUT,
    check: checkFileWrite,
    description: 'Write a whole text file on a Windows host, either from content or by uploading local, then verify it: the SHA-256 is recomputed on the Windows side and compared with the local value. Pass expected_sha256 for optimistic locking; a mismatch writes nothing and reports conflict=true. Parent directories are not created unless create_parents is true, so a typo cannot scatter directories. The write is staged and moved into place, with non_atomic=true when the target filesystem cannot overwrite by rename. For binary or very large files use winps_put instead.',
    parameters: {
      type: 'object',
      additionalProperties: false,
      properties: {
        path: {
          type: 'string',
          description: 'Remote destination path. Required. A missing parent directory is an error unless create_parents is true.',
        },
        content: {
          type: 'string',
          description: 'Whole file content as text, written UTF-8 without BOM and with line endings kept as given. Mutually exclusive with local.',
        },
        local: {
          type: 'string',
          description: 'Local file to upload and install as the target file. Mutually exclusive with content; the channel for large or binary payloads.',
        },
        host: HOST_PARAM,
        mode: {
          type: 'string',
          description: 'Linux-style octal mode such as 0600 or 0644. Windows has no POSIX mode: 0600 restricts the file to the current account, other values are ignored and reported as mode_applied=false. Default: not set.',
        },
        expected_sha256: {
          type: 'string',
          description: 'Optimistic lock: the write is refused (zero writes, conflict=true) when the current remote SHA-256 differs. Take the value from winps_file_read.',
        },
        create_parents: {
          type: 'boolean',
          description: 'true = create missing parent directories before writing. Default false.',
        },
        timeout: TIMEOUT_PARAM,
      },
      required: ['path'],
    },
    render: renderFileWrite,
  },
  {
    tool: 'winps_file_list',
    verb: 'file_list',
    timeout: 60,
    description: 'List one directory on a Windows host: name, size, a pseudo POSIX mode, UTC mtime, whether it is a directory and the symlink target. Directories come first, then names in order. Not recursive: run Get-ChildItem -Recurse through winps_exec when you need a tree. Exceeding limit is an error that reports the real count instead of silently truncating. Real Windows permissions live in the ACL, read them with Get-Acl through winps_exec.',
    parameters: {
      type: 'object',
      additionalProperties: false,
      properties: {
        path: {
          type: 'string',
          description: 'Remote directory to list. Default: the account home. A path that is not a directory is an error.',
        },
        host: HOST_PARAM,
        limit: {
          type: 'integer',
          description: 'Maximum entries. Default 500, max 1000; more entries than this is an error, not a truncation.',
        },
        timeout: {
          type: 'integer',
          description: 'Local wait budget in seconds. Default 60, min 1, max 600.',
        },
      },
    },
    render: renderEntries,
  },
  {
    tool: 'winps_output_read',
    verb: 'output_read',
    timeout: 30,
    description: 'Read the full output that winps_exec kept aside after cutting it to max_lines. Supports line paging and a regular expression filter applied before paging, so total_lines counts matching lines. Artifacts stay on this machine for 7 days; the original command is never re-run, so an expired artifact must be executed again. Reads only winps artifacts, never arbitrary local files.',
    parameters: {
      type: 'object',
      additionalProperties: false,
      properties: {
        artifact_id: {
          type: 'string',
          description: 'The artifact_id returned by winps_exec. Required; a value that does not match the artifact name format is an error rather than a fuzzy match.',
        },
        offset: {
          type: 'integer',
          description: 'First line to return, 1-based. Default 1.',
        },
        limit: {
          type: 'integer',
          description: 'Lines to return. Default 200, max 5000.',
        },
        grep: {
          type: 'string',
          description: 'Go regular expression; only matching lines are returned and paging applies to the matches.',
        },
      },
      required: ['artifact_id'],
    },
    render: renderContent,
  },
  {
    tool: 'winps_put',
    verb: 'put',
    timeout: DEFAULT_TIMEOUT,
    description: 'Upload a local file to a Windows host and verify the byte count on arrival. A remote path that is an existing directory receives the original file name. This is the channel for binaries and large files; winps_file_write handles text content and also verifies a SHA-256. The byte count is the only check here.',
    parameters: {
      type: 'object',
      additionalProperties: false,
      properties: {
        local: {
          type: 'string',
          description: 'Local file to send. Must be a file. Required.',
        },
        remote: {
          type: 'string',
          description: 'Destination on the Windows host, such as D:/work/a.zip. An existing directory receives the original file name. Required.',
        },
        host: HOST_PARAM,
        timeout: TIMEOUT_PARAM,
      },
      required: ['local', 'remote'],
    },
    render: renderTransfer,
  },
  {
    tool: 'winps_get',
    verb: 'get',
    timeout: DEFAULT_TIMEOUT,
    description: 'Download a file from a Windows host to this machine and verify the byte count. A local path that is an existing directory receives the remote file name. The remote side is staged through the account home first, so a file another process holds open still transfers. Directories are not supported: compress them first. Hash verification is left to the caller because large files make it expensive.',
    parameters: {
      type: 'object',
      additionalProperties: false,
      properties: {
        remote: {
          type: 'string',
          description: 'Remote file path. Must be a file, not a directory. Required.',
        },
        local: {
          type: 'string',
          description: 'Local destination path, or an existing directory to receive the remote file name. Required.',
        },
        host: HOST_PARAM,
        timeout: TIMEOUT_PARAM,
      },
      required: ['remote', 'local'],
    },
    render: renderTransfer,
  },
  {
    tool: 'winps_run',
    verb: 'exec',
    timeout: DEFAULT_TIMEOUT,
    check: checkExec,
    description: 'Deprecated: use winps_exec. Identical behaviour; the command parameter is passed as winps_exec script. Kept so prompts written against the older name keep working for one release.',
    parameters: {
      type: 'object',
      additionalProperties: false,
      properties: {
        command: {
          type: 'string',
          description: 'PowerShell source to run; maps to winps_exec script. Multi-line is fine. Required.',
        },
        host: HOST_PARAM,
        timeout: TIMEOUT_PARAM,
        lax: {
          type: 'boolean',
          description: 'false = halt on the first non-terminating error, true = run to the end. Default false.',
        },
      },
      required: ['command'],
    },
    build(args) {
      return { script: args.command, host: args.host, timeout: args.timeout, lax: args.lax }
    },
    render: renderExec,
  },
  {
    tool: 'winps_hosts',
    verb: 'hosts_list',
    timeout: 60,
    description: 'Deprecated: use winps_hosts_list. Same listing, kept so prompts written against the older name keep working for one release.',
    parameters: { type: 'object', additionalProperties: false, properties: {} },
    render: renderHosts,
  },
]

export function apply(ctx, config) {
  const binary = binaryOf(config)
  /** 已经用过第一段工具的会话 id。进程内状态，不持久化。 */
  const revealed = new Set()

  const reveal = (id) => {
    if (id === undefined) return
    // 重新插入，让最近用过的会话排在末尾，淘汰时从最旧的开始
    revealed.delete(id)
    revealed.add(id)
    while (revealed.size > MAX_REVEALED_SESSIONS) {
      const oldest = revealed.values().next().value
      revealed.delete(oldest)
    }
  }

  /**
   * 第二段的 when。这个回调抛错会让整个 step preparation 失败，
   * 所以任何异常都按「还没揭示」处理。
   */
  const isRevealed = (context) => {
    try {
      const id = sessionIdOf(context && context.agent)
      return id !== undefined && revealed.has(id)
    } catch {
      return false
    }
  }

  for (const entry of TOOLS) {
    const alwaysVisible = STAGE_ONE_TOOLS.has(entry.tool)
    const definition = {
      name: entry.tool,
      description: entry.description,
      parameters: entry.parameters,
      output: {
        // 结构化值就是 CLI 的那个 JSON 对象（等价于 MCP 的 structuredContent）；
        // 根开成无约束对象，免得 CLI 增删字段时被注册表判成输出不合法。
        schema: {
          type: 'object',
          description: entry.tool + ' 的结构化结果，字段与 docs/TOOL-CONTRACT.md 的返回字段一致。远端非零退出仍然出现在这里，看 exit_code。',
        },
        render: (_args, value) => [{ type: 'text', text: renderValue(entry, value) }],
      },
      async execute(args, exec) {
        // 「用过就揭示」：入口即标记，不等结果——命令报错或参数被拒也要解锁第二段。
        if (alwaysVisible) reveal(sessionIdOf(exec && exec.agent))
        const input = args && typeof args === 'object' ? args : {}
        const request = typeof entry.build === 'function' ? entry.build(input) : { ...input }
        const problem = typeof entry.check === 'function' ? entry.check(input, request) : undefined
        if (problem) throw toolError('WINPS_ARGS_INVALID', problem)
        const declared = Number(request.timeout)
        const budget = declared > 0 ? declared : entry.timeout
        const result = await runCli(binary, entry.verb, request, budget, exec && exec.signal)
        return readEnvelope(entry.verb, result)
      },
    }
    // 第一段常驻；其余注册时挂 when，本会话用过第一段才在下一个 step 出现。
    if (alwaysVisible) ctx.tools.register(definition)
    else ctx.tools.register(definition, { when: isRevealed })
  }
}
