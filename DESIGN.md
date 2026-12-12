# kcp-file-sender 技术方案（重写版）

> 状态：待评审
> 依据：旧版 `README.md` / `main.go` 的能力基线，`../SANDBOX.md` 的构建约束
> 定位：**当作一个全新的服务设计，不兼容旧版的字节流协议与命令行行为**

---

## 0. 一页摘要

| 维度 | 旧版 | 新版 |
|---|---|---|
| 生命周期 | 服务一个客户端后进程退出 | 常驻，多客户端并发 |
| 准入 | 无认证、明文 UDP | token 派生 AES-256-GCM 密钥，**加密即准入** |
| 路径 | 只给序号 | 单根 jail，`ls` 支持按目录浏览 |
| 交互 | 一次性选号 | SSH 式：启动 → 执行指令 → 退出 |
| 传输 | 串行 | 串行（并行实测无收益） |
| 离线下载 | 无 | `wget <url>`：异步抓取 + 进度条 + 完成后自动回传 |
| 行为保留 | 落盘扁平、断点续传 | **落盘扁平（特性）、断点续传** |

### 0.1 本稿相对上一稿的删减

按评审结论，以下内容全部删除：

- v1 协议兼容、magic 嗅探、`protocol_mismatch` 升级路径
- 客户端保留目录结构（恢复 `filepath.Base` 扁平落盘）
- HMAC 挑战应答、nonce 防重放、时钟窗、认证失败退避
- `PING`/`PONG` 保活、断线自动重连
- 并行下载、多会话、多行进度表
- 文件索引缓存、TTL、分页、陈旧快照
- 离线任务持久化（`jobs.json` / 状态目录）
- 代理支持、非 HTTP(S) 协议
- 逐段符号链接校验、`openat`/`O_NOFOLLOW`、Windows 保留名、客户端侧 jail
- 上一稿的 43 个命令行参数砍到 7 个

代价是能力收窄，收益是**代码量约为上一稿的 55%**，且没有为了「假设的恶意客户端」付出复杂度。

---

## 1. 范围

### 1.1 做

1. 服务端常驻：Accept 循环、并发会话、连接限额、15 分钟读超时回收、SIGINT/SIGTERM 优雅退出。
2. token 准入：`scrypt` 派生密钥，AES-256-GCM 加密整条 UDP 流；错误 token 无法建立会话。
3. 单根 jail 的服务端路径校验（拒绝 `..`、绝对路径、软链逃逸、非普通文件）。
4. 帧协议：8 字节定长头，控制帧 JSON、数据帧裸字节，带版本号。
5. 服务端 `ls`：递归列目录、按最小大小过滤、序号编号、5000 条上限。
6. 客户端 REPL：`ls` / `get` / `wget` / `help` / `quit`，保留旧版选择语法与进度条。
7. 串行下载、`.kfs-part` 断点续传、流式 SHA-256 校验。
8. 离线下载：`wget <url>` 提交 → 服务端异步抓取 → 进度条 → 自动回传；任务内存态、跨客户端重连可见。
9. SSRF 最小防护；仅 `http://` / `https://`；显式禁用代理。
10. 关键操作日志：客户端 IP、`ls`/`get`/`wget`/`shutdown` 等，写入当前目录 `kfs.log`，每次启动清空。
11. `shutdown` 指令：客户端可远程关闭服务端，用于临时下线、缩小攻击面。
12. 单元 + 端到端测试、`scripts/env.sh`、Makefile、README 重写。

### 1.2 不做

- 客户端上传、服务端删除/改名
- 多用户账号、按目录权限、审计日志
- 并行下载、速率限制、TCP 承载（KCP-over-TCP）
- 离线任务持久化（服务端重启后历史丢失）
- 代理、`ftp://` / `file://` / `magnet:` 等
- 客户端保留目录结构
- 旧版协议兼容
- 应用层保活、自动重连

---

## 2. 已确认决策

| 编号 | 决策 |
|---|---|
| D1 | 抛弃旧版兼容，按新服务设计 |
| D2 | 客户端落盘**保持扁平**（`filepath.Base`），这是特性不是缺陷 |
| D3 | 校验集中在服务端，只做基本校验；不按「存在恶意客户端」设计 |
| D4 | 不做保活；客户端按需启动、执行、退出；服务端等待指令的读超时 **15 分钟**；客户端退出前发 `BYE` |
| D5 | 下载串行，不做并行 |
| D6 | 客户端命令只有 `ls` / `get` / `wget`（+ `help` / `quit`），无 `cd` / `find` |
| D7 | 绝大多数参数写死为常量，只暴露 7 个命令行参数 |
| D8 | 离线下载不支持代理，只接受 `http://` 与 `https://` 链接 |
| D9 | 离线任务**不持久化**，纯内存 |
| D10 | 保留最小 SSRF 防护 |
| D11 | `get` 增加批次内同名检测 |

---

## 3. 架构

### 3.1 进程模型

单二进制、两种模式，沿用旧版「`-server` 非空即客户端」的判定：

```
kcp-file-sender -path /data/files -token-file /etc/kfs/token
kcp-file-sender -server 1.2.3.4 -token-file ~/.kfs-token -out ./dl
```

服务端 goroutine 拓扑：

```
main
├── acceptLoop                <- Lis.AcceptKCP()，受 max-conn 信号量约束
│   └── sessionHandler × N    <- 单连接单活跃操作，串行处理帧
├── offline.Manager
│   ├── 任务表（内存 map + 互斥）
│   └── worker × 2            <- HTTP 抓取、写 .kfs-part、进度更新
└── signalHandler             <- SIGINT/SIGTERM → 关闭 listener → 取消任务 → 等 15s
```

**没有**索引服务、认证服务、任务持久化。

客户端进程：一条 KCP 会话 + 一个 REPL；退出即进程结束。

### 3.2 代码结构

```
kcp-file-sender/
├── main.go                  # flag 解析、模式分发、版本常量
├── internal/
│   ├── kcpcfg/              # BlockCrypt 构造、KCP 参数常量、MTU 校验
│   ├── protocol/            # 帧头/帧类型/编解码/错误码
│   ├── vault/               # jail 根、路径校验、安全打开
│   ├── server/              # listener、session、ls、文件发送
│   ├── offline/             # 任务、调度、抓取、SSRF、文件名清洗
│   ├── client/              # 连接、REPL、命令解析、传输
│   └── ui/                  # 进度条、表格、humanSize、选择语法解析
├── scripts/env.sh
├── Makefile
├── DESIGN.md
└── README.md
```

`internal/ui` 承接旧版 `main.go` 里的 `printProgress` / `humanSize` / `parseSelection`，这三块逻辑原样复用。

---

## 4. 协议

### 4.1 帧格式

```
+--------+---------+--------+----------------+-------------------+
| magic  | version |  type  |  length (4B BE)|  payload[length]   |
| 2B 'K' |   1B    |   1B   |                |                    |
| 'F'    |         |        |                |                    |
+--------+---------+--------+----------------+-------------------+
```

- 固定头 **8 字节**；`length` 上限 2 MiB，越界直接断连。
- 控制帧 payload 为 UTF-8 JSON；数据帧为原始字节。
- 控制帧用 JSON 的理由：控制路径 QPS 很低（每文件几条），换来的「加字段不改编解码」更值钱；数据帧不走 JSON，没有额外开销。
- 协议版本从 `1` 开始。旧版的隐式字节流不视为协议版本，不做兼容。
- 版本不匹配：能解析出帧头则回 `ERROR{protocol_mismatch}` 再关闭，否则直接关闭并记日志。

### 4.2 帧类型

| code | type | 方向 | payload |
|---|---|---|---|
| 0x01 | `HELLO` | C→S | `{ver}` |
| 0x02 | `HELLO_ACK` | S→C | `{ver, serverVersion}` |
| 0x03 | `LIST` | C→S | `{path}` |
| 0x04 | `LIST_RES` | S→C | `{dirs[], files[{rel,size}], total, truncated}` |
| 0x05 | `OPEN` | C→S | `{rel, offset, verify}` |
| 0x06 | `OPEN_RES` | S→C | `{rel, size, chunk}` |
| 0x07 | `DATA` | S→C | 裸字节 |
| 0x08 | `DATA_END` | S→C | `{bytes, sha256}` |
| 0x09 | `CANCEL` | C→S | `{}` |
| 0x0A | `JOB_SUBMIT` | C→S | `{url}` |
| 0x0B | `JOB_RES` | S→C | `{job}` |
| 0x0C | `JOB_LIST` | C→S | `{}` |
| 0x0D | `JOB_LIST_RES` | S→C | `{jobs[]}` |
| 0x0E | `JOB_QUERY` | C→S | `{id, retry}` |
| 0x0F | `BYE` | C→S | `{}` |
| 0x10 | `ERROR` | S→C | `{code, msg}` |
| 0x11 | `SHUTDOWN` | C→S | `{}` |
| 0x12 | `SHUTDOWN_ACK` | S→C | `{ok}` |
| 0x13 | `JOB_RENAME` | C→S | `{id, name}` → `JOB_RES` |

- **单连接单活跃操作**：`OPEN` 之后该连接只发 `DATA`/`DATA_END`，直到 `DATA_END`、`CANCEL` 或出错；`DATA` 帧因此不需要流 ID。
- `JOB_SUBMIT` 与 `JOB_QUERY` 共用 `JOB_RES`。
- `HELLO` 不是认证，只是一次连通性 + 版本探测：让「token 错 / 端口不通」在启动时立刻暴露，而不是等用户敲第一条命令超时。

### 4.3 错误码

`bad_request`、`protocol_mismatch`、`forbidden_path`、`not_found`、`not_regular`、`offset_invalid`、`too_large`、`job_limit`、`job_not_found`、`url_blocked`、`busy`、`internal`。

除帧格式非法外，服务端一律回 `ERROR` 而不是静默断连。

---

## 5. 准入与加密

### 5.1 只有一层：token 派生密钥

```
key = scrypt(token, salt="kcpfs/kdf", N=16384, r=8, p=1, len=32)
block = kcp.NewAESGCMCrypt(key)        // AES-256-GCM
lis   = kcp.ListenWithOptions(addr, block, 0, 0)
conn  = kcp.DialWithOptions(addr, block, 0, 0)
```

- token 来源：`-token-file`，必填，两端一致。无 token 直接拒绝启动。
- 启动时检查文件权限，非 `0600` 打印警告（不阻断）。
- `scrypt` 在进程启动时算一次（约 50ms，16 MiB 内存），之后所有会话共用同一把密钥，没有每连接开销。

### 5.2 为什么不做应用层握手

查证了 `kcp-go v5.6.72` 的 `Listener.packetInput`：**先解密、后查会话**，AEAD `Open` 失败直接 `return`，既不建会话也不回任何包。

因此：

- 没有 token 的人**连一个 KCP 会话都建立不起来**，`ls`/`get`/`wget` 全部无从谈起。加密本身就是准入控制。
- 应用层挑战应答对「错误 token」永远不可达——对方发来的包在解密阶段就被丢弃，服务端根本没有机会回 `AUTH_FAIL`。写它只是增加延迟和代码。
- token 爆破不可行：每次猜测都要付出一次 AES-GCM 校验的成本，且不会返回任何差异信号。

### 5.3 错误 token 的表现

客户端表现为**静默超时**（`HELLO` 3 秒无响应），提示：

```
连接失败：检查 token、端口与防火墙（错误 token 时服务端不会响应）
```

这是唯一可接受的代价：密码学准入与「友好的错误提示」在 UDP 上不可兼得。

### 5.4 安全边界

- **静态密钥、无前向保密**：token 泄露则历史抓包可解。文档写明。
- **无审计**：只有进程日志，没有「谁下载了什么」的流水。
- **单 token 全权限**：拿到 token 即可列目录、下载、提交任意 URL。
- token 不要写在命令行参数里（会进 `ps`），只走 `-token-file`。

---

## 6. 路径校验

### 6.1 服务端（唯一的校验点）

`vault.Resolve(rel) (abs string, err error)`，约 25 行：

1. 空串 → 根目录。
2. 拒绝含 `\x00`。
3. 拒绝绝对路径：以 `/`、`\` 开头，或 `^[A-Za-z]:`，或以 `\\` 开头。
4. 统一 `\` → `/`，`path.Clean`，按 `/` 拆段；任一段为 `..` → `forbidden_path`。
5. `abs = filepath.Join(rootAbs, filepath.FromSlash(clean))`。
6. 复核 `abs == rootAbs || strings.HasPrefix(abs, rootAbs+string(os.PathSeparator))`。
7. 对 `abs` 做一次 `filepath.EvalSymlinks`，再复核一次前缀 —— 这条专门挡「根目录里有一个指向树外的软链」。
8. 打开后 `f.Stat()`，`!Mode().IsRegular()` → `not_regular`（挡 FIFO / 设备文件导致挂死）。
9. 最后一段以 `.kfs-part` 结尾 → `forbidden_path`。

不做逐段 `Lstat`、不做 `openat`/`O_NOFOLLOW`、不处理 Windows 保留名。理由见 D3：不存在恶意客户端时，这些只是为理论上存在、实际不存在的 TOCTOU 竞态买单。

### 6.2 客户端

只做一件事：`filepath.Base(rel)` 后再拼 `-out`。这既是「扁平落盘」这个特性的实现，也天然免疫路径穿越——服务端不可能通过文件名让客户端写到 `-out` 外面。

### 6.3 拒绝清单

| 输入 | 结果 |
|---|---|
| `../../etc/passwd` | `forbidden_path` |
| `/etc/passwd` | `forbidden_path` |
| `C:\Windows\win.ini` | `forbidden_path` |
| `\\server\share\x` | `forbidden_path` |
| `ok/../../x` | `forbidden_path` |
| 根内软链指向 `/etc` | `forbidden_path`（第 7 步） |
| FIFO / 设备文件 | `not_regular` |
| `x.kfs-part` | `forbidden_path` |

---

## 7. 服务端

### 7.1 Accept 循环

```go
for {
    conn, err := lis.AcceptKCP()
    if err != nil { /* lis 已关闭则退出；否则退避 100ms 重试 */ }
    if !sem.TryAcquire() { conn.Close(); logf("拒绝: 超过 %d 连接", maxConn); continue }
    go func() { defer sem.Release(); s.serve(conn) }()
}
```

- 全局限额 `maxConn = 64`、同 IP `maxConnPerIP = 8`（常量）。超限关闭并写日志。
- Accept 后立即 `SetNoDelay(1,10,2,1)`、`SetWindowSize(512,512)`、`SetMtu(1400)`。

### 7.2 会话生命周期

```
AcceptKCP
  └─ 读第一帧（超时 10s）：必须是 HELLO，否则回 ERROR 关闭
     └─ 回 HELLO_ACK
        └─ 命令循环：
             读帧（超时 15m）→ 分发 → 回结果
             ├─ 收到 BYE / EOF / 读超时 → 关闭
             └─ 传输中：写超时 2min/帧，超时即关闭
```

- **15 分钟读超时**（常量 `cmdIdleTimeout`）只在「等待下一条指令」时生效，处理命令期间不计时。
- 为什么必须有这个超时：KCP **没有 FIN**，`Close()` 不发任何包；客户端 `kill -9`、断电、断网时服务端完全无感。没有超时，被杀的客户端会永久占住一个连接槽，`maxConn` 迟早被僵尸会话填满。
- 这不是保活：不产生任何额外流量，只是「等指令」的读超时。
- 正常退出由客户端在 `quit`/Ctrl-C 时发 `BYE`，服务端立即回收，不必等 15 分钟。
- 副作用（需在 README 说明）：用户在提示符停留超过 15 分钟，连接会被回收，下一条命令报「连接已断开」。

### 7.3 `ls`：每次直接 walk，不建索引

```go
func (s *Server) list(rel string) (dirs []string, files []Entry, total int, truncated bool) {
    abs := s.vault.Resolve(rel)
    // 1) 先取 abs 的直接子目录（排序，只用于展示，不编号）
    // 2) WalkDir(abs, ...)：
    //      - 跳过符号链接（d.Type()&ModeSymlink != 0）
    //      - 跳过以 .kfs-part 结尾
    //      - 只收普通文件，size >= minSize
    //      - rel 转为相对 root、斜杠分隔，字典序
    //      - 收集满 5000 条或累计路径字节超过 512 KiB 后停止收集，但继续计数
}
```

- 5000 条上限（`maxListEntries`）。超出时 `truncated=true`，客户端提示「共 N 个，仅显示前 5000 个，请用 `ls <子目录>` 缩小范围」。
- 同时受**字节预算**约束（`maxListBytes = 512 KiB`，累计相对路径长度）：长路径场景下 5000 条 JSON 可能逼近帧上限，加预算后单帧稳定在 1 MiB 以内，不会撞上 2 MiB 的硬上限。
- 不建索引的收益：`wget` 刚下完的文件立刻出现在 `ls` 里，不需要 `refresh`，也没有陈旧缓存与内存上限。
- 代价：大目录每次 1–2 秒扫描。对「个人文件服务器」这个定位可接受。
- 排序沿用旧版：按相对路径字典序，编号 `1..N`。目录不编号。

### 7.4 日志

- 单会话出错只影响该会话，**任何情况都不 `log.Fatal`**（旧版有 6 处 `log.Fatal`，全部改为返回 + 日志）。
- 日志文件：**当前工作目录下的 `kfs.log`**，`O_TRUNC` 打开——每次启动完全清空重写，不做轮转、不做保留。
- 格式：`2026-12-12 17:30:01.123 [INFO ] sid=ab12cd 1.2.3.4:5678 LIST path="." files=128 dirs=2 12ms`
- 级别：`INFO` / `WARN` / `ERROR`。只写文件，不写 stderr（启动时在 stderr 打一行日志路径）。
- **记录的关键操作**（带客户端 IP）：
  - 服务启动/关闭、监听地址、根目录、最小大小
  - `HELLO`（协议版本、客户端版本）
  - `LIST`（路径、文件数、目录数、是否截断、耗时）
  - `GET` 开始（相对路径、offset、总大小）与结束（字节数、耗时、平均速率）
  - 传输取消/失败（原因）
  - `JOB_SUBMIT`（URL、job id）、抓取开始/完成/失败/重试（job id、文件名、大小、耗时、速率）
  - `SHUTDOWN` 请求（来源 IP）
  - `BYE` / 断连（原因：bye / 空闲超时 / 读写错误）
  - 拒绝类：超过连接上限、路径非法、offset 非法、队列满、URL 被拦
- **不记录**：逐帧进度、每 2 秒的速率快照、心跳——这些是旧版噪音的主要来源。
- 不做审计能力：没有独立的操作流水表，也没有「谁在什么时候下载了什么」的查询接口，日志只是运维排查用途。

### 7.5 优雅退出

`SIGINT` / `SIGTERM`：

1. 关闭 listener，停止 Accept。
2. `offline.Manager.Shutdown()`：取消所有运行中任务的 context，`.kfs-part` 保留。
3. 关闭所有活跃会话。
4. 最多等 30s，超时直接退出。

第二次信号立即退出。

`shutdown` 指令（客户端发起）走同一条路径，区别是先回 `SHUTDOWN_ACK`、等 1 秒让 ack 通过 KCP 送达，再触发关闭。

### 7.6 `shutdown` 指令

用于「需要时临时下线、减少攻击面」：不启动服务端就没有监听端口，也就没有可攻击面。

- 客户端输入 `shutdown` 后要求二次确认（读一行 `y/N`），确认后发 `SHUTDOWN` 帧。
- 服务端记录 `SHUTDOWN 请求 (来源 IP)`，回 `SHUTDOWN_ACK{ok:true}`，等 1s，然后走 §7.5 的关闭流程。
- 任何持有 token 的客户端都能关闭服务端——这与「token 即全权限」的模型一致，不额外区分角色。
- 不提供「远程启动」：服务端需要人工/系统服务管理器拉起。

---

## 8. 传输

### 8.1 发送流程

```
C→S OPEN{rel, offset, verify}
S    校验路径 → 打开 → fstat → offset <= size
S→C OPEN_RES{rel, size, chunk=65536}
S    循环：读 64KiB → DATA 帧（每帧 SetWriteDeadline(now+30s)）
S→C DATA_END{bytes, sha256}
C    写 <name>.kfs-part → fsync → rename 为 <name>
```

- 客户端每帧 `SetReadDeadline(now+2min)`，服务端每帧 `SetWriteDeadline(now+2min)`：语义与旧版一致，仍是「单帧无进展即失败」，但阈值放宽到 2 分钟，容忍偶发的链路卡顿。旧版的 30s 在高丢包链路上会误杀。
- 进度条沿用旧版 `printProgress`（30 格、`\r`、速率、ELP、ETA），非 TTY 时改为每 5 秒一行。
- `CANCEL`：传输中客户端 Ctrl-C 发出，服务端检查后关闭句柄、回到命令循环。

### 8.2 断点续传与本地预检

下载先写 `<name>.kfs-part`，完成后 `fsync` + `rename` 到 `<name>`。预检规则：

| 本地状态 | 处理 |
|---|---|
| 只有 `<name>.kfs-part` | 从 `.part` 大小续传 |
| 只有 `<name>`，大小 == 服务端 | 视为已完成，跳过 |
| 只有 `<name>`，大小 != 服务端 | **警告并跳过**（不是我们写的文件，不动） |
| 两者都没有 | 从 0 开始 |
| 两者都有 | 删除 `.part` 后按 `<name>` 判定（异常状态，记警告） |

注意这与旧版有一处**有意收紧**：旧版把「已存在但更小的同名文件」当断点续传，会直接把新数据接在别人文件后面。新版只认自己写的 `.kfs-part`，避免污染无关文件。续传能力本身保留。

### 8.3 SHA-256

- `OPEN.verify=true` 且 `offset==0`：服务端边读边算，`DATA_END` 带上摘要；客户端边收边算，落盘前比对，不一致则删 `.part` 并报错。
- `offset>0`（续传）：两端都不算（服务端要重读前缀、客户端要重读本地前缀，对 100 GiB 文件不划算），`DATA_END.sha256` 为空，客户端跳过校验。
- 离线下载的文件在抓取阶段就已经算好了摘要（免费），存在 job 里，`wget` 列表可见。

### 8.4 吞吐预算

- 帧头 8B / 64 KiB ≈ 0.01%。
- AES-GCM 每包多 28B（12 nonce + 16 tag），有效载荷 1400 → 1372，约 **2%** 吞吐损失。
- `SetMtu` 内部会自动扣掉这 28B（已核对源码），所以 `mtu=1400` 无需调整，UDP 报文仍是 1400 字节。
- KCP 参数沿用旧版实测最优值（FEC 关闭、window 512、nc=1），理由见 README「原理」一节。

---

## 9. 离线下载

### 9.1 任务模型（纯内存）

```go
type Job struct {
    ID         string    // 6 位十六进制
    URL        string
    Name       string    // 清洗后的文件名
    Rel        string    // 相对 jail 根：_incoming/<id>/<name>
    Status     string    // queued|running|done|failed
    Done       int64
    Total      int64     // -1 表示未知（chunked）
    SHA256     string    // done 后填充
    Err        string
    WantName   string    // 用户指定的目标名；空表示沿用推导名
    RenameErr  string    // 非空表示改名失败，文件保留在 Name/Rel
    CreatedAt  time.Time
    StartedAt  time.Time
    FinishedAt time.Time
    cancel     context.CancelFunc
}
```

- 不持久化（D9）：服务端重启后任务表清空。已完成文件仍在 `_incoming/<id>/` 下，用 `ls` + `get` 照样能取；未完成的 `.kfs-part` 留在磁盘上，需要人工清理。
- 没有「删除/清理」命令，也不自动过期删除。
- `Name` / `Rel` 在**收到 HTTP 响应头之后**才能确定（名字可能来自 `Content-Disposition`），提交瞬间为空。此时 `wget` 列表显示 `-`，进度行显示 URL。

### 9.2 状态机

```
queued ──► running ──► done
   │          └──► failed ──(JOB_QUERY retry)──► queued
   └──► (Shutdown 时直接丢弃)
```

- 失败自动重试 3 次（退避 2s / 8s / 30s），全部失败才置 `failed`。
- **只对传输类错误重试**（超时、连接重置、5xx、`502/503/504`）。`4xx`、`url_blocked`、超限、校验失败直接置 `failed`，重试没有意义。
- 客户端对 `failed` 任务执行 `wget <id>` 时带 `retry=true`，服务端重新入队。

### 9.3 限额（常量）

| 项 | 值 |
|---|---|
| 并发抓取 workers | 2 |
| 等待队列 | 64（满了回 `job_limit`） |
| 单文件上限 | 10 GiB（写入过程中超限即中断删除） |
| 单任务总时长 | 12h（仅作兜底，健康下载不会被总时长切断） |
| 停滞判定 | 5min 无字节进展 |
| 重试次数 | 3 |
| 传输完成后 | 保留服务端副本，不删除 |

同一 URL 若已在 `queued`/`running`，`JOB_SUBMIT` 直接返回已有任务，避免重复下载几遍。已 `done` 的不去重（允许用户重新抓一次）。

### 9.4 HTTP 抓取

- **只允许 `http://` 与 `https://`**。拒绝一切其他 scheme、拒绝 `user:pass@`、拒绝 URL 长度 > 4096。
- **显式禁用代理**：`Transport{Proxy: nil}`，不读 `HTTP_PROXY`/`HTTPS_PROXY`，消除「代理代解析 DNS 导致 SSRF 校验失效」这条路径。
- `Transport` 其他参数：`DialContext` 超时 30s、`TLSHandshakeTimeout` 30s、`ResponseHeaderTimeout` 2min、`DisableCompression: true`（否则 gzip 会让「实际写入字节数」与 `Content-Length` 对不上）。
- 停滞看门狗：一个 `time.Timer`，每写一块 `Reset(5min)`，触发即 cancel context。
- 重定向最多 5 跳，**每一跳都重新做 scheme 与 IP 校验**。
- 写盘：`_incoming/<id>/<name>.kfs-part`，`io.MultiWriter(file, hasher, progress)`；完成 `fsync` → `rename` → 目录 `fsync`。
- `Content-Length` 与实际写入不一致 → 失败，不重命名。
- 停滞看门狗：一个 `time.Timer`，每写一块 `Reset(stallTimeout)`，触发即 cancel context。
- 重试时若 `.part` 存在：带 `Range: bytes=<n>-`；返回 `206` 追加，返回 `200` 则截断重写。

### 9.5 SSRF 防护（保留，约 40 行）

1. `net.Resolver` 解析 host 的全部 A/AAAA。
2. 任一地址非公网 → `url_blocked`。
3. 每个重定向目标重复步骤 1–2。
4. 判定「公网」= 排除以下范围：

| 范围 | 说明 |
|---|---|
| `0.0.0.0/8`、`::/128` | 本机 |
| `127.0.0.0/8`、`::1/128` | 回环 |
| `10/8`、`172.16/12`、`192.168/16`、`fc00::/7` | 内网 |
| `169.254/16`、`fe80::/10` | 链路本地 / 云元数据 `169.254.169.254` |
| `100.64/10` | CGNAT / 阿里云元数据 `100.100.100.200` |
| `192.0.0.0/24`、`192.0.2/24`、`198.18/15`、`198.51.100/24`、`203.0.113/24`、`2001:db8::/32` | 保留 / 文档 / 基准 |
| `224/4`、`240/4`、`255.255.255.255`、`ff00::/8` | 组播 / 保留 / 广播 |
| `::ffff:0:0/96` 映射地址 | 转成 v4 再判一次 |

不提供 `-allow-private-url` 逃生口（D7：少一个参数）。内网源站确实需要时，改一行常量重新编译。

单测里通过 `offline.Manager` 的包内字段 `allowPrivate` 放行 `httptest.Server`（127.0.0.1），不暴露到命令行。

### 9.6 文件名推导与清洗

优先级：`Content-Disposition`（`filename*=` RFC 5987 优先，其次 `filename=`）→ URL path 的 basename（`url.PathUnescape`）→ `download-<unix>.bin`。

清洗（约 15 行）：

1. 只取最后一段（`/` 与 `\` 都算分隔符）。
2. 去掉 `< 0x20`、`\x7f`、`\x00` 与 `/\:*?"<>|`。
3. 拒绝空、`.`、`..`。
4. 截断到 200 字节（按 UTF-8 边界），尽量保留扩展名。
5. 同名（同一 job 目录内）追加 `-1`、`-2`。

不处理 Windows 保留名（D3：服务端部署在 Linux，且不存在恶意客户端）。

### 9.7 重命名

- **位置**：始终在任务自己的目录内，`_incoming/<id>/<want>`。不同任务互不影响，「名称已存在」只在同目录已有同名文件时发生（管理员手工放文件、大小写不敏感文件系统）。
- **时机**：
  - `running` / `queued`：只写 `want_name`，不碰 `name` / `rel`——`.kfs-part` 正在写，改路径会写坏；
  - 落盘完成：在**设置 `status=done` 的同一把锁内**执行 `os.Rename`，避免「改名请求卡在 finalize 与 done 之间」丢更新；
  - 已完成：立即 `os.Rename`。
- **失败**：`rename_err` 记录原因，`status` 仍是 `done`，文件保留原名。不删文件、不置 failed。
- **校验**：拒绝空、`/`、`\\`、`.`、`..`、NUL、控制字符、`.kfs-part` 后缀、>200 字节；直接报错，不做静默清洗（输入 `a/b` 却得到 `b` 是更糟的体验）。

---

## 10. 客户端

### 10.1 启动与连接

```bash
./kcp-file-sender -server 1.2.3.4 -token-file ~/.kfs-token -out ./dl
```

1. `Dial` → 发 `HELLO` → 3s 内等 `HELLO_ACK`。
2. 成功：打印 `已连接 1.2.3.4:13080（协议 v1，RTT 273ms）`，进入 `kfs> `。
3. 失败：打印 §5.3 的错误并退出（退出码 2）。

连接断开（服务端关闭或 15 分钟空闲回收）：下一条命令报 `连接已断开（可能因空闲超时），请重新启动客户端`，随后退出。**不做自动重连**（D4）。

### 10.2 命令表

| 命令 | 行为 |
|---|---|
| `ls [path]` | 递归列出 `path`（默认根）下满足最小大小的文件，带序号；同时列出 `path` 的直接子目录与总数 |
| `get <sel>` | 下载上一次 `ls` 结果；`sel` 支持 `3`、`1-4`、`1-4 7`、`all` |
| `wget <url>` | 提交离线下载 → 抓取进度条 → 完成后自动传输到本地 |
| `wget` | 列出服务端全部离线任务 |
| `wget <id>` | 已完成→直接传输；下载中→接上进度条；失败→重试后按上一条处理 |
| `shutdown` | 关闭服务端（需二次确认），用于临时下线缩小攻击面 |
| `help` / `quit` | |

- `wget` 的参数形态靠首字符区分：URL 含 `://`，id 是十六进制（支持唯一前缀，如 `wget a1b`）。
- 不提供 `cd`：用 `ls <子目录>` 下钻即可，`get` 的序号始终对应「上一次 `ls`」。
- 不提供 `get <相对路径>`：离线文件走 `wget <id>`，`_incoming` 下的文件也可以 `ls _incoming` 后用序号取。

### 10.3 `ls` 输出

```
kfs> ls
目录 (2):  Movies/  _incoming/
文件 (128 个, 共 412.30 GiB):
  [1] Movies/2024/a.mkv                          12.30 GiB
  [2] Movies/2024/b.mkv                           8.71 GiB
  ...
```

- 目录不编号，只用于下钻。
- 文件编号从 1 开始，对应后续 `get`。
- 超出 5000 条：`文件 (12431 个，仅显示前 5000 个；请用 ls <子目录> 缩小范围)`。
- 空目录：`（空目录）`。
- 客户端把这份文件列表存进 `lastListing`，`get` 直接索引它。

### 10.4 `get <sel>`

1. 解析选择（沿用旧版严格规则：`all` 不与序号混用、范围必须升序、`1 - 4` 非法、越界报错、去重保序）。
2. **批次内同名检测**（D11）：按 `filepath.Base` 分组，任何一组 > 1 个 → 直接拒绝整批，打印冲突列表与建议（"这些文件在 `-out` 下会互相覆盖"）。这是必须的：`ls` 现在可跨目录，`S01/01.mkv` 与 `S02/01.mkv` 撞名很常见，而续传只比对大小，会把两个不同文件拼成一个。
3. 逐个预检（§8.2）→ 跳过已完成 / 警告异常 / 续传。
4. 打印「选中 N 个，共 X，本次需传输 Y」。
5. 串行下载，每个文件一条进度条。

### 10.5 `wget <url>` 交互

提交后有两次提问，**都不阻塞服务端抓取**：抓取在服务端 worker goroutine 里进行，客户端的 `Ask` 只是卡住自己的轮询循环。

```
kfs> wget https://example.com/api/download?id=42
  [a1b2c3] 已提交 https://example.com/api/download?id=42
  等待服务端解析文件名（下载在后台进行）...
  服务端推导的文件名: download-42.bin
  （下载已在服务端后台进行，回答期间不会中断）
  修改文件名（回车保持不变）: 2024-年度报告.pdf
  已记录新文件名: 2024-年度报告.pdf（下载完成后生效）
  下载完成后自动传输到本地? [Y/n]
  ↓ 抓取 2024-年度报告.pdf  [=====>      ] 41.2%  3.10 GiB/7.40 GiB  4.20 MiB/s
  ✓ 抓取完成（7.40 GiB），开始传输
  ↓ 传输 2024-年度报告.pdf  [=>          ]  8.1%  612 MiB/7.40 GiB  1.18 MiB/s
  ✓ 已保存 ./dl/2024-年度报告.pdf（7.40 GiB）
```

**第一问：改名**

- 客户端以 250ms 间隔轮询 `JOB_QUERY`，直到 `name` 非空（服务端拿到响应头）。上限 60s（覆盖 30s 拨号超时）；超时则放弃提问，任务继续在后台跑。
- 回车 = 不改名；非空字符串 = 改名。
- 任务还在下载：服务端只把名字存进 `want_name`，**落盘后**再执行一次 `os.Rename`（见 §9.7），客户端提示「已记录…（下载完成后生效）」。
- 任务已完成：服务端立即改名，客户端提示「已改名为」。
- 输入非法（`/`、`\`、`.`、`..`、NUL、控制字符、`.kfs-part` 后缀、>200 字节）→ 服务端回 `bad_request`，客户端提示原因并继续。
- 目标名已存在 → `name_conflict`，**原文件保留**；若发生在落盘阶段，错误记在 `rename_err`，传输前提示一次。

**第二问：是否自动传输**

- 默认 `Y`（回车即传输）。
- `y`：一直阻塞到「服务端抓取完成 + 本地传输完成」，进度条与 `get` 一致。
- `n`：立即回到提示符，任务留在服务端后台；`wget` 看列表，`wget <id>` 传输。
- 选 `n` 时**即使任务已经完成也不传输**，只提示 `任务 <id> 已完成，输入 wget <id> 传输到本地`——严格尊重用户选择。

**其他行为**

- 抓取阶段每 1s 发 `JOB_QUERY`；等待文件名时用 250ms。
- 客户端断开/退出不影响服务端任务。
- 等待文件名阶段 Ctrl-C：停止等待，任务继续。
- 传输阶段 Ctrl-C：发 `CANCEL`，保留 `.kfs-part`。
- `Content-Length` 未知时进度条不显示百分比。
- 非交互场景（stdin 是管道且已 EOF）→ 两次提问都得到空回答 → 不改名、自动传输。

### 10.6 `wget` 列表与续传

```
kfs> wget
ID      状态     进度                         名称               创建    备注
a1b2c3  done     7.40 GiB                     2024-年度报告.pdf   2h 前
d4e5f6  running  2.10 GiB/7.40 GiB  3.9 MiB/s  y.iso              12m 前
9f8e7d  failed   -                             z.iso              1h 前   改名失败
```

```
kfs> wget a1b2c3        # 重新传输已完成的文件
kfs> wget d4e5f6        # 接上正在下载任务的进度条，完成后自动传输
kfs> wget 9f8e7d        # 重试失败任务
```

### 10.7 信号与输出

- `quit` / EOF / Ctrl-C（提示符下）→ 发 `BYE` 后退出。
- Ctrl-C（操作中）→ 取消当前操作，不发 `BYE`，回到提示符。
- `help` 列出 5 个命令与两个示例。
- 不提供 `-json` / `-exec`：本轮只做交互式（D4「按需启动、执行、退出」）。

---

## 11. 参数与常量

### 11.1 暴露的 7 个命令行参数

| 参数 | 端 | 默认 | 说明 |
|---|---|---|---|
| `-server` | client | — | 非空即客户端模式 |
| `-port` | both | `13080` | |
| `-out` | client | `.` | 保存目录（扁平） |
| `-token-file` | both | **必填** | 无默认；服务端/客户端同一口径 |
| `-path` | server | `.` | jail 根目录 |
| `-minsize` | server | `60` | MiB，`ls` 的最小文件大小 |
| `-listen` | server | `0.0.0.0` | 多网卡机器需要只绑某接口时用 |

### 11.2 写死的常量

```go
// KCP
nodelay=1, interval=10, resend=2, nc=1, window=512, mtu=1400, fec=0/0

// 加密
AES-256-GCM；scrypt(N=16384, r=8, p=1, salt="kcpfs/kdf", len=32)

// 协议
magic="KF", version=1, 帧头 8B, 数据块 64 KiB, 单帧上限 2 MiB

// 服务端
maxConn=64, maxConnPerIP=8, maxListEntries=5000, maxListBytes=512KiB,
cmdIdleTimeout=15m, firstFrameTimeout=30s, helloAckTimeout=10s,
writeFrameTimeout=2m, readFrameTimeout=2m(客户端),
shutdownTimeout=30s, shutdownGrace=1s

// 离线下载
dir="_incoming", workers=2, queue=64, maxSize=10 GiB,
jobTimeout=12h, stallTimeout=5m, maxRetries=3, maxRedirects=5,
httpDialTimeout=30s, tlsTimeout=30s, respHeaderTimeout=2m

// 文件
partSuffix=".kfs-part", fileMode=0644, dirMode=0755

// 日志
logFile="kfs.log"（当前目录，O_TRUNC），级别 INFO/WARN/ERROR
```

这些不再暴露，理由：实际部署一年也不会调整一次，暴露只会增加文档与 `--help` 的心智负担。真要改，改常量重新编译。

---

## 12. 关键接口

```go
// internal/protocol
func WriteFrame(w io.Writer, t Type, v any) error
func ReadFrame(r io.Reader) (Type, []byte, error)

// internal/vault
type Vault struct{ root string }
func New(root string) (*Vault, error)
func (v *Vault) Resolve(rel string) (string, error)
func (v *Vault) Open(rel string) (*os.File, os.FileInfo, error)

// internal/server
type Server struct {
    vault   *vault.Vault
    jobs    *offline.Manager
    sem     chan struct{}
    minSize int64
}
func (s *Server) listen() error
func (s *Server) serve(conn *kcp.UDPSession)
func (s *Server) list(rel string) (dirs []string, files []Entry, total int, truncated bool)
func (s *Server) sendFile(conn *kcp.UDPSession, rel string, offset int64, verify bool) error

// internal/offline
type Manager struct{ /* 任务表、队列、worker、allowPrivate */ }
func (m *Manager) Submit(url string) (Job, error)
func (m *Manager) Get(id string) (Job, bool)
func (m *Manager) List() []Job
func (m *Manager) Retry(id string) (Job, error)
func (m *Manager) Shutdown()
```

---

## 13. 测试与沙箱

### 13.1 测试矩阵

| 层 | 内容 | 文件 |
|---|---|---|
| 单元 | 路径校验全集（§6.3）、前缀复核、软链逃逸、非普通文件 | `vault_test.go` |
| 单元 | 帧编解码往返、超长帧、截断帧、非法 magic | `protocol_test.go` + `FuzzReadFrame` |
| 单元 | 选择语法（沿用旧版全部用例） | `ui/selection_test.go` |
| 单元 | 批次内同名检测 | `client/duplicate_test.go` |
| 单元 | 改名：运行中登记后落盘生效、完成后立即生效、冲突保留原文件、非法名 | `offline/offline_test.go` |
| 单元 | SSRF 网段表（v4/v6/映射/元数据）、URL 语法拒绝（ftp/file/userinfo）、重定向复检 | `offline/ssrf_test.go` |
| 单元 | 文件名清洗（Content-Disposition、穿越、超长、冲突） | `offline/name_test.go` |
| 单元 | 任务状态机：排队、去重、重试、取消、队列满 | `offline/manager_test.go` |
| 集成 | 真实 UDP 回环：HELLO→ls→get→sha256→续传→空文件→BYE | `e2e_test.go` |
| 集成 | 错误 token：客户端 3s 超时；服务端会话计数不变（内部计数断言） | `e2e_test.go` |
| 集成 | 离线全链路：`httptest.Server` → 抓取 → 自动传输 → 摘要比对 | `e2e_test.go` |
| 集成 | `wget` 改名（立即 / 延迟）、选 n 进后台、再 `wget <id>` 传输 | `e2e_test.go` |
| 集成 | 并发客户端、超 `maxConn` 拒绝、15 分钟读超时 | `e2e_test.go` |
| 静态 | `go vet`、`gofmt -l`（限定目录）、`go test -race` | Makefile |

`httptest.Server` 监听 127.0.0.1 会被 SSRF 判定拦截，测试通过包内字段 `allowPrivate=true` 放行，不引入命令行开关。

### 13.2 沙箱落地（按 `SANDBOX.md`）

1. `scripts/env.sh`：`GOPATH/GOMODCACHE/GOCACHE/GOTMPDIR/GOTELEMETRY` 全部指向项目内 `.cache/`；`.gitignore` 增加 `.cache/`。
2. `Makefile`：`SHELL := /bin/bash`，每条命令前 `source scripts/env.sh`；目标 `deps/build/test/race/vet/fmt/e2e/clean-cache`。
3. **`ps` 不可用**：查端口用 `lsof -nP -iUDP:<port>`（本项目走 UDP，不是 TCP）。
4. **无法启动浏览器**：本项目无前端，验证方式为「构建 + `go test` + 真实 UDP 端到端 + 用户手工 CLI 验收」。
5. 测试数据一律 `t.TempDir()`；手工联调用 `/tmp/kfs-test/{root,out}`。
6. `gofmt -w .` 会扫进 `.cache/gopath` 的模块代码，只用 `gofmt -l -w cmd internal *.go` 或 `go fmt ./...`。
7. 程序不依赖可执行文件所在目录定位数据，不需要 `APP_BASE_DIR`。

### 13.3 手工验收

```bash
mkdir -p /tmp/kfs-test/root /tmp/kfs-test/out
head -c 200M /dev/urandom > /tmp/kfs-test/root/big.bin
openssl rand -base64 48 > /tmp/kfs-test/token && chmod 600 /tmp/kfs-test/token

./kcp-file-sender -path /tmp/kfs-test/root -token-file /tmp/kfs-test/token -minsize 1
./kcp-file-sender -server 127.0.0.1 -token-file /tmp/kfs-test/token -out /tmp/kfs-test/out

kfs> ls
kfs> get 1
kfs> wget https://example.com/x.iso
kfs> wget
kfs> ls ../../etc          # 期望 forbidden_path
```

---

## 14. 实施阶段

### P0 骨架 + 协议 + 加密

- 拆包、`scripts/env.sh`、Makefile。
- 帧编解码、`HELLO`/`HELLO_ACK`、`BYE`、`ERROR`。
- `kcpcfg`：scrypt 派生 + AES-GCM BlockCrypt；启动校验 token 与 `mtu-28 >= 576`。
- 服务端 Accept 循环 + 限额 + 优雅退出；客户端能连上并打印 RTT。
- 验收：端到端握手成功；错误 token 3s 超时；`-crypt` 不可选（只有一种）。

### P1 文件服务

- `vault` 全量校验 + `ls`（walk、过滤、上限、排序）。
- `OPEN`/`DATA`/`DATA_END` 发送；客户端 REPL + `ls` / `get`。
- 扁平落盘、`.kfs-part`、本地预检、批次内同名检测。
- 验收：§6.3 恶意路径全部拒绝；同名批次被拒；吞吐不低于旧版。

### P2 离线下载

- 任务表、队列、worker、状态机、去重、重试、停滞看门狗。
- `http`/`https` 校验、禁代理、SSRF、重定向复检、文件名清洗。
- `JOB_*` 帧；客户端 `wget` 三种形态与自动回传。
- 验收：`httptest` 全链路；内网 URL 被拒；超大/超时/停滞被终止；断开客户端后任务继续。

### P3 收尾

- 信号处理、非 TTY 进度、`help` 文案。
- README 重写（保留旧版「原理 / FEC 实测」章节，新增安全模型、部署、15 分钟空闲说明）。
- 全量回归 + 与旧版吞吐对照，结果写进 README。
- 验收：`make test race vet` 全绿；README 命令逐条可执行。

规模预估：P0≈700 行，P1≈700 行，P2≈900 行，P3≈300 行（不含测试）；测试与实现约 0.6:1。

---

## 15. 风险与取舍

### 15.1 已知的用户可感变化

1. **必须配 token**，否则服务端起不来。
2. **15 分钟空闲会断连**：在提示符停留超过 15 分钟，下一条命令报连接已断开。需要重新启动客户端。（若要消除，可让客户端在发送命令前做一次静默重连，约 20 行，本轮不做。）
3. **续传语义收紧**：只认 `.kfs-part`，不再把「已存在但更小的同名文件」当断点。
4. **跨目录同名文件无法跨批次检测**：批次内会被拒，但 A 批次下完 `S01/01.mkv`、B 批次下 `S02/01.mkv` 仍会落到同一个 `out/01.mkv`。这是「扁平落盘」特性的必然结果，README 中说明用不同 `-out` 规避。
5. **`ls` 受服务端 `-minsize` 过滤**：`wget` 下来但小于阈值的文件不会出现在 `ls` 里，重新取用 `wget <id>`。
6. **`ls` 单次上限** 5000 条 / 512 KiB，超大目录需要 `ls <子目录>` 逐层下钻。
7. **`wget` 有两个交互提问**（改名、是否自动传输）。标准输入不是终端且已 EOF 时两者都取默认值（不改名、自动传输），适合脚本化调用。
8. **改名冲突**：文件始终留在 `_incoming/<id>/` 内，只有同目录已有同名文件才会冲突；冲突时任务仍是 `done`，文件保留原名。

### 15.2 性能

- 加密约 2% 吞吐损失，帧开销可忽略。
- `ls` 每次全量 walk，大目录 1–2 秒；无缓存意味着永远是最新。
- 2 个抓取 worker + 64 个 KCP 会话对小型 VPS 压力可控。

### 15.3 安全

- 残余风险集中在 **token 泄露**（单 token 全权限、无前向保密、无审计）与 **SSRF**（已做最小防护，无逃生口）。
- 反方向的「恶意客户端」按 D3 不做假设，因此没有针对 TOCTOU、软链竞态、畸形输入的资源耗尽防护。若将来要放到不受信任的多租户环境，需要重新评估。

### 15.4 UDP 可达性

公网云主机默认安全组通常不放行 UDP 入站；部分运营商/校园网封 UDP。程序本身不管，部署时用 nginx `stream { listen 13080 udp; }` 或 frp 做外部转发即可（README 给示例）。
