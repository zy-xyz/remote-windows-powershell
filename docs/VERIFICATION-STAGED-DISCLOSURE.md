# 两段式披露验证（captain 独立执行）

环境：DSH 重启后（generation 42），插件均从 GitHub/本地目录安装的两段式版本；
`mcp-onessh` 已被 `disabled: true` 覆盖，`mcp__onessh__*` 归零。

## 判据说明（重要）

`cordis_inspect_query` 的 `Tool/listTools` **不按 when 过滤**：重启后它仍列出 winps 12 个、onessh 35 个。
按 tools Service 文档，`schemas(scope, toolSet)` 省略 `toolSet` 时是「registered-definition inspection」，
inspect 走的正是这条路，所以显全集是预期行为，不能拿它判断披露是否生效。

**有效判据**：当前 step 里该工具是否可调用（PTC 的 `tools.xxx` 绑定由 step 的 admitted set 生成），
以及真实调用第二段工具是否被拒。

## 实测

### 1. 冷启动（未调用任何第一段工具）

| 工具 | 可调用性 |
|---|---|
| winps_exec / winps_host_test | function（可调） |
| winps_file_read / winps_put | ABSENT（不可调） |
| onessh_exec / onessh_hosts_list | function |
| onessh_file_read / onessh_memory_list | ABSENT |

### 2. 调用一次 winps_exec

第一次带错参数（缺 `script`）被拒 → 第二次 `{script: '"reveal-test"; 2+2'}` 成功：
`{"cwd":"C:\\Users\\zy","exit_code":0,"output":"reveal-test\n4",...}`

下一次 step 再探：

| 工具 | 可调用性 | 变化 |
|---|---|---|
| winps_file_read / winps_put / winps_hosts_list | function | **已揭示** |
| onessh_file_read / onessh_memory_list | ABSENT | **未揭示**（插件间隔离） |

### 3. 结论

- 第一段常驻、第二段按会话揭示：**成立**
- 揭示在「用过」之后的下一个 step 生效：**成立**
- 两个插件各自维护会话状态，互不影响：**成立**
- `when` 未生效时工具会出现在 step 的可调集里，因此「不可调」即证明被过滤：**判据可靠**

## 未覆盖（交给 verifier）

- 另起独立会话（B）调第二段是否被拒（会话间隔离）
- 非法参数是否同样揭示（本次第一次就带错参数，未单独隔离该变量）
- 未揭示状态下用 `exec` 走降级路径（读文件/列目录）
- onessh 侧的揭示（本次只揭示 winps，onessh 侧行为对称，未单独触发）
