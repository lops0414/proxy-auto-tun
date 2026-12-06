# proxy-auto-tun

Windows 下的 TUN 透明代理客户端。自动探测本机上游代理，用 TUN 接管不想走系统代理的流量；
上游按域名白名单出口，所以 TUN 侧使用 **fake-IP / TLS SNI / HTTP Host 保留域名**，
而不是把真实 IP 直接丢给上游。

单个 `pxt.exe` 使用 **原生 Go 数据面**（netstack + sing-tun/gVisor），不启动、不释放 sing-box；
同时支持命令行（CLI）与系统托盘（GUI）。浏览器继续走上游提供商管理的系统代理，
pxt 不修改系统代理、不修改上游端口。

### 「自主可控」的准确边界

**已经做到的：**

- 移除 sing-box 运行时：源码、内嵌 `sing-box.exe`、Release 下载/释放步骤全部删除；
- `go list -deps -tags with_gvisor ./app/cmd` 的依赖图里没有 `sing-box`；
- TUN 生命周期、fake-IP、SNI/Host 嗅探、SOCKS5/HTTP 上游、路由、清理、watchdog
  全部由 pxt 自己的代码控制，不再是一个外部黑盒进程。

**仍然存在的第三方依赖：**

- TUN 设备与用户态协议栈使用 `sing-tun` / gVisor 库；
- 它们不是 sing-box 的 inbound，但仍是第三方 Go 库。

所以准确说法是：**已去掉 sing-box 运行时，数据面自主可控；不是“零第三方依赖/从零实现 TCP/IP”。**

### 当前阶段唯一目标基线

完整基线见 [support/docs/project-baseline.md](support/docs/project-baseline.md)。当前只做五件事：

1. **浏览器走系统代理，pxt 不管**；不改系统代理、不做浏览器集成；
2. **pxt 只管不吃系统代理的程序**：git / pip / npm / go / docker 等；
3. **TUN 常驻，别乱拆**：启动早期创建；上游不可用时只读系统代理地址预建；
   恢复时只恢复连接，不重建网卡/路由；
4. **上游换了别断**：候选验证成功后调用 `UpdateUpstream(addr)`，
   不销毁 TUN、不重装路由、不重建 fake-IP/DNS；在途连接自然结束；
   **禁止用 `Stop+Start` 处理上游切换**；
5. **连接级兜底**：超时/重试/健康检查；不是 relay，不增加每流 TCP。

当前代码差距：`app/upstream_watch.go` 仍用 `Stop+Start` 切换上游，见
[support/docs/known-issues.md](support/docs/known-issues.md) 的 NATIVE-002；
本 README 描述的是目标行为，不把未实现的 `UpdateUpstream` 写成已完成。



## 一、当前架构

```text
应用（git / pip / npm / go / docker / 其他不吃系统代理的程序）
        │
        ▼
┌───────────────────────────────┐
│ pxt.exe（原生 TUN + 托盘）     │
│  - 探测上游协议/端口            │
│  - TUN pxtun0                  │
│  - fake-IP DNS                 │
│  - TLS SNI / HTTP Host 嗅探     │
│  - 控制口 / 上游事件驱动        │
└───────────────┬───────────────┘
                │ SOCKS5/HTTP（域名）
                ▼
        上游本地代理（动态探测）──► 互联网
```

### fake-IP / SNI 域名保留

上游按**域名白名单**决定出口。TUN 如果只把真实 IP 交给上游，上游看不到域名，白名单无法匹配。
因此原生数据面同时支持两条路径：

- 显式向 TUN DNS 查询时，公网域名返回 `198.18.0.0/16` 内的 fake-IP，TUN 出站前还原域名；
- 系统 DNS 仍返回真实 IP 时，用 **TLS ClientHello SNI / HTTP Host** 还原域名；
- 两条路径最终都以**域名**交给上游；
- `.lan` / `.local` 保留本地 DNS 解析，不走 fake-IP。


### 浏览器与系统代理

浏览器继续走**上游提供商设置的系统代理**，pxt 不修改它、也不做浏览器集成。
pxt 的 TUN 负责其他不吃系统代理的程序。这是刻意的共存设计：

- 浏览器 → 系统代理 → 上游；
- git / pip / npm / go / docker 等 → pxt TUN → 上游。

### 启动发现：缓存优先，不盲扫

1. 先读 `%LOCALAPPDATA%\proxy-auto-tun\upstream.json`，探测上次成功的上游；
2. 缓存失效时，枚举本机真实监听端口（排除 pxt 自己的控制口和 1024 以下系统端口）；
3. 对监听端口**并行**做 SOCKS5 / HTTP CONNECT 严格验证；
4. 成功后写回 `upstream.json`。

### 运行中：端口事件驱动 + 候选者探测

运行中不再做全端口扫描，而是以操作系统 TCP 监听表作为事件源：

```text
每 10 秒读取一次 TCP 监听表（只读，不建连接）
        │
        ├─ 当前上游端口仍在监听 → 什么都不做
        │
        └─ 当前端口消失（事件）
                │
                ▼
        选择唯一新候选
        （基线之外唯一新增监听端口；没有唯一候选就不切换）
                │
                ▼
        只对该候选做一次最小协议验证
        （SOCKS5 / HTTP CONNECT，最多 1~2 条连接）
                │
        ┌───────┴────────┐
       成功              失败
        │                 │
   UpdateUpstream    不切换、不扫描
   （目标行为）       同一候选 60 秒内不重试
```

约束：

- 当前端口还活着时，运行中**不发起任何探测连接**；
- 不做 27 端口全量并发扫描；
- 候选验证失败不会切换，也不会退化成全端口扫描；
- 主动全端口验证只发生在启动、手动启停、数据面未运行时。

### 上游暂时不可用时先预建 TUN

pxt 启动时如果上游端口暂时没在监听，会**只读**系统代理地址，预先用该地址创建 TUN；
上游恢复时只恢复连接，不再重建网卡。这样模型请求不会正好撞上 TUN 创建/路由切换。

这只读取系统代理地址，不修改提供商设置；地址也不是硬编码。
### TUN 启停瞬断：根因与最佳实践

以下时间线是迁移前、仍由 sing-box 提供 TUN 时的历史现象，用于解释为什么 pxt 现在坚持
“预建 TUN、恢复不重建”：

本机实测时间线：

```text
01:06:22  （迁移前）sing-box / TUN 启动
01:07     模型请求 Connection error
01:xx     停止 pxt 数据面后，直连恢复
```

同时，模型端点经 TUN 访问本身是通的（返回 404，说明 TLS/HTTP 链路正常），
`TIME_WAIT` 也没有在那一刻打满。因此这次断流不是扫描、不是域名白名单，
而是 **TUN 创建/路由切换时，在途连接被网络栈重置**。

公开资料也支持这个结论：

- sing-box TUN 的 `auto_route` 会安装路由和规则；`route.auto_detect_interface`
  用于把出站绑定到物理网卡、避免 TUN 回环；
- mihomo PR #2978 在重连逻辑中明确写明：
  “Existing connections can still be interrupted during the reconnect.”

**硬性最佳实践：**

1. **保持 pxt/TUN 常驻**，不要在模型请求、SSH、长连接下载进行中启停或重建 TUN；
2. 上游暂时不可用时，pxt 先用**只读系统代理地址预建 TUN**；
   上游恢复时只恢复连接，**不重建网卡/路由**；
3. 必须在长连接活跃时重启 TUN 的，先明确告知会重置在途连接，让客户端重试；
4. 不要把 TUN 启停瞬断误判成端口扫描；扫描已改为监听表事件驱动；
5. 禁止 relay/本地热转发，避免用“零重启”换来更严重的端口耗尽。

参考（均为公开 issue / 官方文档，非绝对保证）：

- sing-box TUN 官方文档：<https://sing-box.sagernet.org/configuration/inbound/tun/>
- sing-box Route 官方文档：<https://sing-box.sagernet.org/configuration/route/>
- sing-box #3731：`systemctl reload sing-box` 会重置现有 inbound/outbound 连接：
  <https://github.com/SagerNet/sing-box/issues/3731>
- sing-box #4678：仅更新 DNS 也会终止已建立的 TUN TCP 连接：
  <https://github.com/SagerNet/sing-box/issues/4678>
- proxy-router #38：TUN 模式硬切换会重置所有 IPv4 连接，建议保持进程 + TUN 存活、
  只做 outbound 级更新，避免拆掉 TUN：
  <https://github.com/Emanboiee/proxy-router/issues/38>
- mihomo #2978：重连期间现有连接仍可能被中断：
  <https://github.com/MetaCubeX/mihomo/pull/2978>

**由此得到的最佳实践：**

- 上游端口消失/恢复时，优先**保持 TUN 进程和网卡存活**，只改变 outbound；
- 上游暂时不可用时先预建 TUN，恢复时不要再拆/建 TUN；
- 不要在长连接活跃时做配置 reload、DNS-only 更新或进程硬重启；
- 如果必须重建 TUN，明确接受在途连接会被重置，并让客户端重试。

### 为什么不做本地热转发（硬性禁止）

曾经尝试让 sing-box 先连 pxt 的本地转发端口，以便上游换端口时不重启 TUN；
但实测每连接会变成 **sing-box → relay → 上游** 两条 TCP，TIME_WAIT 直接翻倍，
默认 16K 动态端口很快耗尽，出现 `Only one usage of each socket address` 和更严重的断流。

**项目规则：禁止 relay / 本地热转发。** 上游端口变化时**不得用 `Stop+Start`**；
候选验证成功后只调用 `UpdateUpstream(addr)`，保持 TUN、路由、fake-IP/DNS 存活。
只有 TUN 参数/协议栈变更或进程硬重启才允许重建，并提前告知会重置在途连接。
任何“零重启切换”方案都必须先证明不会增加每流本地连接数，并取得明确同意。

正常 stop 和强杀清理均已实测；异常退出由 watchdog 兜底，但 watchdog 自身失败时仍可能残留，需要管理员检查。

扫描使用 goroutine 并行，启动日志会打印 `GOMAXPROCS` / `NumCPU`。


## 二、目录结构

当前为 **6 个 Go 包**：

```text
proxy-auto-tun/
├── go.mod / go.sum
├── AGENTS.md / README.md
├── pxt.exe                  # 构建产物
│
├── app/
│   ├── cmd/                 # main 包：入口与 Windows 资源
│   │   ├── main.go
│   │   ├── console_*.go / elevate_*.go / hidecmd_*.go / takeover_*.go
│   │   ├── app.manifest / app.ico
│   │   └── rsrc_windows_*.syso
│   ├── control.go           # 本地 IPC 控制口
│   ├── check.go             # 连通性检查
│   ├── instance_*.go        # 单实例
│   ├── group.go             # 协程组
│   ├── machine.go           # 状态机
│   ├── session.go           # 内置 TUN 会话
│   ├── controller.go        # 启停控制器
│   └── state.go / mode.go
│
├── netstack/                # 网络栈：网卡/路由/TUN/DNS/看门狗
├── proxy/                   # SOCKS5 / HTTP 客户端与探测
├── ui/                      # 系统托盘与菜单
├── platform/                # 日志等平台基础件
└── support/                 # 辅助目录
    ├── bench/               #   测速脚本
    ├── docs/                #   文档图片
    ├── scripts/             #   pxt-ctl.ps1 / revert-ports.cmd
    ├── tools/               #   开发工具
    └── rollback/            #   人工回滚用的 bundled 二进制
```

`app/cmd` 是 main 包；其余五个目录各一个 Go 包，合计 6 个。

## 三、构建

```powershell
go env -w GOPROXY=https://goproxy.cn,direct
go env -w GOSUMDB=off
go mod tidy

# 原生数据面单文件构建（发布/日常都用这个）
go build -tags with_gvisor -trimpath -ldflags "-s -w -H windowsgui" -o pxt.exe ./app/cmd
```

不再需要下载/内嵌 sing-box，也不需要 `bundle_engine` 构建标签。

### GitHub Actions

`.github/workflows/release.yml` 会在 `v*` tag 时：

1. `go build -tags with_gvisor` 生成原生单文件 `pxt.exe`；
2. 上传 artifact；
3. 创建 GitHub Release，**只发布一个 `pxt.exe`**。

```powershell
git tag v1.0.0
git push origin v1.0.0
```

GitLab → GitHub 的 mirror 需要同步 **tags**，否则 GitHub 不会收到 tag 推送。

### 回滚

`support/rollback/pxt-bundled.exe` 是移除引擎源码前保留的、带内嵌引擎的完整二进制。
需要回滚时：

```powershell
Copy-Item support\rollback\pxt-bundled.exe pxt.exe -Force
schtasks /End /TN proxy-auto-tun
schtasks /Run /TN proxy-auto-tun
```

回滚后仍只读上游系统代理设置；不要改提供商端口。

## 四、运行

### 双击 / 托盘

双击 `pxt.exe`：GUI 子系统，无控制台闪现，进入托盘。

托盘菜单：

- 启动代理 / 停止代理；
- 状态：运行中 / 已停止；
- 退出。

启停只控制原生 netstack 数据面，pxt/supervisor 保持常驻；停止后可再次启动，不需要重启 pxt。

### 终端 CLI

```powershell
# 只探测与体检，不创建 TUN
.\pxt.exe --dry-run

# CLI 正式运行
.\pxt.exe

# 显式托盘
.\pxt.exe --tray --log-file pxt.log

# 强制 CLI（计划任务/无控制台）
.\pxt.exe --tray=false --log-file pxt.log
```

### 计划任务 + 本地 IPC（免 UAC）

已一次性安装高权限计划任务后：

```powershell
schtasks /Run /TN proxy-auto-tun

powershell -NoProfile -ExecutionPolicy Bypass -File .\support\scripts\pxt-ctl.ps1 status
powershell -NoProfile -ExecutionPolicy Bypass -File .\support\scripts\pxt-ctl.ps1 stop
powershell -NoProfile -ExecutionPolicy Bypass -File .\support\scripts\pxt-ctl.ps1 start
```

`pxt-ctl.ps1` 读取 `%LOCALAPPDATA%\proxy-auto-tun\control.json`，通过本地 token 控制口请求退出/探活；
停止仍走正常清理流程，不需要再次提权。

### 日志位置

日志与运行文件都在：

```text
%LOCALAPPDATA%\proxy-auto-tun\
├── tray.log              # pxt 自身日志（任务/托盘）
├── upstream.json         # 上次成功的上游地址
└── control.json          # 运行中才有，本地 IPC 端点
```

托盘右键菜单里的 **查看日志** 会直接在资源管理器里定位 `tray.log`（没有则打开日志目录）。

### 常用参数

| 参数 | 说明 |
|---|---|
| `--proxy` | 手动指定上游地址，留空自动探测 |
| `--ports` | 自定义探测端口 |
| `--dns` | 远端解析器 |
| `--tun` / `--mtu` | TUN 名称与 MTU |
| `--exclude` | 额外直连网段 |
| `--lan-direct` | 自动扫描局域网并直连 |
| `--hijack-ipv6` | 同时黑洞 IPv6 |
| `--dry-run` | 只探测，不建 TUN |
| `--debug` / `--log-file` | 调试日志与文件日志 |
| `--install-task` / `--uninstall-task` | 安装/卸载计划任务 |
| `--revert-ports` | 恢复 Windows 默认动态端口范围 |

## 五、边界（重要）

这些是项目硬性规则，详见 [AGENTS.md](AGENTS.md)：

- 上游提供商的系统代理设置只读：不修改、不关闭、不重设；
- 不修改上游端口/进程/服务，端口只做动态探测；
- 不修改浏览器集成（不加代理策略、不加 `--no-proxy-server` 启动器）；
- 不停止 pxt 的 TUN；
- **禁止 relay / 本地热转发**，避免 TIME_WAIT 翻倍和端口耗尽；
- 不使用 chnroute / geoip / 域名集来替上游判断国内外；
- 只管理 pxt 自己的 TUN、路由、控制口、日志和上游指向。

## 六、测试

```powershell
go test ./...
go vet ./...
go build -tags with_gvisor ./...
```

## 七、验证摘要

### 已验证

```text
go test ./...                         通过
go vet ./...                          无输出
example.com 并发 40 次                40/40 200
opencode.ai/inference/go 并发 20 次   20/20 404（链路可达）
5MB HTTPS 限速长连接                  200 / 24.28s
git clone                             49.35 MB / 8.08s
go mod                                289 MB / 31.64s
pip / npm                             成功
正常 stop 清理                        pxtun0、/1 路由、进程全部清除
强杀清理                              pxtun0、/1 路由、进程全部清除
上游同端口暂停 38 秒                  pxt 不崩溃、TUN 保持
上游恢复                              同一 PID / ifIndex，路由恢复，example 200
```

### 未验证 / 不可验证

- 提供商不提供端口设置，**换新端口**的真实链路无法人为制造；
  候选切换决策由 `decideCandidate` / `uniqueNewPort` 单测覆盖；
- 系统 DNS 返回真实 IP 的 UDP/QUIC 没有域名可还原；
- IPv6 未纳入 TUN 接管；
- ECH、直接 IP、非 TLS/HTTP 流量没有域名可还原。

## 八、已知限制

- 上游按域名白名单决定能否出网；被上游拒绝的域名，TUN 和浏览器都会受影响，pxt 不绕过该策略。
- 直接写死 IP、不做 DNS 的应用没有域名可还原，只能按 IP 走上游。
- 浏览器继续使用系统代理，不经过 pxt TUN；这是当前明确的共存方案。
- 系统 DNS 返回真实 IP 时依赖 TLS SNI / HTTP Host 嗅探；直接 IP、ECH 或非 TLS/HTTP 流量没有域名可还原。
- 停止数据面时会清理 `pxtun0`；正常 stop 与手动强杀后的清理均已实测通过。
- 当前存在环路防护竞态 **NATIVE-003**：全局 `/1` 会捕获提供商进程自己的出站，
  轮询补排除有时间窗；浏览器系统代理访问部分国内站点可能失败/变慢。
  详见 [known-issues.md](support/docs/known-issues.md)。
## 九、WSL 环境约束（硬性）

本机 WSL 必须保持：

```ini
[wsl2]
networkingMode=mirrored

[experimental]
hostAddressLoopback=true
```

**禁止改为 `networkingMode=nat`。** NAT 模式下 WSL 不支持 localhost 代理，
会破坏 WSL → Windows `127.0.0.1` 的本地 HTTP 中转（DSH/WSL 依赖）。
WSL 排障只读，不改网络模式/路由；任何实验先备份、取得同意、结束后恢复。
## 十、宿主工具直连提供商（动态探测）

宿主 git / pip / npm / curl 等直接使用提供商本地代理，不经过 pxt，也不经过 WSL：

- 端口来自**只读**系统代理 `ProxyEnable` / `ProxyServer`，不写死；
- `configure-host-proxy.ps1` 写入 git/pip/npm 配置和用户 `HTTP(S)_PROXY`；
- `watch-host-proxy.ps1` 每 10 秒检测端口变化并刷新；
- Startup 中的 `start-host-proxy.vbs` 隐藏启动，不需要管理员；
- 浏览器仍走系统代理，不受影响。

详细说明与恢复步骤见 [support/docs/host-proxy.md](support/docs/host-proxy.md)。