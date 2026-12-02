# proxy-auto-tun

一个 Go 写的命令行客户端：**自动发现本机代理 → 用 TUN 虚拟网卡接管全局流量 → 代理挂了自动退回直连**。
面向 Windows（首要支持），Linux / macOS 可编译运行。

```
        应用（浏览器 / 终端 / 任意程序）
                    │  默认路由被 0.0.0.0/1 + 128.0.0.0/1 覆盖
                    ▼
        ┌───────────────────────────┐        ┌──────────────────────────┐
        │   TUN 虚拟网卡 pxtun0     │  198.18.0.1/16 │ 局域网 / 网关 / 回环     │
        │   （Wintun，已内嵌 DLL）   │        │ 更精确路由 → 物理网卡直连 │
        └───────────┬───────────────┘        └──────────────────────────┘
                    │ 原始 IP 包
                    ▼
        ┌───────────────────────────┐
        │  gVisor 用户态协议栈      │  sing-tun 提供，不手写 TCP/IP
        │  （TCP 握手 / UDP NAT）    │
        └───────────┬───────────────┘
                    │ 连接级回调（net.Conn / PacketConn）
                    ▼
        ┌───────────────────────────┐
        │  数据面 Handler            │  TCP → SOCKS5/HTTP CONNECT
        │  tunmgr/handler*.go       │  UDP → SOCKS5 UDP ASSOCIATE
        └───────────┬───────────────┘
                    │
                    ▼
        本地代理 127.0.0.1:7890（Clash / v2rayN / …）──► 互联网
```

## 一、它做了什么

| 能力 | 实现位置 |
|---|---|
| 扫描 `1080 / 7890 / 8080 / 57777 …` 等常见端口，自动识别 SOCKS5 还是 HTTP 代理 | `proxy/detect.go` |
| 通过代理真实访问 `google.com` + `github.com` 判定"能不能上网"（3 秒超时） | `health/check.go` |
| 创建 Wintun 网卡 + 加路由，把全部 TCP/UDP 流量导入 TUN | `tunmgr/` + `route/` |
| TUN ↔ 代理 双向转发（TCP、UDP、DNS-over-TCP 降级） | `tunmgr/handler_*.go` |
| 每 10s 复查一次；失败立即撤路由退回直连，恢复后自动重新劫持 | `state/machine.go` |
| Ctrl+C / 崩溃 / 被任务管理器强杀，都能把路由恢复回去 | `watchdog/` |
| 自动定位代理客户端进程，避免"代理自己的流量被自己抓回来"的死循环 | `proxyproc/` + `state/machine.go` |
| 动态探测活动网卡、局域网网段与默认网关，路由器/NAS/打印机强制直连 | `netcfg/` + `route/` |
| 强制劫持所有 DNS（UDP/TCP 53），防污染、防泄漏 | `tunmgr/handler_*.go` |

## 二、目录结构

```
proxy-auto-tun/
├── main.go                     # 参数解析、提权、装配各模块、优雅退出
├── elevate_windows.go          # UAC 自提权（ShellExecuteW "runas"）
├── elevate_other.go
├── go.mod
│
├── proxy/                      # 代理协议客户端（零第三方依赖）
│   ├── proxy.go                #   Dialer 抽象 + SOCKS5/HTTP 分发
│   ├── socks5.go               #   RFC1928 握手、CONNECT、UDP ASSOCIATE
│   ├── http.go                 #   HTTP CONNECT（含 Basic 认证）
│   ├── udp.go                  #   SOCKS5 UDP 中继封装
│   └── detect.go               #   端口扫描 + 协议指纹探测
│
├── health/check.go             # 端到端连通性检查（真实 HTTP(S) 请求）
│
├── lifecycle/group.go          # context + WaitGroup 的协程组（含泄漏点名）
│
├── netcfg/                     # 动态发现本机网络（无任何硬编码网段）
│   ├── scan.go                 #   网段/网关归一化、直连策略 DirectSet
│   ├── adapters_windows.go     #   GetAdaptersAddresses（拿到网关与 Luid）
│   ├── adapters_linux.go       #   net.Interfaces + /proc/net/route
│   └── adapters_darwin.go      #   net.Interfaces + netstat -rn
│
├── tunmgr/                     # 虚拟网卡与数据面
│   ├── manager.go              #   Wintun/gVisor 栈的创建与生命周期
│   ├── handler.go              #   tun.Handler 实现 + 准入判断 JudgeFlow
│   ├── handler_tcp.go          #   TCP 双向转发（半关闭处理）
│   └── handler_udp.go          #   UDP 中继 + DNS-over-TCP 降级
│
├── route/                      # 路由劫持（平台相关）
│   ├── route.go                #   Manager 接口 + 两条半区路由定义
│   ├── route_windows.go        #   iphlpapi: GetBestRoute2 / Create*Entry2 …
│   ├── route_linux.go          #   iproute2
│   └── route_darwin.go         #   route(8) / ifconfig
│
├── state/machine.go            # 劫持 ↔ 直连 状态机 + 环路防护
├── proxyproc/                  # 按端口找代理进程、取其出站 IP（Windows）
├── watchdog/                   # 看门狗子进程，负责"被强杀"后的兜底清理
└── wlog/logger.go              # 极简日志器（同时满足 sing-box logger 接口）
```

## 三、动态局域网识别与 DNS 强制劫持

### 1. 绝不硬编码"192.168.1.0"之类的网段

程序启动时（在创建 TUN **之前**）扫描当前系统的活动网卡，拿到真实的 IP、掩码、网关：

| 平台 | 取地址与前缀 | 取默认网关 |
|---|---|---|
| Windows | `GetAdaptersAddresses` 的 `FirstUnicastAddress` + `OnLinkPrefixLength` | 同一结构体的 `FirstGatewayAddress`（含 IPv4/IPv6、`Luid`） |
| Linux | `net.Interfaces()` | 解析 `/proc/net/route` 的默认路由（小端十六进制） |
| macOS | `net.Interfaces()` | 解析 `netstat -rn -f inet` 的 `default` 行 |

判定"主网段"用的是 **默认路由的源地址**：对一个 UDP 地址做 `connect`（只查路由表、不发包），拿到 `LocalAddr`，再反查它属于哪个网段。这样不依赖任何平台专有 API，也不依赖 `wmic` 这类已废弃工具。

实机输出（本机为 `192.168.3.52/24`，网关 `192.168.3.1`）：

```
[INF] 网卡扫描：WLAN 网段 192.168.3.0/24，网关 192.168.3.1
[INF] 检测到当前局域网网关：192.168.3.1（网卡 WLAN），已加入直连白名单
[INF] 局域网直连白名单（3 条）：[172.20.16.0/20 192.168.3.0/24 192.168.3.1/32]
```

### 2. 两层保证"局域网绝不走代理"

**第一层：路由（硬隔离）。** 在加 `0.0.0.0/1` 之前，先把局域网网段与网关写进转发表。路由匹配是**最长前缀优先**，`/24` 永远赢过 `/1`，与 metric 无关——所以劫持后访问 `192.168.3.1`（路由器后台）、NAS、打印机依然走物理网卡。

这里有个容易踩的坑：Windows 本来就会为每块网卡生成 on-link 网段路由。如果无脑再插一条同前缀路由，会拿到 `ERROR_OBJECT_ALREADY_EXISTS (5010)`；而撤销时按前缀删除，就会**把系统原有的局域网路由删掉**。所以实现里先查表（`systemRouteFor`），已有就只"登记"、不新增，撤销时也只删"自己加的那条"。

**第二层：策略（兜底）。** 同一批网段还会传给数据面，`JudgeFlow` 命中即判定直连：TCP 用普通 `net.Dialer` 直连，UDP 直接 `Reject`（DHCP/SSDP/mDNS 这类内网广播绝不能甩给代理）。即使某天路由被别的软件改乱，包被 TUN 抓到了，也不会进代理。

> 为什么不直接用 sing-tun 的 `Inet4RouteExcludeAddress`？该字段只在 `AutoRoute: true` 时生效，而 `AutoRoute` 会由 sing-tun 接管路由表（含默认路由），与我们"只加 `/1`、绝不碰默认路由"的可恢复性设计冲突。因此路由由 `route` 包自己管，`ExcludePrefixes` 就是它的等价物。

**回环是特例，刻意不写路由表**：`127.0.0.0/8` 由 Windows 专门保护（`route print` 里能看到它挂在 `127.0.0.1` 上）。往物理网卡插一条 `127/8` 会把本地回环踢出系统，直接搞坏"本机代理"这个前提。它本身是 `/8`，比 `/1` 精确，压根不会被劫持；策略层也会命中 `IsLoopback()`。所以日志里明确写"由系统接管，不写入路由表"，而不是假装加了一条。

> `127.0.0.1:57777` 这类本地代理端口因此天然直连。若代理监听在**非回环地址**（如局域网另一台机器），程序会把它的 `/32` 单独排除。

### 3. DNS 强制劫持

- **UDP 53**：无论目标是路由器 DNS 还是 `8.8.8.8`，一律改投 `--dns`（默认 `1.1.1.1:53`）并经代理转发，回包时把源地址还原成客户端原本请求的地址。用队列而不是 map 记录"待回包的查询"，避免多个 DNS 服务器并存时回错客户端。
- **TCP 53**：同样改投。很多应用在收到截断（TC 位）后会用 TCP 重试，这里若放行原目标，劫持就被绕过了。
- **HTTP 代理（无 UDP）**：UDP 53 改写为 **DNS-over-TCP（RFC 7766）** 走 CONNECT 隧道；其余 UDP 直接 `Reject`，让 QUIC 立刻回退到 TCP。

## 四、关键设计决策（含踩坑说明）

### 1. 只加 `/1` 路由，绝不改默认路由

劫持 = 新增 `0.0.0.0/1` 和 `128.0.0.0/1` 两条路由（前缀比 `0.0.0.0/0` 长，所以优先级更高，合起来覆盖整个 IPv4）。
撤销 = 删掉这两条。

**为什么不直接改默认路由？** 因为"备份默认路由 → 改掉 → 恢复"这套流程一旦中途失败（进程被杀、网卡被删、网关变化），用户就会彻底断网。而 `/1` 方案下，系统默认路由从头到尾没被动过，最坏情况只是"多两条走不通的路由"；网卡一消失，Windows 会连带清理这些路由，流量自动回到默认路由。

### 2. 不手写 TCP/IP：交给 sing-tun 的 gVisor 栈

`sing-tun` 既负责建 Wintun 设备，也内嵌了 gVisor netstack。我们只实现 `tun.Handler` 的三个回调：

```go
JudgeFlow(...)               // 这条流要不要走代理？（可回 Reject 让客户端秒失败）
NewConnectionEx(...)         // 来了一条 TCP 连接 → 拨代理 → 双向 io.Copy
NewPacketConnectionEx(...)   // 一组 UDP 语义 → SOCKS5 UDP 关联
```

好处：TCP 状态机、重传、窗口、分片全都不用管，且天然支持 IPv6 与大量并发连接。

### 3. 环路防护：这是 TUN + 外部代理最容易翻车的地方

TUN 劫持的是"整个系统"的流量，**代理客户端自己连机场服务器的 TCP 也会被劫持**，于是：

```
Clash ──CONNECT──► TUN ──► 我们的 Handler ──► 127.0.0.1:7890(Clash) ──► TUN ──► ...
```

处置办法（`--loop-guard`，默认开启）：
1. 用 `GetExtendedTcpTable` 找到监听代理端口的 PID；
2. 读出该进程当前所有非回环的**远端 IP**；
3. 给这些 IP 各加一条 `/32` 路由，指向物理网关（即 `route.Manager.AddExclude`）。

关键点是**必须在 `Activate()` 之前先做这一步**，否则第一批出站连接就已经进环了。运行期间每 10 秒复查一次，机场换 IP 后会自动补加。

> 补充建议：如果代理客户端支持"绑定物理网卡"（Clash 的 `interface-name`、v2ray 的 `sockopt.interface`），请一并打开，双保险。

### 4. UDP 的取舍

- **SOCKS5 代理**：走 `UDP ASSOCIATE`，UDP 全量中继；内网目标由 `DirectPolicy` 拦下，绝不外发。
- **HTTP 代理**：没有 UDP 能力。`JudgeFlow` 对非 53 端口的 UDP 返回 `ActionReject`，让应用（QUIC 等）立刻失败并回退到 TCP；53 端口改写成 **DNS-over-TCP（RFC 7766）** 经 CONNECT 隧道发出。这条路比"UDP 全丢"稳得多。

## 五、并发模型（协程生命周期）

整个程序只有四类协程，全部挂在 `lifecycle.Group` 上：共享一个 `context`，
登记在同一个 `WaitGroup`，退出时逐个等它真的返回。

```
                 ┌──────────────────────────────────────────┐
                 │  main goroutine（装配 + 阻塞等状态机）     │
                 └───────────────┬──────────────────────────┘
                                 │ group.Go(...)
        ┌────────────────────────┼────────────────────────┐
        ▼                        ▼                        ▼
  信号协程                  探测协程                  数据面协程
  os.Interrupt → cancel    ticker 5s → statusCh       gVisor 每条连接一个
        │                        │                        │
        └──────────► context.Done() ◄────────────────────┘
                                 │
                      group.Shutdown(5s)
                                 │
                ┌────────────────┴─────────────────┐
                ▼                                  ▼
        全部返回 → 0 泄漏                 超时 → 点名未退出的协程
```

三个刻意的设计：

1. **探测与决策分离。** 探测协程只负责发 HTTP 请求，结果写进容量 1 的 channel；
   主控协程只负责消费并改路由。改路由这种危险操作永远串行，不会出现两个
   协程同时增删路由表。channel 满时丢弃旧结论而不是阻塞发送——阻塞发送是
   协程泄漏最常见的来源。
2. **数据面有背压。** DNS-over-TCP 每查询一个协程，但用信号量限制在 32 个在途，
   超过就等；连接关闭前先 `Wait()` 等在途查询收尾，避免"连接已关、协程还在写"。
3. **关闭可验证。** `Shutdown` 超时不是静默返回，而是返回仍未退出的协程名，
   日志里会写清是谁卡住了。`lifecycle/group_test.go` 用 20 轮创建/销毁断言
   进程协程数不增长，这是"0 泄漏"的可执行证据。

## 六、编译

依赖只有 `sing-tun`（含 gVisor）与 `golang.org/x/sys`。**`with_gvisor` 标签是必须的**，否则协议栈是空壳，启动时会直接报错提示。

```bash
# 国内网络建议先设置镜像（sum.golang.org 常被墙）
go env -w GOPROXY=https://goproxy.cn,direct
go env -w GOSUMDB=off

go mod tidy

# 带控制台（推荐，日志直接打在窗口里）
go build -tags with_gvisor -trimpath -ldflags "-s -w" -o pxt.exe .

# 无控制台窗口（想要"双击即用"的静默版）
go build -tags with_gvisor -trimpath -ldflags "-s -w -H windowsgui" -o pxtw.exe .
```

> `-H windowsgui` 会丢掉 stdout，日志就看不见了。只想隐藏窗口又保留日志，需要另行重定向输出。

Wintun 的 `wintun.dll` 已由 `sing-tun` 通过 `go:embed` 内嵌，**不需要单独下载 DLL，也不需要装驱动**（创建适配器时才需要管理员权限）。

## 七、运行

```powershell
# 1) 先确认探测与连通性，这一步不改动任何系统设置，不需要管理员
.\pxt.exe --dry-run

# 2) 正式运行（会自动弹 UAC 提权）
.\pxt.exe

# 3) 明确指定代理、缩短检查间隔、并把 IPv6 一并黑洞掉
.\pxt.exe --proxy 127.0.0.1:7890 --interval 5s --hijack-ipv6
```

### 参数

| 参数 | 默认 | 说明 |
|---|---|---|
| `-proxy` | 空（自动扫描） | 指定代理地址，如 `127.0.0.1:7890` |
| `-ports` | 内置列表 | 自定义扫描端口，逗号分隔 |
| `-user` / `-pass` | 空 | 代理认证 |
| `-dns` | `1.1.1.1:53` | 被劫持的 DNS 查询改投到这里 |
| `-tun` | `pxtun0` | 网卡名 |
| `-mtu` | `1500` | 可调大到 9000 提升吞吐 |
| `-interval` | `5s` | 健康检查周期 |
| `-timeout` | `3s` | 单个目标的超时 |
| `-fail-threshold` | `3` | 连续失败几次判定失效（3 × 5s ≈ 15s 内降级，避免抖动） |
| `-hijack-ipv6` | `false` | 同时劫持 IPv6（TUN 无 v6 地址，等于黑洞，防泄漏） |
| `-exclude` | 空 | 额外直连的地址或网段，逗号分隔（`10.0.0.0/8,1.2.3.4`） |
| `-lan-direct` | `true` | 自动探测局域网网段/网关并加入直连白名单 |
| `-dry-run` | `false` | 只探测 + 体检 |
| `-loop-guard` | `true` | 自动排除代理进程出站地址 |
| `-no-elevate` | `false` | 不自动提权 |
| `-log-file` | 空 | 日志写入文件（提权后独立控制台时用） |

## 八、退出与清理（三层保险）

1. **正常退出**：`Ctrl+C` → 信号协程调用 `context.CancelFunc` → 状态机与探测协程退出 → `group.Shutdown()` 等它们全部返回 → `defer` 依次执行 `撤路由 → 关网卡 → 释放看门狗`。第二次 `Ctrl+C` 会恢复系统默认处理（直接结束进程），由看门狗兜底。
2. **强杀 / 崩溃**：看门狗子进程阻塞在 stdin 管道上。主进程一死，管道立刻 EOF，子进程执行 `route.CleanupTunInterface()` 删除该网卡上的全部路由后退出。
   （之所以用管道而不是轮询 PID：管道关闭由内核通知，无论进程怎么死都不会漏。）
3. **连看门狗也死了**：`/1` 路由指向的网卡一旦失效，Windows 会自动跳过这些路由，流量回到默认路由——这是"不改默认路由"设计带来的兜底。

手工兜底（万一）：

```powershell
route delete 0.0.0.0 mask 128.0.0.0
route delete 128.0.0.0 mask 128.0.0.0
:: 残留的虚拟网卡可在「设备管理器 → 网络适配器」里禁用或卸载 pxtun0
```

## 九、已知限制

- **WinTun 需要管理员**：不改路由、不建网卡就无法全局劫持，这是系统约束。
- **HTTP 代理没有 UDP**：QUIC / 部分游戏联机会退回 TCP；要全量 UDP 请用 SOCKS5。
- **代理服务器地址动态变化**：环路防护每 10s 复查一次，极端情况下新 IP 出现后的几秒内可能有一次环路重试，之后自愈。
- **IPv6 默认不劫持**：如果本机 IPv6 可用，应用仍可能走 v6 直连（泄漏）。需要严格时加 `--hijack-ipv6`。
- **Linux / macOS 的路由实现**基于 `ip` / `route` 命令，属"可用但未像 Windows 那样逐项验证"的状态；Windows 分支是主目标。
- **DNS 一律劫持到 `--dns`**：路由器提供的本地域名（如 `nas.lan`）会解析失败。这类设备请用 IP 访问，或把 `--dns` 指向能做内网解析的服务器。
- **需要内网穿透代理的少数场景**（例如必须经代理访问 `10.0.0.0/8` 的办公网），加 `--lan-direct=false` 并自行用 `--exclude` 精确放行。

## 十、测试

```bash
go test -tags with_gvisor ./...
```

- `proxy/proxy_test.go`：内置最小 SOCKS5 / HTTP CONNECT 服务端，覆盖协议探测、TCP 隧道、UDP ASSOCIATE 回环、超时、并发扫描跳过死端口。
- `proxyproc/proc_windows_test.go`：用"测试进程自己监听一个端口"来验证 `GetExtendedTcpTable` 的端口/PID 解析（曾踩过：端口字段在 DWORD 前两字节而非后两字节）。
- `route/route_windows_test.go`：断言 `MIB_IPFORWARD_ROW2`/`IP_ADDRESS_PREFIX`/`SOCKADDR_INET` 的尺寸与字段偏移（104/32/28、12、44、84），防止 syscall 结构体对齐出错。
- `health/check_test.go`：验证"所有目标都通过才算健康"以及 5xx / 端口关闭的判定。
- `netcfg/scan_test.go`：用假网卡数据验证过滤规则（隧道网卡、本程序 TUN、未启用网卡）、IPv4 网关优先、回环不进路由表、`DirectSet` 对路由器/NAS/链路本地的命中。
- `route/route_windows_live_test.go`：只读真实转发表，确认局域网网段已有 on-link 路由（实测 `192.168.3.0/24 → if=21, metric=256`），这是"不重复插入、撤销不误删"的前提。
- `tunmgr/handler_test.go`：DNS 53 端口必放行（哪怕目标是内网 DNS）、局域网 UDP 必拒绝、HTTP 代理下 QUIC 必拒绝、组播/回环必拒绝。
