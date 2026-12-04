/**
 * dsh-remote-windows-powershell — 把 winps CLI 注册成 DSH 原生工具。
 *
 * 分工：DSH 内部走这四个原生工具，不经过 MCP；winps mcp 子命令仍然保留，
 * 给别的 MCP 客户端用。插件只依赖 node 内置模块，安装位置在哪都能加载。
 */
import { execFile } from 'node:child_process'
import { existsSync } from 'node:fs'
import path from 'node:path'
import { promisify } from 'node:util'

const runProcess = promisify(execFile)

/** Stable loader identity. */
export const name = 'tool-remote-windows-powershell'
/** Services used by these tools. */
export const inject = ['tools']

const MAX_BUFFER = 16 * 1024 * 1024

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

function normalizeText(value) {
  return String(value ?? '').replace(/\r\n/g, '\n').trimEnd()
}

function compose(stdout, stderr, exitCode) {
  const parts = []
  const out = normalizeText(stdout)
  const err = normalizeText(stderr)
  if (out) parts.push(out)
  if (err) parts.push('[stderr]\n' + err)
  parts.push('[exit=' + exitCode + ']')
  return parts.join('\n')
}

async function invoke(binary, argv, timeoutSeconds, signal) {
  const budget = Math.max(5, Number(timeoutSeconds) || 300)
  try {
    const { stdout, stderr } = await runProcess(binary, argv, {
      timeout: budget * 1000 + 15000,
      signal,
      maxBuffer: MAX_BUFFER,
    })
    return { text: compose(stdout, stderr, 0), exitCode: 0 }
  } catch (error) {
    if (error && error.name === 'AbortError') throw error
    if (error && (error.code === 'ETIMEDOUT' || error.killed)) {
      return { text: '[exit=timeout] gave up after ' + budget + 's', exitCode: 124 }
    }
    if (error && typeof error.code === 'string') {
      return { text: '[exit=error] ' + error.code + ': ' + error.message, exitCode: 127 }
    }
    const code = typeof error?.code === 'number' ? error.code : 1
    return { text: compose(error?.stdout, error?.stderr, code), exitCode: code }
  }
}

const resultShape = {
  schema: {
    type: 'object',
    additionalProperties: false,
    properties: {
      text: { type: 'string' },
      exitCode: { type: 'integer' },
    },
    required: ['text', 'exitCode'],
  },
  render: (_args, value) => [{ type: 'text', text: value.text }],
}

function hostArgs(args) {
  return args.host ? ['-m', args.host] : []
}

export function apply(ctx, config) {
  const binary = binaryOf(config)

  ctx.tools.register({
    name: 'winps_run',
    description:
      'Run PowerShell on a remote Windows host and return its output. Quoting, line breaks and non-ASCII text pass through unchanged, so no shell escaping is needed. A non-zero exit status is reported in the result instead of failing the call.',
    parameters: {
      type: 'object',
      additionalProperties: false,
      properties: {
        command: { type: 'string', description: 'PowerShell code. Multiple lines are fine.' },
        host: { type: 'string', description: 'Configured host name. Omit to use the default host.' },
        timeout: { type: 'integer', description: 'Seconds before the call gives up. Default 300.' },
        lax: {
          type: 'boolean',
          description: 'Keep going after a non-terminating error instead of stopping at the first one. Default false.',
        },
      },
      required: ['command'],
    },
    output: resultShape,
    async execute(args, exec) {
      const argv = []
      if (args.lax) argv.push('--lax')
      argv.push(...hostArgs(args))
      if (args.timeout) argv.push('-t', String(args.timeout))
      argv.push(args.command)
      return invoke(binary, argv, args.timeout, exec?.signal)
    },
  })

  ctx.tools.register({
    name: 'winps_put',
    description:
      'Upload a local file to a Windows host. The bytes are verified on arrival, and the result reports the byte count.',
    parameters: {
      type: 'object',
      additionalProperties: false,
      properties: {
        local: { type: 'string', description: 'Path of the local file to send.' },
        remote: { type: 'string', description: 'Destination on the Windows host, such as D:\\work\\a.zip.' },
        host: { type: 'string', description: 'Configured host name. Omit to use the default host.' },
        timeout: { type: 'integer', description: 'Seconds before the call gives up. Default 300.' },
      },
      required: ['local', 'remote'],
    },
    output: resultShape,
    async execute(args, exec) {
      const argv = ['put', args.local, args.remote, ...hostArgs(args)]
      if (args.timeout) argv.push('-t', String(args.timeout))
      return invoke(binary, argv, args.timeout, exec?.signal)
    },
  })

  ctx.tools.register({
    name: 'winps_get',
    description:
      'Download a file from a Windows host. The bytes are verified on arrival, and the result reports the byte count.',
    parameters: {
      type: 'object',
      additionalProperties: false,
      properties: {
        remote: { type: 'string', description: 'Path of the file on the Windows host.' },
        local: { type: 'string', description: 'Local destination path, or an existing directory.' },
        host: { type: 'string', description: 'Configured host name. Omit to use the default host.' },
        timeout: { type: 'integer', description: 'Seconds before the call gives up. Default 300.' },
      },
      required: ['remote', 'local'],
    },
    output: resultShape,
    async execute(args, exec) {
      const argv = ['get', args.remote, args.local, ...hostArgs(args)]
      if (args.timeout) argv.push('-t', String(args.timeout))
      return invoke(binary, argv, args.timeout, exec?.signal)
    },
  })

  ctx.tools.register({
    name: 'winps_hosts',
    description: 'List the Windows hosts configured for this machine, with the ssh target and PowerShell version each uses.',
    parameters: { type: 'object', additionalProperties: false, properties: {} },
    output: resultShape,
    async execute(_args, exec) {
      return invoke(binary, ['hosts'], 60, exec?.signal)
    },
  })
}
