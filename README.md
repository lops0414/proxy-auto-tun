# proxy-auto-tun

一个 Go 写的 TUN 全局透明代理客户端：**自动发现本机代理 → 用 TUN 虚拟网卡接管全系统流量 → 代理挂了自动退回直连**。
单个 `pxt.exe` 同时支持**命令行（CLI）**与**系统托盘（GUI）**，两者共用同一套网络控制层；
启动时的权限检查与 UAC 清单保证它始终以管理员身份运行。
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
        │  netstack/handler*.go       │  UDP → SOCKS5 UDP ASSOCIATE
        └───────────┬───────────────┘
                    │
                    ▼
        本地代理 127.0.0.1:7890（Clash / v2rayN / …）──► 互联网
```

## 一、它做了什么

| 能力 | 实现位置 |
|---|---|
| 扫描 `1080 / 7890 / 8080 / 57777 …` 等常见端口，自动识别 SOCKS5 还是 HTTP 代理 | `proxy/detect.go` |
| 通过代理真实访问 `google.com` + `github.com` 判定"能不能上网"（3 秒超时） | `app/check.go` |
| 创建 Wintun 网卡 + 加路由，把全部 TCP/UDP 流量导入 TUN | `netstack/` + `netstack/` |
| TUN ↔ 代理 双向转发（TCP、UDP、DNS-over-TCP 降级） | `netstack/handler_*.go` |
| 每 5s 复查一次；失败立即撤路由退回直连，恢复后自动重新劫持 | `app/machine.go` + `app/` |
| Ctrl+C / 托盘退出 / 崩溃 / 被任务管理器强杀，都能把路由恢复回去 | `app/` + `netstack/` |
| 自动定位代理客户端进程，避免"代理自己的流量被自己抓回来"的死循环 | `netstack/` + `app/machine.go` |
| 动态探测活动网卡、局域网网段与默认网关，路由器/NAS/打印机强制直连 | `netstack/` + `netstack/` |
| DNS 本地/代理双查询竞速（内网/国内优先本地，海外防污染） | `netstack/dns.go` |
| 系统托盘常驻，右键菜单启停；图标右下角用绿/红/黄圆点显示实时状态 | `ui/` |
| 命名互斥锁单实例、UAC 清单提权（资源管理器盾牌）、托盘退出同步清理路由 | `app/` + `app/cmd/main.go` + `app/cmd/app.manifest` |

$tree
## 三、动态局域网识别与 DNS 分流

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

### 3. DNS：本地优先的双查询竞速

**发往公网 DNS 的 53 端口**由 TUN 接管；发往局域网 DNS（路由器）的查询本来就走物理网卡直连，
不经过 TUN——这正是本地域名和国内解析不会被带偏的基础。每条进入 TUN 的查询会同时发给：

1. **局域网 DNS**（网卡扫描得到的路由器地址，如 `192.168.3.1:53`）——直连，不经代理；
2. **代理侧解析器**（`--dns`，默认 `1.1.1.1:53`）——经代理，防污染。

取答案的规则（带本地优先权）：

- **内网/国内域名**（`.lan` / `.local`、`.cn`、baidu/taobao/qq 等常见站点）→ 本地答案先到先用；
- **任何解析器返回私网/回环/链路本地地址** → 本地优先（局域网服务）；
- **其余海外域名** → 代理侧的干净答案；代理侧失败或超时才回退本地。

这样 `nas.lan`、`baidu.com` 走 1ms 级的局域网解析，`google.com` / `github.com`
走代理侧未污染解析——两边都查，谁合适用谁。

- **TCP 53**：同样的双查询逻辑，按 RFC 7766 的 2 字节长度前缀读写。
- **HTTP 代理（无 UDP）**：本地答案走直连 UDP，海外答案走 **DNS-over-TCP** 经 CONNECT 隧道。
- 并发上限 64；连接关闭时取消未完成的查询，不留下悬挂协程。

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

关键点是**必须在 `Activate()` 之前先做这一步**，否则第一批出站连接就已经进环了。运行期间每次健康检查（默认 5 秒）都会复查，机场换 IP 后会自动补加。

> 补充建议：如果代理客户端支持"绑定物理网卡"（Clash 的 `interface-name`、v2ray 的 `sockopt.interface`），请一并打开，双保险。

### 4. UDP 的取舍

- **SOCKS5 代理**：走 `UDP ASSOCIATE`，UDP 全量中继；内网目标由 `DirectPolicy` 拦下，绝不外发。
- **HTTP 代理**：没有 UDP 能力。`JudgeFlow` 对非 53 端口的 UDP 返回 `ActionReject`，让应用（QUIC 等）立刻失败并回退到 TCP；DNS 仍走双查询竞速，海外查询用 **DNS-over-TCP（RFC 7766）** 经 CONNECT 隧道发出。

## 五、单 exe 双形态：CLI 与系统托盘

### 1. 一个 pxt.exe，终端与双击严格分开

`pxt.exe` 用 **GUI 子系统**（`-H windowsgui`）构建，因此：

- **桌面双击**：Windows 根本不会创建控制台，**零闪现**，直接注册托盘图标；
- **终端启动**：程序调用 `AttachConsole(父进程)` 挂到 cmd/PowerShell 的控制台，
  重新打开 `CONOUT$` 恢复标准输出，日志照常打印在终端；**不会注册任何托盘图标**。

| 启动方式 | 形态 | 说明 |
|---|---|---|
| 终端里 `pxt.exe` | CLI | 挂接父控制台输出日志，`Ctrl+C` 优雅退出；不创建托盘 |
| 双击 `pxt.exe`（父进程 explorer、无参数） | 托盘 | 无控制台、无闪烁，只注册托盘 |
| `pxt.exe --tray` | 托盘 | 显式选择托盘；从终端启动时保留控制台日志 |
| `pxt.exe --tray=false` | 强制 CLI | 适合计划任务/无控制台重定向；建议配 `--log-file` |
| 计划任务/无父控制台 | CLI（无输出） | 建议 `--log-file` 或显式 `--tray` |

判断依据是**父进程**：`explorer.exe` 且无参数 → 双击 → 托盘；其余（终端、带参数、计划任务）→ CLI。
控制台是否存在只影响“日志往哪写”，**不改变形态**——终端启动绝不会偷偷注册托盘。
`requireAdministrator` 由 UAC 派生进程时，子进程的父进程仍是调用者（终端或资源管理器），
所以这条规则在提权后依然成立——旧 pxtw 的实测进程链（explorer → 原进程 → 提权子进程）验证过。

> CLI 模式下 GUI 子系统的程序不会让 shell 等待：命令会立刻返回提示符，但日志仍持续打到
> 同一个终端，`Ctrl+C` 也仍然能优雅退出。需要阻塞式前台运行的场景请用管理员终端。

### 2. 管理员权限与 UAC 盾牌

- `app/cmd/app.manifest` 内嵌 `requireAdministrator`，资源管理器会给 `pxt.exe` 叠加**盾牌覆盖层**，
  并且 Windows 在进程启动前就完成提权——不需要右键“以管理员身份运行”。
- 启动后仍用 `syscall`（`GetCurrentProcessToken().IsElevated()`）做一次兜底检查：
  如果二进制丢了清单、以中等权限跑起来，立即报错退出，绝不带着半个权限去碰 TUN 和路由表。
- 因为清单本身要求管理员，**CLI、dry-run、托盘都只会在提权后的进程里运行**；
  拒绝 UAC 时进程不会启动（这是 Windows 的安全边界，程序无法绕过）。
- 从**非管理员终端**启动会先弹 UAC；提权后的进程会尝试挂回原终端控制台，
  成功则日志仍显示在同一个窗口；极端失败时仍保持 CLI（不会变成托盘），日志要靠 `--log-file` 查看。
- 清单同时声明 `PerMonitorV2` DPI 感知——这既让菜单清晰，也让托盘图标的尺寸查询拿到真实 DPI。

### 3. 状态 → 图标圆点

状态机只有 5 个对外状态，托盘在图标**右下角**画带白色描边的圆点：

| 状态 | 圆点颜色 | 含义 |
|---|---|---|
| `StateRunning` | 🟢 `#00C853` | TUN 启动成功，流量正在被劫持转发 |
| `StateStopped` | 🔴 `#D50000` | 未启用代理（用户停止 / 启动前） |
| `StateDegraded` | 🔴 `#D50000` | 代理失效，已自动降级并恢复直连 |
| `StateStarting` | 🟡 `#FFD600` | 正在探测代理、创建 TUN（中间态） |
| `StateError` | 🟡 `#FFD600` | TUN 启动失败、权限异常、健康检查超时 |

状态通过带缓冲的 `chan Event` 推给 UI 协程，UI 只负责重绘图标与 Tooltip，
从不直接碰网络或路由表。

### 4. 图标为什么清晰（DPI 原生绘制）

旧实现固定用 32x32，再由 Windows 缩到 16x16；在 200% DPI 的机器上更糟：
进程没有 DPI 感知 → `SM_CXSMICON` 被虚拟化成 16 → HICON 缩到 16 → 任务栏又放大到 32，
两次重采样把地球网格糊成一团。现在：

1. `support/tools/genicon` 按 16/20/24/28/32/36/40/48 八个档位**原生绘制**，线宽按尺寸调整，
   小尺寸只保留外沿、赤道、中央经线，避免细节互相打架；
2. 结果以 Base64 硬编码在 `ui/iconbase.go`，运行时按 `SM_CXSMICON` 选同一档，
   `CreateIconFromResourceEx` 不需要再缩放；
3. 状态圆点按边长等比缩放（半径 21% / 14.5%），`draw.Draw` 叠加白色描边与状态色，
   再 `png.Encode`；
4. 按 `(状态, 尺寸)` 缓存，尺寸落在档位之间时用盒式滤波缩放一次。

预览所有尺寸/状态（深色背景、最近邻放大）：

```bash
go run support/tools/iconpreview/main.go -out preview.png -scale 8 -sizes 16,20,24,32,48
```

<div align="center">
  <img src="support/docs/icon-preview.png" alt="托盘图标各尺寸预览" width="720">
</div>

### 5. 线程 / 协程模型

```
主 goroutine ── systray.Run() 泵 Win32 消息（LockOSThread，绝不阻塞）
      │
      ├─ UI 协程 ── 消费 app.Event → SetIcon / SetTooltip / 菜单启用态
      │              └─ 菜单点击只投递命令，重活交给后台
      │
      ├─ 网络 actor ── Start/Stop 命令串行执行，唯一能改路由表的协程
      │      └─ session：探测 → TUN → 路由 → 看门狗 → 状态机（每 5s 探测）
      │
      └─ 信号协程 ── Ctrl+C → ui.Quit() → UI 协程同步 Stop → 打印清理日志 → Remove
```

`systray.Run()` 是阻塞的，且 Win32 消息队列按线程归属，所以托盘模式下主 goroutine
先 `runtime.LockOSThread()` 再进入消息循环。

### 6. 降级与自动恢复（两种模式策略不同）

- **CLI**（`TeardownOnDegrade=false`）：只撤回两条 `/1` 路由，TUN 网卡保留。
  状态机每 5 秒继续探测，代理恢复后直接重新劫持——不折腾网卡，切换最快。
- **托盘**（`TeardownOnDegrade=true`、`RequireHealthy=true`）：
  连续失败达到阈值后**彻底关闭 TUN 并撤回路由**，图标变红；
  UI 每 5 秒重试一次（重建前先做健康检查，不过就不建网卡），
  恢复后重新拉起 TUN，图标变绿。

健康检查的目标是 `google.com/generate_204` + `github.com`，**全部通过**才算健康；
默认连续 3 次失败才判定失效（3 × 5s ≈ 15s），避免代理客户端一次抖动就拆路由。

### 7. 生命周期与异常清理

- `instance.Acquire("Local\\proxy-auto-tun")`：Windows 命名互斥锁，第二个实例直接提示并退出。
- 退出顺序固定为 **撤路由 → 关网卡 → 释放看门狗**，清理完成后打印
  `[+] 路由已清理，网络安全退出`；托盘退出时先清理、后 `Remove()` 托盘图标，
  不会出现"界面没了但路由还挂着"的断网状态。
- 进程被强杀时由看门狗子进程兜底清理（见第八节）。

## 六、并发模型（协程生命周期）

整个程序只有四类协程，全部挂在 `lifecycle.Group` 上：共享一个 `context`，
登记在同一个 `WaitGroup`，退出时逐个等它真的返回。

```
                 ┌──────────────────────────────────────────┐
                 │  main goroutine / 托盘消息循环             │
                 └───────────────┬──────────────────────────┘
                                 │
        ┌────────────────────────┼────────────────────────┐
        ▼                        ▼                        ▼
  信号协程                  控制 actor                 数据面协程
  os.Interrupt → cancel    Start/Stop 串行执行          gVisor 每条连接一个
        │                        │ 状态机 ticker 5s          │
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
2. **数据面有背压。** DNS 双查询每条最多两个协程，用容量 64 的信号量限流；
   连接关闭时取消在途查询，避免"连接已关、协程还在写"。
3. **关闭可验证。** `Shutdown` 超时不是静默返回，而是返回仍未退出的协程名，
   日志里会写清是谁卡住了。`lifecycle/group_test.go` 用 20 轮创建/销毁断言
   进程协程数不增长，这是"0 泄漏"的可执行证据。

## 七、编译

依赖只有 `sing-tun`（含 gVisor）、`gogpu/systray`（纯 Go 托盘）与 `golang.org/x/sys`。
**`with_gvisor` 标签是必须的**，否则协议栈是空壳，启动时会直接报错提示。

```bash
# 国内网络建议先设置镜像（sum.golang.org 常被墙）
go env -w GOPROXY=https://goproxy.cn,direct
go env -w GOSUMDB=off

go mod tidy

# 唯一需要的产物：GUI 子系统 + 单 exe 双形态
go build -tags with_gvisor -trimpath -ldflags "-s -w -H windowsgui" -o pxt.exe ./app/cmd
```

> 必须是 `-H windowsgui`：这样资源管理器双击时 Windows 不会创建控制台，实现零闪现；
> CLI 模式由程序启动时 `AttachConsole(父终端)` 恢复输出。
> 若改成控制台子系统，双击就会闪一个黑框（虽然程序会立刻隐藏）。

### 单文件发布：内嵌 sing-box

发布版把 sing-box 引擎嵌进 `pxt.exe`，用户只下载一个文件：

```powershell
# 1) 准备引擎（CI 会自动下载）
Copy-Item support/engine/sing-box.exe app/cmd/sing-box.exe

# 2) 带 bundle_engine 构建
go build -tags "with_gvisor bundle_engine" -trimpath -ldflags "-s -w -H windowsgui" -o pxt.exe ./app/cmd
```

首次启动会把内嵌引擎释放到 `%LOCALAPPDATA%\proxy-auto-tun\engine\sing-box.exe`，
之后直接复用；`engine.json` 仍可作为外部引擎的覆盖配置。GitHub Actions 的
`build-release` 工作流就是按这个方式构建并发布单个 `pxt.exe`。

### exe 里的资源：UAC 清单 + 应用图标

`app/cmd/app.manifest`（`requireAdministrator` + `PerMonitorV2` DPI）与 `app/cmd/app.ico` 由
`rsrc` 编进两个 `.syso` 文件，Go 链接器会自动把同目录的
`app/cmd/rsrc_windows_amd64.syso` / `app/cmd/rsrc_windows_arm64.syso` 链接进去：

- 资源管理器因此显示 **UAC 盾牌覆盖层**；
- 双击时先由 Windows 完成提权；
- DPI 感知让托盘图标尺寸查询拿到真实值（这是图标不糊的前提）。

修改清单或图标后重新生成：

```bash
go run support/tools/genicon/main.go -ico app/cmd/app.ico                 # 重新生成 ui/iconbase.go + app/cmd/app.ico
powershell -ExecutionPolicy Bypass -File support/tools/genwinres.ps1
```

Wintun 的 `wintun.dll` 已由 `sing-tun` 通过 `go:embed` 内嵌，**不需要单独下载 DLL，也不需要装驱动**（创建适配器时才需要管理员权限）。
托盘图标完全由标准库 `image` / `image/png` / `image/draw` 绘制，`systray` 也不需要 CGO 或额外的 DLL。

图标生成/预览工具（开发期用，不参与编译）：

```bash
go run support/tools/genicon/main.go -ico app/cmd/app.ico                            # 多尺寸 Base64 + app/cmd/app.ico
go run support/tools/iconpreview/main.go -out preview.png -scale 8 -sizes 16,20,24,32,48
```

## 八、运行

```powershell
# 1) 只探测与体检，不改动系统网络（仍然需要管理员：exe 清单要求提权）
.\pxt.exe --dry-run

# 2) 终端里正式运行：纯 CLI，日志打印在同一个终端，不创建托盘，Ctrl+C 优雅退出
.\pxt.exe

# 3) 显式托盘模式（从终端启动时保留控制台日志；右键菜单启停）
.\pxt.exe --tray --log-file pxt.log

# 4) 双击 pxt.exe（无参数）：GUI 子系统，零控制台闪现，只注册托盘
#    不会打开任何终端窗口

# 5) 计划任务/无控制台场景强制 CLI（配合日志文件）
.\pxt.exe --tray=false --log-file pxt.log

# 6) 明确指定代理、缩短检查间隔、并把 IPv6 一并黑洞掉
.\pxt.exe --proxy 127.0.0.1:57777 --interval 5s --hijack-ipv6
```

### 参数

| 参数 | 默认 | 说明 |
|---|---|---|
| `-proxy` | 空（自动扫描） | 指定代理地址，如 `127.0.0.1:57777` |
| `-ports` | 内置列表 | 自定义扫描端口，逗号分隔（内置列表含 57777） |
| `-user` / `-pass` | 空 | 代理认证 |
| `-dns` | `1.1.1.1:53` | 代理侧解析器；本地/国内域名仍优先走局域网 DNS |
| `-tun` | `pxtun0` | 网卡名 |
| `-mtu` | `1500` | 可调大到 9000 提升吞吐 |
| `-interval` | `5s` | 健康检查周期 |
| `-timeout` | `3s` | 单个目标的超时 |
| `-fail-threshold` | `3` | 连续失败几次判定失效（3 × 5s ≈ 15s 内降级，避免抖动） |
| `-hijack-ipv6` | `false` | 同时劫持 IPv6（TUN 无 v6 地址，等于黑洞，防泄漏） |
| `-exclude` | 空 | 额外直连的地址或网段，逗号分隔（`10.0.0.0/8,1.2.3.4`） |
| `-lan-direct` | `true` | 自动探测局域网网段/网关并加入直连白名单 |
| `-dry-run` | `false` | 只探测 + 体检（仍需管理员：exe 清单要求提权） |
| `-loop-guard` | `true` | 自动排除代理进程出站地址 |
| `-log-file` | 空 | 日志写入文件（托盘模式必填，否则看不到日志） |
| `-tray` | `false` | 强制托盘模式；`--tray=false` 强制 CLI。默认按“终端/双击”自动判断 |

## 九、退出与清理（三层保险）

1. **正常退出**：`Ctrl+C`（CLI / 从终端启动的托盘）或托盘菜单"退出" → 信号/UI 协程请求取消 → 状态机与探测协程退出 → 控制器 `Stop()` 串行执行 `撤路由 → 关网卡 → 释放看门狗`，随后打印 `[+] 路由已清理，网络安全退出`。托盘会**先清理、后 `Remove()` 图标**。CLI 下第二次 `Ctrl+C` 会恢复系统默认处理（直接结束进程），由看门狗兜底。
2. **强杀 / 崩溃**：看门狗子进程阻塞在 stdin 管道上。主进程一死，管道立刻 EOF，子进程执行 `route.CleanupTunInterface()` 删除该网卡上的全部路由后退出。
   （之所以用管道而不是轮询 PID：管道关闭由内核通知，无论进程怎么死都不会漏。）
3. **连看门狗也死了**：`/1` 路由指向的网卡一旦失效，Windows 会自动跳过这些路由，流量回到默认路由——这是"不改默认路由"设计带来的兜底。

手工兜底（万一）：

```powershell
route delete 0.0.0.0 mask 128.0.0.0
route delete 128.0.0.0 mask 128.0.0.0
:: 残留的虚拟网卡可在「设备管理器 → 网络适配器」里禁用或卸载 pxtun0
```

## 十、已知限制

- **WinTun 需要管理员**：不改路由、不建网卡就无法全局劫持，这是系统约束。
- **HTTP 代理没有 UDP**：QUIC / 部分游戏联机会退回 TCP；要全量 UDP 请用 SOCKS5。
- **代理服务器地址动态变化**：环路防护每次健康检查（默认 5s）复查一次，极端情况下新 IP 出现后的几秒内可能有一次环路重试，之后自愈。
- **IPv6 默认不劫持**：如果本机 IPv6 可用，应用仍可能走 v6 直连（泄漏）。需要严格时加 `--hijack-ipv6`。
- **Linux / macOS 的路由实现**基于 `ip` / `route` 命令，属"可用但未像 Windows 那样逐项验证"的状态；Windows 分支是主目标。
- **TUN 只接管发往公网 DNS 的 53 端口**：如果系统 DNS 指向局域网路由器（如 `192.168.3.1`），
  这些查询本来就走物理网卡直连、不经过 TUN，因此本地域名和国内解析天然正常；
  `--dns` 分流主要用于那些确实进入 TUN 的 53 查询（例如系统 DNS 被设成 `8.8.8.8`）。
  浏览器若启用 **DoH（HTTPS 443）**，不走 53 端口，本文的 DNS 分流无法介入。
- **国内 IPv4 站点仍会经代理**：DNS 分流只解决“解析到哪个 IP”，不改变
  “连接走代理”这件事。本工具不再做 chnroute 或域名集——实测把 8000+ 条国内路由
  灌进系统路由表会拖慢 DNS 解析和连接建立，已回滚。代理客户端 TUN 接管模式也实测过：
  `vgate0` 会丢弃国外裸 IP，不能替代自建 TUN，已移除。
- **需要内网穿透代理的少数场景**（例如必须经代理访问 `10.0.0.0/8` 的办公网），加 `--lan-direct=false` 并自行用 `--exclude` 精确放行。
- **托盘图标需要真实桌面会话**：在无交互桌面的自动化环境里无法截图验证托盘是否显示（本机自动化截图只能得到黑屏），图标本身的尺寸/颜色/描边/透明背景由 `ui/icon_test.go` 覆盖，最终外观请在桌面环境里人工确认一次。
- **单 exe 的代价**：二进制是 GUI 子系统，双击零闪现；从终端启动时程序会 `AttachConsole` 回父终端，
  但 shell 不会等待（命令立刻返回提示符，日志仍持续输出）。`requireAdministrator` 清单意味着
  `--dry-run`、`--help` 也会触发 UAC，这是 Windows 的安全边界，无法在用户态绕过。
- **单实例锁按登录会话生效**（`Local\proxy-auto-tun`）：不同用户会话可以各跑一个实例；如需全局唯一得改用 `Global\`，但那样非管理员会话会因权限失败。托盘 Tooltip 受 Win32 限制，最长约 127 个字符，超长部分会被系统截断。

## 十一、测试

```bash
go test -tags with_gvisor ./...
```

- `proxy/proxy_test.go`：内置最小 SOCKS5 / HTTP CONNECT 服务端，覆盖协议探测、TCP 隧道、UDP ASSOCIATE 回环、超时、并发扫描跳过死端口。
- `netstack/proc_windows_test.go`：用"测试进程自己监听一个端口"来验证 `GetExtendedTcpTable` 的端口/PID 解析（曾踩过：端口字段在 DWORD 前两字节而非后两字节）。
- `netstack/route_windows_test.go`：断言 `MIB_IPFORWARD_ROW2`/`IP_ADDRESS_PREFIX`/`SOCKADDR_INET` 的尺寸与字段偏移（104/32/28、12、44、84），防止 syscall 结构体对齐出错。
- `health/check_test.go`：验证"所有目标都通过才算健康"以及 5xx / 端口关闭的判定。
- `netstack/scan_test.go`：用假网卡数据验证过滤规则（隧道网卡、本程序 TUN、未启用网卡）、IPv4 网关优先、回环不进路由表、`DirectSet` 对路由器/NAS/链路本地的命中。
- `netstack/route_windows_live_test.go`：只读真实转发表，确认局域网网段已有 on-link 路由（实测 `192.168.3.0/24 → if=21, metric=256`），这是"不重复插入、撤销不误删"的前提。
- `netstack/handler_test.go`：DNS 53 端口必放行（哪怕目标是内网 DNS）、局域网 UDP 必拒绝、HTTP 代理下 QUIC 必拒绝、组播/回环必拒绝。
- `netstack/dns_test.go`：DNS 报文解析、私网答案识别、本地/国内/海外分类，以及「本地 DNS + 假代理」的双查询竞速（nas.lan/百度取本地、Google 取远端干净答案）。
- `state/machine_test.go`：直连持续失败只通知一次降级、恢复后通知劫持、再次失效通知降级（托盘图标红/绿切换的依据）。
- `app/state_test.go`：状态中文名、默认配置归一化、`--exclude` / `--ports` 解析。
- `ui/icon_test.go`：16~48px 八个 DPI 档位都能解码、右下角圆点三色正确、白色描边存在、背景透明、按 `(状态,尺寸)` 缓存。
- `app/instance_windows_test.go`：命名互斥锁第二次申请必须返回 `ErrAlreadyRunning`，释放后可重新申请。
