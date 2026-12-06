# proxy-auto-tun

pxt 现在的定位很简单：

> **探测本机可访问国外的提供商端口，自动给宿主 git / pip / npm 以及尊重
> HTTP(S)_PROXY 的工具配置代理；提供商不可用或 pxt 退出时自动还原。**
>
> pxt 不再创建全局 TUN、不接管路由、不需要管理员、不修改系统代理。

## 一、当前架构

```text
宿主 git / pip / npm / curl / go / ...
        │
        ▼
pxt.exe
  ├─ 只读探测提供商端口
  │    · 系统代理 ProxyEnable/ProxyServer
  │    · upstream.json
  │    · 本机 TCP 监听表（只验证候选，不全端口扫描）
  ├─ 用真实国外目标验证 HTTP CONNECT
  └─ 写入/恢复工具代理
        │
        ▼
提供商本地代理（端口动态探测）──► 国外站点
```

### 不做什么

- 不创建 `pxtun0`、不写 `/1` 路由、不启动 netstack TUN；
- 不修改系统代理、不做浏览器集成、不改提供商设置/端口/进程；
- 不使用 relay/本地转发、不做域名分流；
- 不重新引入 sing-box；
- 不使用 WSL 代理（WSL 必须保持 mirrored，见 AGENTS §13）。

## 二、自动管理哪些工具

pxt 会 snapshot → apply → restore：

| 工具 | 配置 |
|---|---|
| git | `http.proxy` / `https.proxy` |
| pip | `global.proxy` |
| npm | `proxy` / `https-proxy` |
| env | 用户环境变量 `HTTP_PROXY` / `HTTPS_PROXY` / `ALL_PROXY`，覆盖 Go/curl 等 |

缺失的工具会跳过并记日志；Docker daemon、需要管理员/服务级配置的软件不在本版范围。

提供商端口来自只读探测，**不写死**；端口变化时后台 watcher 每 10 秒重新检测并刷新。

## 三、自动还原

pxt 把每个工具的原始值写进：

```text
%LOCALAPPDATA%\proxy-auto-tun\host-proxy-state.json
```

- 提供商不可用：立即还原；
- 提供商恢复/端口变化：重新应用；
- pxt 停止、托盘退出、Ctrl+C：还原；
- 异常退出后下次启动：检查当前值是否仍等于 pxt 写入值，是则恢复；
- 用户手动改过某个工具配置：pxt 不覆盖，日志提示并放弃该工具的所有权。

## 四、构建

```powershell
go env -w GOPROXY=https://goproxy.cn,direct
go env -w GOSUMDB=off
go mod tidy
go build -tags with_gvisor -trimpath -ldflags "-s -w -H windowsgui" -o pxt.exe ./app/cmd
```

pxt 现在使用 `asInvoker` 清单，普通用户直接运行，不弹 UAC。
`.syso` 资源需在改 manifest 后用 `support/tools/genwinres.ps1` 重新生成。

## 五、运行

```powershell
# 只探测，不写配置
.\pxt.exe --dry-run

# 托盘运行
.\pxt.exe --tray

# 终端运行
.\pxt.exe --tray=false
```

本地控制口仍由 `support/scripts/pxt-ctl.ps1` 使用：

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File .\support\scripts\pxt-ctl.ps1 status
powershell -NoProfile -ExecutionPolicy Bypass -File .\support\scripts\pxt-ctl.ps1 stop
```

### 用户级自启（无管理员）

```powershell
.\pxt.exe --install-autostart
.\pxt.exe --uninstall-autostart
```

写入 `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`，不写 Startup 脚本、不建高权限计划任务。

## 六、日志

```text
%LOCALAPPDATA%\proxy-auto-tun\
├── tray.log             # 进程日志
├── host-proxy-state.json# 原始值/已应用值
└── control.json         # 运行中才有
```

## 七、边界

- 提供商设置只读；
- 浏览器继续走提供商系统代理，pxt 不管；
- 只接管上面列出的、能通过 HTTP(S) 代理配置的宿主工具；
- 不做 relay、不做域名分流、不重新引入 sing-box；
- WSL 必须保持 `mirrored + hostAddressLoopback`，禁止改 NAT；
- 这是宿主工具代理配置器，不是透明代理/TUN。

## 八、测试

```powershell
go test ./...
go vet ./...
go build -tags with_gvisor ./...
```

关键测试：

- `TestHostManagerApplyRestore`
- `TestHostManagerProviderChange`
- `TestHostManagerDoesNotClobberUserEdit`
- `TestHostManagerRecover`

验收：

1. 非管理员启动，无 UAC、无 `pxtun0`、无 `/1`；
2. git/pip/npm/env 指向探测到的提供商；
3. 提供商暂停 → 配置还原；恢复 → 重新应用；
4. 端口变化 → 10 秒内更新；
5. pxt 退出 → 配置还原；
6. 用户手改配置不被覆盖；
7. 系统代理/提供商快照不变。

## 九、已知限制

- 只支持 HTTP CONNECT 提供商；纯 SOCKS 提供商只会显示不可用，不会硬套；
- Docker daemon、IDE 内置代理等需要单独配置，不在本版；
- 用户环境变量只影响新启动进程，已运行程序需重启才读取；
- 旧 TUN 相关代码仍留在仓库作历史/回滚，但新 pxt 默认不导入、不启动、不创建 TUN；
- 换新提供商端口依赖系统代理/监听表变化；若提供商既不更新系统代理也不新监听，pxt 无法感知。
