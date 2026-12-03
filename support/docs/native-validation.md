# native 数据面验证记录

本文件记录 C 方案（原生 Go 数据面）的实测结果，不能替代未完成项。

## 环境

- Windows，pxt 以计划任务运行；
- 上游由提供商管理，pxt 只读系统代理地址；
- native 构建：`go build -tags with_gvisor`；
- 运行时无 `sing-box` 进程。

## 已实测

### 停止清理回归

```text
proxy_before ProxyEnable=1 ProxyServer=127.0.0.1:57777
pxt stopping: {"ok":true}
OK: pxtun0 absent
OK: no /1 routes on pxtun0
OK: no pxt process
cleanup check: OK
pxt running: {"ok":true,"pid":26788}
example=200
git github: 正常
proxy_after ProxyEnable=1 ProxyServer=127.0.0.1:57777
```

停止后 TUN、路由、进程都清理干净；重启后数据面恢复，系统代理未被修改。

### 上游暂停/恢复（同端口）

```text
06:43:16 代理不可用（连续 3 次）
06:43:16 路由: 已恢复系统默认路由（直连模式）
06:43:31 代理持续不可用，保持直连等待恢复
06:45:07 路由: 已劫持全部流量 -> pxtun0
```

- 暂停 38 秒期间 pxt 不崩溃，`pxtun0` 保持 ifIndex=47；
- 恢复后同一 pxt PID=26788、同一 ifIndex=47，路由重新写入；
- `example=200`，没有重建网卡。

### 强杀清理

用户手动强制退出 pxt 后实测：

```text
OK: pxtun0 absent
OK: no /1 routes on pxtun0
OK: no pxt process
INFO: ProxyEnable=1 ProxyServer=127.0.0.1:57777
cleanup check: OK
```

pxt 退出日志：

```text
正在退出：清理路由与虚拟网卡…
路由: 已恢复系统默认路由（直连模式）
TUN: pxtun0 已关闭
[+] 路由已清理（TUN 已关闭，流量恢复直连）
[+] 路由已清理，网络安全退出
```

### 并发短连接

```text
example:  40/40 200
opencode: 20/20 404
```

### 长连接

```text
long=200 bytes=5000000 time=24.278590s
```

限速 5MB HTTPS 下载，持续约 24 秒，无中途重置。

### 域名保留

```text
tcp 域名保留: 172.66.147.243 -> example.com
tcp 域名保留: 104.18.11.66   -> opencode.ai
tcp 域名保留: 20.205.243.166 -> github.com
```

系统 DNS 返回真实 IP；TUN 通过 TLS SNI / HTTP Host 保留域名。

### 测速

```text
git clone: 49.35 MB / 8.08s = 6.11 MB/s
go mod:    289.08 MB / 31.64s = 9.14 MB/s
pip:       0.6 MB / 6.74s
npm:       0.3 MB / 7.34s
```

### 回归

```text
go test ./...   全部通过
go vet ./...    无输出
```

### 回滚

`support/rollback/pxt-bundled.exe` 保留；按 README 回滚步骤覆盖 `pxt.exe` 并重启计划任务。

## 未实测 / 已知限制

- pxt 停止清理、强杀清理均已实测通过；
- 上游同端口暂停/恢复已实测；**换新端口**的真实链路不可测：
  提供商不提供端口设置，强行改会违反只读规则；候选切换决策由
  `decideCandidate` / `uniqueNewPort` 单测覆盖；
- 系统 DNS 真实 IP 的 UDP/QUIC 仍无域名；
- IPv6 没有纳入 TUN 接管；
- ECH、直接 IP、非 TLS/HTTP 流量没有域名可还原；
- TUN 启停/端口切换会重置在途连接，这是生命周期瞬断，不是扫描。

## 待执行验收（会在断开当前模型连接时进行）

```powershell
# 1. 正常停止并检查清理
.\support\scripts\pxt-ctl.ps1 stop
.\support\scripts\pxt-cleanup-check.ps1 -RequireStopped

# 2. 重新启动并确认劫持恢复
.\support\scripts\pxt-ctl.ps1 start
.\support\scripts\pxt-ctl.ps1 status

# 3. 上游端口暂停/恢复（由用户在提供商侧操作）
#    先暂停上游，确认 pxt 不崩溃、TUN 仍在；
#    恢复后确认健康检查自动回到劫持模式。
```

强杀清理：

```powershell
Stop-Process -Name pxt -Force
Start-Sleep -Seconds 3
.\support\scripts\pxt-cleanup-check.ps1 -RequireStopped
```

这两项必须由用户在有心理准备时执行，不能由 Agent 在模型长连接活跃时自行中断。
## 依赖与产物审计

```text
go list -deps -tags with_gvisor ./app/cmd
=> 无 sing-box 依赖

dist/pxt-native.exe: 12,086,784 bytes
SHA256: BA3A4BC02FF54E819EDDBA13D64B67820308F45B0FD504A3AE587568D6D72E85
```