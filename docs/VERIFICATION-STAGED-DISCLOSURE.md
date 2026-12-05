# 两段式渐进披露：真机验证（T13）

验证对象：`index.js` 的按会话两段式披露（t11）。第一段常驻 `winps_host_test` / `winps_exec`（OneSSH 侧为 `onessh_exec` / `onessh_hosts_list`）；第一段任一工具被调用过之后，第二段才在**同一会话的下一个 step**出现。

本文件由两份独立实测合并而成，**每条都标了执行者**，方便复核：

- **captain**：在 DSH 重启后的会话里独立跑的一轮（§3.2、§4.3、§5.3、§6.3）。
- **verifier**（本文主要作者）：用 `typeof tools.<name>` + 真实调用做的结构化采样（§3.1、§4.1/4.2、§5.1/5.2、§6.1/6.2、§7），以及请 teammate `contract` 在**第二个真实会话**里代采的隔离证据（§6.4）。

## 0. 结论

| 项 | 结果 | 证据 |
| --- | --- | --- |
| 冷启动只暴露第一段 | ✅ winps 恰 2 个（`winps_host_test` / `winps_exec`），onessh 恰 2 个（`onessh_exec` / `onessh_hosts_list`） | §3.1 §3.2 |
| 调用后揭示 | ✅ 同会话下一 step 变 12 个 winps（10 正式 + 2 别名）/ 35 个 onessh | §5.1 §5.2 |
| **失败调用也揭示** | ✅ 用**非法主机名**调 `winps_exec`（本机即失败、未触达远端）后，第二段同样解锁 | §4.1 §4.2 |
| 会话隔离 | ✅ 同进程另一个真实会话（`contract`，冷）仍 2 / 2，第二段调用抛 `Not a function`；同刻我的会话已 12 / 35 | §6.4 |
| 插件间隔离 | ✅ 只揭示 winps 时，onessh 第二段仍是 ABSENT；onessh 自己调第一段后才变 35 | §5.3 §5.2 |
| 未揭示时降级路径 | ✅ 只有 `winps_exec` 可用时，`Get-Content C:\Windows\win.ini -TotalCount 3` 成功返回三行 | §7 |
| 判据说明 | 不能用 `Tool/listTools` 计数当判据——它列**注册全集**、不过滤 `when`（冷会话实测 inspect 12 / 实际 2） | §2 §8 O1 |

失败项：无。两条需要读者注意的边界：§4.3 的 **schema 层拒绝是否揭示未单独隔离**（我的非法主机名走的是 execute 内部，已证实揭示；captain 那次缺 `script` 被宿主 schema 拦下，未单独测）；§7 的**严格冷会话读文件**没有单独跑（理由见 §7 限制）。

## 1. 被测代码与进程

| 项 | 值 |
| --- | --- |
| 仓库 commit | `8d104bc` |
| `index.js` | 792 行；sha256 `0d26aaafa13338d89ede93e1fc8defcf606a16dd023eec0518367eb5db6f5190` |
| 安装副本 | `~/.dsh/profiles/web/node_modules/dsh-remote-windows-powershell/index.js`：792 行，sha256 **与仓库逐字节相同**，mtime 2026-12-05 10:39:23 |
| DSH 进程 | pid 59600，启动 2026-12-05 11:53:22（**晚于**安装，确认跑的是新代码）；captain 记录为 restart generation 42 |
| 关键代码 | L404 `const MAX_REVEALED_SESSIONS = 512`；L734 `const revealed = new Set()`；L789–790 `if (alwaysVisible) ctx.tools.register(definition) else ctx.tools.register(definition, { when: isRevealed })` |
| 宿主能力 | `when` 是 DSH 真实支持的注册选项：`@deepseek-ai/dsh-tool-agent-team`、`dsh-tool-office` 内部都用 `when: ({ agent }) => …` |
| 环境注记 | `mcp-onessh` 被 `disabled: true` 覆盖，`mcp__onessh__*` 归零；onessh 以原生插件形态出现 |

## 2. 判据：为什么看「能不能调」而不是「数几个」

`cordis_inspect_query` 的 `Tool/listTools` 返回**注册定义全集**，不应用 `when`：重启后它同时列出 winps 12 个、onessh 35 个，而当时模型实际只有 2 + 2。按 tools Service 文档，`schemas(scope, toolSet)` 省略 `toolSet` 时就是 registered-definition inspection，inspect 走的正是这条路，所以「显全集」是预期行为，不是缺陷。

**有效判据**（两侧独立收敛到同一套）：

1. PTC 里 `tools.<name>` 的绑定由当前 step 的 admitted set 生成——没被 admitted 就是 `undefined`，调用抛 `TypeError: tools.<name> is not a function`；
2. 已被 admitted 但参数不合法时，抛宿主的 `ToolCallError`（如 schema 校验、未知主机）。

两种错误语义干净可分：「不可见」vs「可见但调用失败」。本文全部用它们判定。

## 3. 用例 1 · 冷启动

### 3.1 verifier 的绑定表采样（2026-12-05T03:57:02Z，会话第一个 step）

```json
{"winps_exec":"function","winps_host_test":"function","winps_file_read":"undefined","winps_hosts_list":"undefined","winps_run":"undefined","onessh_exec":"function","onessh_hosts_list":"function","onessh_file_read":"undefined"}
```

`Object.keys(tools)` 里匹配 `/winps|onessh/` 的只有 4 个：`winps_host_test`、`winps_exec`、`onessh_exec`、`onessh_hosts_list`。

同时真实调用第二段（应被拒）：

| 调用 | 实际 |
| --- | --- |
| `tools.winps_file_read({path:'C:\\Windows\\win.ini',limit:3})` | `TypeError: tools.winps_file_read is not a function` |
| `tools.winps_hosts_list({})` | `TypeError: tools.winps_hosts_list is not a function` |
| `tools.onessh_file_read({})` | `TypeError: tools.onessh_file_read is not a function` |

**结论**：✅ 冷启动只暴露第一段，2 + 2；第二段不可见也不可调。

### 3.2 captain 的独立采样（重启后会话）

| 工具 | 可调用性 |
| --- | --- |
| `winps_exec` / `winps_host_test` | function |
| `winps_file_read` / `winps_put` | ABSENT |
| `onessh_exec` / `onessh_hosts_list` | function |
| `onessh_file_read` / `onessh_memory_list` | ABSENT |

两组独立采样一致。

## 4. 用例 2 · 非法参数调用也揭示

设计意图：揭示发生在 execute **入口**，不等成功。

### 4.1 verifier：execute 内部失败（非法主机名，未触达远端）

在仍冷的同一会话里，用故意非法的参数各调一次第一段：

| 调用 | 实际返回 |
| --- | --- |
| `winps_exec({script:"1+1", host:"nosuchhost-winps-xyz"})` | `ToolCallError`：`未知主机 "nosuchhost-winps-xyz"，可用：windows（写 /tmp/winps/config.json 可添加）` |
| `onessh_exec({host:"nosuchhost-onessh-xyz", command:"1+1"})` | `ToolCallError`：`host not authorized: nosuchhost-onessh-xyz` |

这两次都**没有**产生远端执行（第一次是本地配置查表失败，第二次是授权查表失败）。

### 4.2 verifier：下一个 step 的结果

2026-12-05T03:57:31Z（距上一步 29 秒，即相邻两个模型 step）：

```json
{"winps_count":12,
 "winps_names":["winps_hosts_list","winps_host_test","winps_host_status","winps_exec","winps_file_read","winps_file_write","winps_file_list","winps_output_read","winps_put","winps_get","winps_run","winps_hosts"],
 "onessh_count":35}
```

**结论**：✅ 两次都是失败调用，第二段照样解锁 → 「用过即揭示」成立，模型试错不会被卡在第一段。

### 4.3 captain 的对照与本文的一处边界

captain 那轮第一次调用带错参数（缺 `script`）被**宿主 schema** 拒掉，随后一次成功调用（`{script:'"reveal-test"; 2+2'}` → `exit_code:0`、`output:"reveal-test\n4"`）才揭示。因此：

- **已证实**：进到 execute 的失败（未知主机 / 未授权）会揭示。
- **未单独隔离**：被宿主 schema 在 execute 之前挡下的调用（缺必填参数）是否也揭示——那一次被后续成功调用覆盖了。若要求严格，需要另起冷会话只做一次「缺参调用」再探第二段。

## 5. 用例 3 · 揭示后第二段可用

### 5.1 verifier：真实调用

| 调用 | 实际 | 结论 |
| --- | --- | --- |
| `winps_file_read({path:'C:\\Windows\\win.ini',limit:3})` | `bytes:92`、`encoding:"utf-8"`、`has_more:true`、`content:"    1\| ; for 16-bit app support\n    2\| [fonts]\n    3\| [extensions]"`、`sha256` 回填 | ✅ 第二段真实可用 |
| `winps_hosts_list({})` | `count:1`，返回 default 主机 ssh/ps/timeout | ✅ |
| `onessh_file_read({})` | `ToolCallError: validating "arguments": required: missing properties: ["host" "path"]` | ✅ 已注册（错误来自 schema，而非「工具不存在」） |

### 5.2 verifier：onessh 侧也揭示

`onessh_exec` 被非法主机名调用后，同会话下一 step 的 onessh 绑定从 2 个变 **35 个**（`onessh_exec`、`onessh_hosts_list`、`onessh_file_*`、`onessh_grep/find`、`onessh_job_*`、`onessh_memory_*`、`onessh_key_*`、`onessh_host_*` 等全部出现）。onessh 侧行为与 winps 对称。

### 5.3 captain：只揭示 winps 时 onessh 仍 ABSENT

captain 那轮揭示后只探 winps 第二段（`winps_file_read` / `winps_put` / `winps_hosts_list` → function），而 `onessh_file_read` / `onessh_memory_list` 仍 **ABSENT**。

**结论**：✅ 两个插件各自维护会话状态，互不影响（跨插件不串门）。

## 6. 用例 4 · 会话隔离

### 6.1 verifier 侧的状态

我的会话在 §4.2 之后：winps **12** / onessh **35**。

### 6.2 为什么不能靠 inspect 判隔离

inspect 对任何会话都给全集（12 / 35），拿它比两个会话永远相同，无法证明隔离。

### 6.3 captain 的尝试与结论

captain 在自己的会话里跑 listTools 得到全集，判定「不能当隔离证据」，改用**实际调用被拒**作判据——与本文一致。

### 6.4 contract 会话代采（第二个真实会话，同进程 pid 59600）

该会话只做契约文档，全程只用 bash / read / write / agent_teams_* / cordis_inspect_*，**从未**调用 `winps_exec` 或 `winps_host_test`，因此应为冷状态：

| 探测 | 结果 |
| --- | --- |
| `typeof tools.winps_host_test` / `winps_exec` | `function` / `function` |
| 其余 10 个 winps 名字（hosts_list / host_status / file_read / file_write / file_list / output_read / put / get / run / hosts） | 全部 `undefined` |
| `typeof tools.onessh_exec` / `onessh_hosts_list` | `function` / `function` |
| `typeof tools.onessh_file_read` / `onessh_host_test` | `undefined` / `undefined` |
| 实际调用 `tools.winps_file_read({path:'C:\\Windows\\win.ini',limit:1})` | `TypeError: tools.winps_file_read is not a function`（连续两次文本一致，无远端调用） |
| 同刻 `Tool/listTools` | 仍列 12 个 winps（注册全集；该会话总工具数 260） |

对照：同一进程、同一时段，我的会话 12 / 35，他的会话 2 / 2。

**结论**：✅ 隔离成立。`revealed` 以 `agent.session.id` 为键，A 会话的揭示不泄漏给 B；B 里第二段名字是 `undefined`、调用抛 `not a function`。

## 7. 用例 5 · 未揭示状态的降级路径

**操作**（只用第一段的 exec 读文件）：

```js
tools.winps_exec({ script: "Get-Content C:\\Windows\\win.ini -TotalCount 3" })
tools.winps_exec({ script: "1+1" })
```

**实际**：

```json
{"exit_code":0,"stdout":"; for 16-bit app support\n[fonts]\n[extensions]","total_lines":3,"stdout_bytes":45,"ps_exe":"pwsh"}
{"exit_code":0,"stdout":"2"}
```

**结论**：✅ 第二段未揭示时，核心「读文件」场景用 exec 即可覆盖；披露只影响便利性，不影响可完成任务。

**限制（如实记录）**：这次读文件发生在会话已被 §4 的非法调用揭示之后。严格冷会话读文件没单独跑，原因是冷会话只有一次机会：先做第二段拒绝探测（否则无法证明冷启动），而任何第一段调用都会立即揭示。可替代的旁证是 §3.1 的绑定表——冷启动时**唯一**的文件通道就是 `winps_exec`，而该命令在本会话实测成功，同一命令在冷会话必然可用。

## 8. 观察项

- **O1 — `Tool/listTools` 不过滤 `when`。** 返回注册全集（12 / 35），与模型实际可见（2 / 2）不一致；冷会话里最干净的对照是 contract 那次：inspect 12、实际 2（总工具 260）。这是 inspect 视图语义，不是披露实现的缺陷。
- **O2 — 揭示在「下一个 step」生效，不是同一步。** 冷 step 内调用第一段，同一步里第二段仍是 `undefined`；下一 step 才有。符合 `when` 在 step preparation 求值的设计，但脚本式「边触发边用」要拆成两步。
- **O3 — 揭示粒度为「插件 × 会话」。** winps 揭示不影响 onessh（§5.3）；反过来 onessh 揭示也不影响 winps。两个插件各自持有自己的 `Set`。
- **O4 — 宿主 schema 拒绝与 execute 内失败是两条不同的路径。** 缺必填参数由宿主挡（不进 execute）；未知主机这类错误在 execute 内。前者是否揭示尚未单独验证（§4.3）。

## 9. 未覆盖与限制

1. 本会话 subagent 委派上限为 0（`AgentTeams member delegation limit (0) reached`），我无法自建会话；§6.4 的隔离证据由 teammate `contract` 在其会话代采并回报原文，我未直接在该会话执行。
2. 「插件热重载后揭示状态是否保留」未验；重启/重装等于全部重置（与新会话冷启动等价）。
3. 512 会话上限的淘汰行为未验（需 512 个真实会话；t11 已有 stub 断言）。
4. 并发会话同时揭示的竞态未验（单线程 `Set` 操作天然串行）。
5. 宿主 schema 层拒绝是否触发揭示（§4.3/O4）未单独隔离。

## 附录：原始证据来源

- verifier 的采样是运行时自省（`typeof tools.x`、`Object.keys(tools)`）加真实调用，无 mock；时间戳均为采样时 `new Date().toISOString()`。
- contract 的原始回报文本包含两次一致 `TypeError`、完整 `typeof` 表与 inspect 计数（12 / 260）。
- captain 的实测为其会话内的独立一轮，本节保留其结论与表格；他标为「交给 verifier」的四项已分别由 §4 / §5.2 / §6.4 / §7 覆盖。
