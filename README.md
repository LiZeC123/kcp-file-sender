# kcp-file-sender

> 用 KCP 取代 TCP，在高丢包、高延迟的跨国链路上跑文件服务：常驻服务端 + SSH 式客户端，带 token 加密准入与离线下载。

---

## 为什么需要它

一台海外服务器、一台本地机器，RTT 约 270ms、ICMP 丢包约 17%。用 `wget` 走 TCP 下载，速度只有 **10 KB/s**，一个 3.5 GB 的文件要 4 天。

瓶颈不在带宽，在 TCP 的拥塞控制：它把「丢包」等同于「拥塞」，一丢包就降窗。可跨国链路上的丢包往往来自中间设备策略、链路误码、互联点拥塞，**并不代表发送端该减速**。

```
吞吐 ≈ (MSS / RTT) × C / √p
MSS=1460B, RTT=270ms, p=5%  →  约 29 KB/s
```

[KCP](https://github.com/skywind3000/kcp) 保留了 TCP 的可靠性（有序、不丢、不重），但把拥塞控制变成可选。关掉之后（`nc=1`），丢包只触发重传，不降速率。

实测同路径同文件：

| 协议 | 配置 | 速率 |
| --- | --- | --- |
| TCP (wget) | CUBIC | 10 KB/s |
| TCP (wget) | BBR | 约 15 KB/s |
| **KCP** | **nc=1、FEC 关闭** | **1.20 MB/s** |

约 **120 倍**。

### FEC 实测无效，默认关闭

KCP 内置 Reed-Solomon 前向纠错。同一路径对比 10/3 与关闭：

| 配置 | 速率 | 相对 |
| --- | --- | --- |
| FEC 10/3（30% 冗余） | 0.92 MB/s | 1.00× |
| **FEC 关闭** | **1.20 MB/s** | **1.30×** |

提升正好等于冗余比例，说明 parity 包本身也在大量丢失，没有减少重传，只是白烧带宽。因此本项目 FEC 固定关闭。

---

## 它是什么

**服务端常驻**，**客户端按需启动、执行指令、退出**，类似 SSH。

| 能力 | 说明 |
| --- | --- |
| 加密准入 | token 派生 AES-256-GCM 密钥，没有 token 连 KCP 会话都建不起来 |
| `ls` | 递归列目录，按最小大小过滤，带序号 |
| `get` | 按序号下载，支持 `1-4`、`1-4 7`、`all` |
| `wget` | 提交 HTTP(S) 链接，服务端后台抓取，完成后自动回传 |
| `shutdown` | 远程关闭服务端，临时下线缩小攻击面 |
| 断点续传 | 中断后重新执行同样的 `get` 即可续传 |
| 完整性校验 | 从 0 开始的完整下载会做流式 SHA-256 校验 |

---

## 快速开始

### 编译

```bash
make build        # 产物 ./kfs
# 或者
source scripts/env.sh && go build -o kfs .
```

### 生成 token

```bash
openssl rand -base64 48 > ~/.kfs-token
chmod 600 ~/.kfs-token
```

客户端和服务端必须使用**同一个** token 文件。

### 服务端

```bash
./kfs -path /data/files -minsize 60 -port 13080 -token-file ~/.kfs-token
```

启动后：

```
kcp-file-sender 服务端已启动 0.0.0.0:13080
日志: /当前目录/kfs.log（每次启动清空）
Ctrl-C 或客户端 shutdown 指令可关闭
```

### 客户端

```bash
./kfs -server 1.2.3.4 -port 13080 -out ./dl -token-file ~/.kfs-token
```

---

## 客户端命令

```
kfs> help
可用命令:
  ls [path]      列出目录（递归，仅显示达到服务端最小大小的文件），结果带序号
  get <序号>     下载上一次 ls 的结果，支持 1-4 / 1-4 7 / all
  wget <url>     提交离线下载：服务端抓取 → 显示进度 → 完成后自动传输
  wget           列出全部离线任务
  wget <id>      继续/重试/重新传输某个任务
  shutdown       关闭服务端（需二次确认）
  help           显示本帮助
  quit           退出
```

### `ls`

```
kfs> ls
目录 (2):  Movies/  _incoming/
文件 (128 个, 共 412.30 GiB):
     路径                                        大小
[1]  Movies/2024/a.mkv                           12.30 GiB
[2]  Movies/2024/b.mkv                            8.71 GiB
```

- 递归列目录，只显示 ≥ 服务端 `-minsize` 的文件。
- 目录不编号，用 `ls Movies/2024` 逐层下钻。
- 单次最多 5000 条 / 512 KiB，超出会提示用子目录缩小范围。

### `get`

```
kfs> get 1-4 7
选中 5 个文件, 共 58.20 GiB

Movies/2024/a.mkv  [========>       ]  62.4%  7.67 GiB/12.30 GiB  1.18 MiB/s ELP 00:11:04 ETA 00:06:40
  ✓ 已保存 ./dl/a.mkv（12.30 GiB）
```

- 文件按 **basename** 保存到 `-out`，**不保留目录层级**（这是有意设计）。
- 因此同一批次里如果出现同名文件（如 `S01/01.mkv` 和 `S02/01.mkv`），会**直接拒绝整批**并列出冲突，避免互相覆盖。
- 跨批次/跨会话无法检测同名，需要自己用不同的 `-out` 区分。

### `wget`

```
kfs> wget https://example.com/big.iso
  [a1b2c3] 已提交 https://example.com/big.iso
  ↓ 抓取 big.iso  [=====>      ] 41.2%  3.10 GiB/7.40 GiB  4.20 MiB/s ETA 00:17:12
  ✓ 抓取完成（7.40 GiB），开始传输
  ↓ 传输 big.iso  [=>          ]  8.1%  612 MiB/7.40 GiB  1.18 MiB/s ETA 01:38:44
  ✓ 已保存 ./dl/big.iso（7.40 GiB）
```

- 只接受 `http://` 和 `https://`，不支持代理、`ftp://`、`file://`、magnet、带账号信息的 URL。
- 目标地址必须是公网（拒绝回环、内网、链路本地、云元数据地址）。
- 抓取在服务端后台进行：**客户端断开不影响下载**。重连后 `wget` 能看到全部任务和进度，`wget <id>` 继续。
- 同一 URL 若正在排队/下载中，重复提交会复用已有任务。

### `shutdown`

```
kfs> shutdown
确认关闭服务端? [y/N] y
服务端正在关闭
```

任何持有 token 的客户端都能关闭服务端——这与「token 即全权限」的模型一致。

---

## 安全模型

### 准入：token 即密钥

```
key = scrypt(token, N=16384, r=8, p=1, len=32)
KCP 会话使用 kcp.NewAESGCMCrypt(key)   // AES-256-GCM
```

`kcp-go` 的 `Listener` **先解密、再查会话**，AEAD 校验失败直接丢包，不会创建会话。因此：

- 没有 token 的客户端无法完成握手，`ls`/`get`/`wget` 全部无从谈起。
- 错误 token 的表现是**静默超时**（客户端 10 秒后提示检查 token/端口）。
- 爆破不可行：每次猜测都要过一遍 AES-GCM 校验，且不返回任何差异信号。

### 路径：单根 jail

服务端只暴露 `-path` 这棵树。所有路径经过：

1. 拒绝 NUL、超长、绝对路径、盘符、UNC。
2. 拒绝任何 `..` 段。
3. 拼接后复核前缀。
4. `EvalSymlinks` 后再复核一次（挡住根目录里指向树外的软链）。
5. 必须是普通文件（挡 FIFO/设备文件）。
6. 拒绝 `.kfs-part` 临时文件。

客户端侧只做 `filepath.Base`——这既是「扁平落盘」的实现，也天然免疫服务端回传的穿越路径。

### 离线下载：SSRF 防护

- 只允许 http/https，禁止 URL 内嵌账号信息。
- 解析域名后逐个校验 IP，任一是内网/回环/链路本地/CGNAT/组播/保留地址即拒绝。
- 拨号时**直接连到已校验的 IP**，避免 DNS rebinding。
- 每一跳重定向都重新校验，最多 5 跳。
- 显式 `Proxy: nil`，不读 `HTTP_PROXY`/`HTTPS_PROXY`。

### 安全边界（务必了解）

- **静态密钥、无前向保密**：token 泄露 = 历史抓包可解。
- **单 token 全权限**：能列目录、能下载、能提交任意 URL、能关闭服务端。
- **没有审计能力**：日志仅供运维排查，不构成操作审计。
- 不做「恶意客户端」假设：没有针对 TOCTOU、资源耗尽的加固。不要放到不受信任的多租户环境。

---

## 日志

服务端把关键操作写入**当前工作目录的 `kfs.log`**，每次启动以 `O_TRUNC` 打开，即**完全清空重写**。

```
2026-12-12 17:30:24 [INFO ] 服务端启动 监听=0.0.0.0:13080 根目录=/data/files 最小文件=60MiB 协议=v1 版本=2.0.0
2026-12-12 17:30:29 [INFO ] sid=8cfd6f 1.2.3.4:51841 HELLO 协议=v1 客户端=2.0.0
2026-12-12 17:30:29 [INFO ] sid=8cfd6f 1.2.3.4:51841 LIST path="." files=2 dirs=1 total=2 truncated=false 耗时=0s
2026-12-12 17:30:29 [INFO ] sid=8cfd6f 1.2.3.4:51841 GET sub/a.bin offset=0 size=3000000
2026-12-12 17:30:29 [INFO ] sid=8cfd6f 1.2.3.4:51841 DONE sub/a.bin 本次=3000000 累计=3000000/3000000 耗时=15ms 速率=185.95MiB/s
2026-12-12 17:30:29 [INFO ] sid=8cfd6f 1.2.3.4:51841 BYE
```

记录：启动/关闭、HELLO、LIST、GET 起止、传输取消/失败、JOB 提交/开始/完成/失败/重试、SHUTDOWN、断连原因、各类拒绝。
不记录：逐帧进度、周期性速率快照——这些是旧版噪音的主要来源。

---

## 参数

只有 7 个：

| 参数 | 端 | 默认 | 说明 |
| --- | --- | --- | --- |
| `-server` | 客户端 | — | 服务端地址；非空即客户端模式 |
| `-port` | 两端 | `13080` | |
| `-out` | 客户端 | `.` | 保存目录 |
| `-token-file` | 两端 | **必填** | 共享密钥文件 |
| `-path` | 服务端 | `.` | jail 根目录 |
| `-minsize` | 服务端 | `60` | `ls` 的最小文件大小（MiB） |
| `-listen` | 服务端 | `0.0.0.0` | 绑定地址 |

其余全部写死在代码里（KCP 参数、超时、并发上限、离线下载限额等），见 `DESIGN.md`。理由是实际部署一年也不会调一次，暴露出来只是增加心智负担。

---

## 部署

### systemd

```ini
[Unit]
Description=kcp-file-sender
After=network.target

[Service]
Type=simple
WorkingDirectory=/var/lib/kcp-file-sender
ExecStart=/usr/local/bin/kfs -path /data/files -minsize 60 -port 13080 -token-file /etc/kfs/token
Restart=on-failure
RestartSec=3

[Install]
WantedBy=multi-user.target
```

`WorkingDirectory` 决定 `kfs.log` 的位置。

### 公网可达性

- **必须放行 UDP 入站端口**。云厂商安全组默认通常只放 TCP，这是最常见的「连不上」原因。
- 程序只走 UDP/KCP，不做 TCP 承载。若目标网络封 UDP，可用 nginx 做外部转发：

```nginx
stream {
    listen 13080 udp;
    proxy_pass 127.0.0.1:13080;
    proxy_timeout 10m;
}
```

### 客户端侧

- 放在内网机器上直连即可，不需要公网 IP（只要能发 UDP 到服务端）。
- 长时间不操作（> 5 分钟）服务端会回收连接，客户端提示「连接已断开」，重新启动客户端即可。

---

## 数据布局

### 服务端

```
/data/files/                 <- -path 根目录（jail）
├── Movies/                  <- 任意已有目录
├── _incoming/               <- 离线下载产物
│   └── a1b2c3/
│       └── big.iso
└── 其他文件...
```

- 未完成的抓取是 `*.kfs-part`，不出现在 `ls` 结果里，也不能被下载。
- 离线任务**不持久化**：服务端重启后任务历史清空。已完成的文件仍在 `_incoming/` 下，用 `ls` + `get` 照样能取；未完成的 `.kfs-part` 需人工清理。

### 客户端

```
./dl/
├── a.mkv                    <- 按 basename 扁平存放
└── b.iso.kfs-part           <- 中断的下载，重跑同样的 get 会续传
```

---

## 限制

- 没有目录层级：客户端只按 basename 落盘。同名不同目录的文件会在批次内被拒绝，跨批次需要自己用不同 `-out`。
- 没有并行下载：实测并行不提升吞吐，串行实现更简单。
- 没有速率限制、没有上传、没有服务端删除。
- 离线任务只在内存里，重启即丢。
- 没有代理支持、没有非 HTTP(S) 协议。
- 应用层不做保活；空闲 5 分钟服务端回收连接。
- 静态密钥、无前向保密、无审计。

---

## 开发

```bash
make deps      # 拉依赖（缓存在项目内 .cache/）
make build     # 编译
make test      # 全部测试
make race      # -race
make vet       # go vet
make e2e       # 端到端测试（-run TestE2E -v）
make fmt       # gofmt
```

设计文档见 [DESIGN.md](DESIGN.md)。

沙箱环境（`workspace-write`）下的缓存重定向见 `scripts/env.sh` 与 `../SANDBOX.md`。

---

## 与旧版的关系

这是一次重写：**协议与命令行行为都与旧版不兼容**，旧客户端无法连接新服务端。旧版是「一次性传输、无认证、明文 UDP」，新版是「常驻、加密准入、带离线下载」。保留的是：KCP 参数与实测结论、扁平落盘、断点续传、进度条风格。
