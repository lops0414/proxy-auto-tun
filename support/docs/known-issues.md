# 已知问题 / 待办

## NATIVE-001 浏览器国内网站访问变慢

- 状态：OPEN
- 报告时间：2026-12-04
- 来源：用户实测
- 严重度：P1（影响日常体验）

### 现象

native 数据面启用后，浏览器打开国内网站访问变慢。

### 当前不做的事

- 不修改上游提供商系统代理/端口/进程；
- 不为绕过问题停 pxt 或撤 TUN；
- 不把“慢”直接归因于提供商，先做 A/B 定位。

### 待排查假设

1. 浏览器是否真的走系统代理，还是被 `/1` 路由带进 TUN；
2. 若进 TUN，`handler_tcp.go` 的 150ms 首包等待 + SNI 嗅探
   是否让国内站点多连接场景变慢；
3. 浏览器 QUIC/UDP 是否因 TUN 不可用而回退 TCP，增加连接延迟；
4. 上游提供商对国内域名是否本身走了较慢出口；
5. 系统代理 + TUN 共存时，浏览器 DNS/连接复用是否异常。

### 下次验证步骤

1. 记录同一国内站点在 pxt 停止/启动下的 TTFB、DomContentLoaded、Load；
2. 查看 pxt 日志是否有该浏览器的 `tcp 域名保留` 记录，判断是否进 TUN；
3. 只读检查系统代理、浏览器代理设置；
4. 若确认进 TUN，先测降低/取消 150ms 首包等待的 A/B；
5. 若确认走系统代理，转查提供商国内路由，不改 pxt。

### 复核结果（2026-12-06）

浏览器 headless Edge 经系统代理，pxt ON/OFF 对照：

```text
pxt ON:
  baidu   TTFB 159ms / DCL 798ms
  qq      TTFB 351ms / DCL 未捕获
  taobao  ERR_CONNECTION_CLOSED
  bilibili ERR_CONNECTION_CLOSED

pxt OFF:
  baidu   TTFB 202ms / DCL 749ms / Load 2072ms
  qq      TTFB 837ms / DCL 1866ms / Load 5800ms
  taobao  TTFB 81ms  / DCL 800ms / Load 4720ms
  bilibili TTFB 286ms / DCL 1131ms / Load 1731ms
```

- 浏览器本身没有出现 `www.baidu.com` 的 `tcp 域名保留`，说明浏览器主连接走系统代理，
  不是直接进 TUN；
- 150ms 首包等待/SNI 嗅探不是本次差异主因（baidu/qq 的 pxt ON 数据并不更慢）；
- **pxt ON 时 taobao/bilibili 失败、OFF 时正常**，说明 pxt 仍影响了浏览器链路；
- pxt 日志出现提供商出站被反复 `tcp 域名保留`、随后才加入排除，
  指向 NATIVE-003 的环路防护竞态。

### 结论

NATIVE-001 不是“浏览器进 TUN + SNI 慢”，而是 **提供商进程出站被 TUN 捕获** 的竞态；
见 NATIVE-003。

## NATIVE-002 运行中换上游仍走 Stop+Start

- 状态：OPEN
- 严重度：P1
- 违反：项目目标基线第 4 条
- 位置：`app/upstream_watch.go`

### 现象

候选验证成功后执行：

```go
c.stop()
c.start(context.Background())
```

`stop` 会清理 `pxtun0`、路由和 fake-IP/DNS 状态，`start` 再重建；在途连接被重置。
这是 pxt 自己制造的架构性断流，不是 sing-box 残留。

### 目标行为

- `netstack` 暴露 `UpdateUpstream(addr)`；
- 只替换出站 SOCKS5/HTTP 客户端目标；
- TUN、路由、fake-IP/DNS 全部存活；
- 旧连接保留到自然结束，新连接走新上游；
- controller 在候选验证成功后调用它，不调用 `Stop+Start`。

### 验收

- `pxtun0` ifIndex 不变；
- 路由表不重装；
- 长连接切换瞬间不断；
- 新连接成功；
- TIME_WAIT 不翻倍。

### 备注

在实现并验收前，不允许在文档/提交里声称“上游切换已无断流”。
## NATIVE-003 环路防护竞态：提供商出站被 TUN 捕获

- 状态：OPEN
- 严重度：P1
- 关联：NATIVE-001
- 位置：`app/machine.go` 的 `syncExcludes` / `netstack` TUN 全局 `/1` 路由

### 现象

TUN 的 `/1` 路由是全局的，提供商进程自己的出站连接也会进入 TUN。
环路防护依赖 `RemoteAddrs(proxyPID)` 轮询，把提供商当前远端地址加入直连排除表；
但轮询间隔约 5 秒，提供商新建连接的目标 IP 在加入排除前会先被 pxt 抓进 TUN，
造成：

- pxt 对提供商出站反复做 `tcp 域名保留`；
- 随后才出现“环路防护: 排除代理服务器”；
- 期间浏览器（走系统代理）出现慢、重试或 `ERR_CONNECTION_CLOSED`。

### 证据

pxt 日志：

```text
tcp 域名保留: 106.3.18.211 -> remotedesktop-api-cn.allawntech.com
... 重复多次 ...
路由: 直连网段 106.3.18.211/32 -> 接口 19
环路防护: 排除代理服务器 106.3.18.211
```

pxt ON/OFF 浏览器对照见 NATIVE-001：taobao/bilibili 只在 pxt ON 时失败。

### 目标行为

- 提供商进程的出站流量必须在 TUN 层之外（按进程/套接字排除），
  不能依赖“发现远端 IP 后补路由”的轮询；
- 不允许用 relay/本地转发给提供商出站兜底；
- 不允许修改提供商进程/端口/设置；
- 修复后浏览器经系统代理的站点在 pxt ON/OFF 下行为一致。

### 候选方案（需证明不增加每流 TCP）

1. WFP 按进程 ID 排除提供商出站（最彻底，但需要内核/WFP 权限）；
2. 更快的套接字/远端地址同步（只能缓解竞态，不能根治）；
3. 在 TUN 层按源进程识别并绕过（需要 Windows 进程/端口映射，仍需谨慎）。

### 验收

- 浏览器打开 taobao/bilibili 在 pxt ON/OFF 下均可完成；
- pxt 日志不再出现提供商出站的反复域名保留/排除竞态；
- 不增加每流额外 TCP，不引入 relay。
### 250ms 轮询实验（已回滚）

把环路排除同步从 5s 健康检查改成 250ms 串行轮询后：

```text
baidu      TTFB 514ms / DCL 2456ms / Load 3962ms
qq         TTFB 164ms
taobao     TTFB 19136ms
bilibili   TTFB 19401ms
```

技术性失败从 `ERR_CONNECTION_CLOSED` 变成 19 秒级慢，仍然不可接受；
日志仍显示提供商出站先被 `tcp 域名保留` 捕获，再补排除路由。
该实验已从代码回滚，不保留 250ms 轮询。
## NATIVE-003 调查结论（2026-12-06）

结论：**在“纯用户态、不引入内核驱动、不增加每流 TCP、不改提供商”的约束下，
Windows 没有能把提供商进程出站从全局 TUN 中剥离出来的路线。**

- WFP 用户态 filter 只能 permit/block，不能改路由/接口，否决；
- WFP callout 重定向的官方语义就是“重定向到本地用户态代理，再开另一条连接”，
  等于 relay + 每流多一条 TCP，违反硬约束，否决；
- WinDivert NETWORK 层没有 PID 信息，且 outbound 注入不能靠 IfIdx 改出口，否决；
- WinDivert SOCKET 层只有“connect 门控 + 放行前补 `/32`”这个条件可行原型，
  但需要第三方签名内核驱动，且只覆盖已 connect 的 TCP，UDP/QUIC/DNS 不覆盖，
  门控同步语义也未核实。

正式决定：

1. **当前不实现按进程排除，不引入 WFP callout / WinDivert 生产代码**；
2. NATIVE-003 在文档中标记为 **Windows 路由模型下的架构限制**，
   保留 `/32` 目标排除 + 轮询作为合规兜底，不宣称修复；
3. 浏览器在提供商新远端 IP 首次连接时仍可能出现慢/失败，必须如实记录；
4. 只有用户明确放宽“零驱动”约束后，才做 WinDivert SOCKET 层
   connect 门控的 PoC；PoC 先验证 connect 是否真的被挂起，再谈生产化。

不选 WFP callout 的原因不是“难”，而是它的重定向语义本身就违反
“禁止 relay / 每流不增加本地 TCP”的项目基线。

### 硬约束下的替代方向

- 接受 NATIVE-003 的偶发慢/失败，保留目标 IP 排除兜底；
- 或调整产品架构（例如不再做全局 TUN、改成按应用分流），而不是在 TUN 内打补丁；
- 任何新方案必须先证明不增加每流 TCP，再讨论驱动与签名。
## WFP PERMIT 实测（2026-12-06）

按“ALE_AUTH_CONNECT_V4 + FWP_ACTION_PERMIT”方案做了独立工具实测：

- VS 18 + Windows SDK 22621 编译 `support/bench/wfp-permit-test.c`；
- 通过已提权的 pxt 启动，成功添加过滤器：
  `PERMIT filter added: id=406399 app=C:\Windows\System32\curl.exe`；
- 过滤器存活期间执行：
  `curl --noproxy '*' https://example.com/` → 200；
- pxt 仍记录：
  `tcp 域名保留: 172.66.147.243 -> example.com`。

结论：**WFP `FWP_ACTION_PERMIT` 只影响 WFP 自身的 permit/block 决策，不改变 Windows 路由选择。**
pxt 的 `/1` 是路由劫持，不是 WFP 重定向，因此 PERMIT 过滤器无法把提供商/应用从 TUN 里“放行”出去。
这条路不能消除 NATIVE-003 竞态；不再作为候选。

测试工具源码保留在 `support/bench/wfp-permit-test.c`，仅作诊断，不作为生产代码。
## WinDivert 路线受阻（2026-12-06）

尝试官方 `WinDivert-2.2.2-A.zip`：

```text
下载成功: 405137 bytes
Expand-Archive 失败:
Operation did not complete successfully because the file contains
a virus or potentially unwanted software.
```

Windows Defender 将 WinDivert 包按 PUA/病毒拦截，未解压出 DLL/SYS。
不擅自关闭 Defender、不加白名单；这需要用户安全策略决策。

同时本机 `UEFISecureBootEnabled=1`，自研 test-signed 驱动也无法加载。
因此在当前安全策略下，NDIS/WFP 内核路线和 WinDivert 路线都不可执行。