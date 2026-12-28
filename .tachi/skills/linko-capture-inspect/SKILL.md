---
name: linko-capture-inspect
description: 用 linko capture / inspect 抓 HTTPS 流量并离线分析 .linko.jsonl 录制：capture 的指定 CLI 启动模式（-- <cmd>，进程级隔离 + 自动接力上游代理）、全局 sudo 模式与 --server 附着模式，--for/--host/--upstream/脱敏参数与标准流程，inspect 的列表/--event/--conversations/--conversation/--stats 模式、过滤参数、--json 与 --max-body 截断。
tags:
    - linko
    - capture
    - inspect
    - debug
    - mitm
---

# Linko capture / inspect 使用指南

用于抓 HTTPS 流量、分析录制的 `.linko.jsonl` 文件。所有命令：结果走 stdout，日志/进度走 stderr；成功退出码 0，失败 1；`--json` 输出单个 JSON 对象便于解析。

## capture：有边界的抓包会话

一条命令完成：起临时 MITM 代理（或连已有服务）→ 等就绪 → 运行目标命令或抓指定时长 → 停掉并还原防火墙 → 保存 `.linko.jsonl` + 打印摘要。

### 三种模式

- **指定命令模式（`-- <command> [args...]`，agent 首选）**：需要 sudo。只针对本次启动的命令及其子进程做隔离拦截（不改系统代理、不踢断宿主机其他连接），自动切回普通用户身份运行，自动接力当前上游代理（如 macOS 系统代理 `127.0.0.1:7890`）并自动注入证书信任环境变量。命令结束即自动收尾保存，不能和 `--server` 同时使用。
- **全局独立模式（不带命令，默认）**：自己起代理和全局防火墙重定向，需要 sudo。admin server 不启动。
- **附着模式（`--server URL`）**：连接已经在运行的 linko 管理接口（默认 `http://localhost:9810`），不需要 sudo、不动防火墙。只录连上之后的新流量（`live=1`），之前的事件不会录进去。

### 参数

| 参数 | 说明 |
|---|---|
| `-- <cmd> [args...]` | 指定要启动并抓取的 CLI 命令及其参数（放参数最后） |
| `--for 30s` | 指定命令模式下为**最长超时上限**（命令提前结束即退出，超时终止整个子进程组）；全局/附着模式下为采集时长（不给 = 抓到 Ctrl+C，**全局/附着模式 agent 必须显式给**） |
| `--host a.com,*.b.com` | 只 MITM 这些域名，支持 `*.example.com`；不传 = 所有 HTTPS |
| `--upstream URL` | 上游代理（如 `http://127.0.0.1:7890`、`socks5://127.0.0.1:7891`；`none`/`direct` 强制直连）。指定命令模式下默认按 `环境变量 → macOS 系统代理 → 直连` 自动检测 |
| `-o/--output` | 录制文件路径，默认 `linko-capture-<时间戳>.linko.jsonl`（sudo 下会自动 chown 回普通用户） |
| `--raw` | 保留敏感头原文；默认脱敏（`Authorization`、`cookie`、`x-api-key` 等变成 `***`） |
| `--server URL` | 附着到运行中的 linko，见上（不可与 `-- <cmd>` 同时用） |
| `--json` | 摘要输出单个 JSON 对象到 stdout；指定命令模式下目标命令的 stdout/stderr 会收进 JSON 的 `command` 字段，不污染 stdout |
| `--log-level` | stderr 日志级别，默认 `warn` |

### 标准流程（agent 用）

#### 方式 A：抓指定 CLI 命令（推荐，单条命令同步完成）

```bash
sudo linko capture --for 30s -o /tmp/run.linko.jsonl --json -- agy --no-server usage
```

1. 同步执行即可，不需要后台拉起或轮询 `capture ready`；建议加上 `--for` 作为超时兜底。
2. 直接解析 stdout 的 JSON：包含 `file`、`upstream`、`requests`、`hosts`、`conversations`，以及 `command`（`argv`、`exit_code`、`timed_out`、`duration_ms`、`stdout`、`stderr`）。
3. 即使目标命令非 0 退出或超时，录屏文件和摘要仍会完整保存。
4. 如目标 CLI 默认复用后台常驻进程（例如 `agy` 默认连后台共享服务），需加独立运行参数（如 `agy --no-server ...`），否则后台旧进程发出的请求不在本次抓包范围内。

#### 方式 B：全局或附着模式（抓已运行进程 / 桌面应用时用）

capture 会阻塞到时间窗结束，所以**触发被测请求要在它运行期间并发做**：

1. 后台启动 capture，stdout/stderr 重定向到文件，例如：
   `sudo linko capture --for 10s --host api.example.com -o /tmp/run.linko.jsonl --json > /tmp/summary.json 2> /tmp/capture.err`
2. 等 stderr 里出现 `capture ready`（代理和防火墙规则已就绪）再触发请求。
3. 触发请求。客户端必须信任 Linko CA，否则用跳过校验的方式：`curl -k https://...`，或 `NODE_TLS_REJECT_UNAUTHORIZED=0 ...`。
4. 等 capture 退出（`--for` 到点或 Ctrl+C），读 `/tmp/summary.json` 和 `/tmp/run.linko.jsonl`。

### 注意事项

- 全局模式只抓 HTTPS（443）；指定命令模式同时接管子进程的代理环境变量（HTTP/HTTPS）与底层直连 HTTPS（443），`--host` 之外的域名不会被 MITM，不会出现在录制里。
- 指定命令模式会自动注入合并了系统根证书与 Linko CA 的临时证书包环境变量（`SSL_CERT_FILE`、`NODE_EXTRA_CA_CERTS`、`REQUESTS_CA_BUNDLE`、`CURL_CA_BUNDLE` 等），常见 CLI 无需手动 `-k`；若目标程序忽略证书环境变量，仍需在系统信任 Linko CA。
- 客户端协商 HTTP/2 时会强制降级 HTTP/1.1（stderr 可能有对应 WARN），属正常行为。
- 录制文件里敏感头默认已脱敏成 `***`，无法还原；需要看原始鉴权信息时用 `--raw` 重抓，且不要把原始头打印进上下文。
- 独立模式依赖 Linko CA 已存在（不存在会自动生成）；进程被 SIGKILL 可能残留防火墙规则或隔离目录，用 `sudo linko cleanup` 清理。
- 时间轴原点（`offset_ms`）是**第一条事件**写入的时刻，不是启动 capture 的时刻；起始空闲时间不会出现在文件里。
- 摘要 JSON 字段：`file`, `masked`, `duration_ms`, `upstream`（可选）, `events_total`, `requests`, `hosts`, `status_codes`, `conversations`, `command`（指定命令模式，含 `argv`, `exit_code`, `timed_out`, `duration_ms`, `stdout`, `stderr`）。

## inspect：离线读取录制文件

不需要运行代理，不需要 sudo。

```bash
linko inspect <file.linko.jsonl> [mode] [filters] [--json] [--max-body N]
```

### 输出模式（互斥，最多选一个）

- 默认：一行一个请求的紧凑列表（OFFSET、METHOD、TARGET、STATUS、LATENCY、SIZE、ID）。
- `--web`：启动纯只读本地网页界面查看录制内容（不启代理、不需要 sudo，默认 `127.0.0.1:9810` 冲突自动换端口，支持 `--addr` 和 `--no-open`）。
- `--event <id>`：单条请求的完整请求/响应 headers 和 body（ID 取自列表最后一列）。
- `--conversations`：列出 LLM 会话（ID、模型、状态、消息数、token、时间跨度）。
- `--conversation <id>`：还原一个会话的全部消息（角色、正文、thinking、工具调用、工具结果）。
- `--stats`：聚合统计（请求数、按 host、状态码/状态类、会话数、消息数、token、模型）。

### 过滤参数（所有模式通用，LLM 模式只支持后三项）

- `--host`：host 过滤，支持 `*.example.com`
- `--method GET,POST`
- `--status 200,4xx,5xx`（状态码或状态类）
- `--path <正则>`：匹配请求路径
- `--grep <文本>`：不区分大小写，搜 URL、headers、body；LLM 模式搜会话 ID、模型和消息内容
- `--since 2s` / `--until 10s`：相对录制原点的偏移（也接受裸数字 = 毫秒）

`--conversations` / `--conversation` 模式下带 `--host/--method/--status/--path` 会报错。

### 其他

- `--json`：结构化输出。列表模式下是精简条目（不含 body）；`--event` 和 `--conversation` 模式含完整字段，并用 `body_truncated` / `truncated` 标记截断。
- `--max-body N`：正文/消息内容最大输出字节数，默认 4096，`0` = 不限；文本模式会显示 `showing N of M bytes`。
- `--conversation <id>` 支持唯一前缀匹配。
- 未完成的流式响应消息会标 `in_progress`（文本里是 `(streaming, incomplete)`），内容由增量 token 拼出。

### 推荐用法

- 先看列表确认时间范围和目标请求 ID：`linko inspect f.linko.jsonl`（可加 `--host/--status` 过滤）。
- 再看单条细节：`linko inspect f.linko.jsonl --event <id> --json`。
- 排查 LLM 调用：`linko inspect f.linko.jsonl --conversations` 找会话 ID，再 `--conversation <id> --json`。
- 不要把整个 `.linko.jsonl` 直接读进上下文，文件很大；用过滤和 `--max-body` 控制输出。
