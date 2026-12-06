# 宿主工具直连提供商（动态探测）

pxt 不参与；宿主 git/pip/npm 直接使用提供商本地代理端口。

## 端口来源

`configure-host-proxy.ps1` **只读**：

1. `HKCU\Software\Microsoft\Windows\CurrentVersion\Internet Settings` 的
   `ProxyEnable` / `ProxyServer`；
2. 用户可用 `-Proxy host:port` 显式覆盖。

脚本不写死端口，也不修改提供商设置。

## 写入的配置

- Git：`http.proxy` / `https.proxy` = `http://<provider:port>`；
- pip：`global.proxy` = 同上；
- npm：`proxy` / `https-proxy` = 同上；
- 用户环境变量：
  - `HTTP_PROXY` / `HTTPS_PROXY` = `http://<provider:port>`
  - `ALL_PROXY` = `socks5h://<provider:port>`

## 自动刷新

`watch-host-proxy.ps1` 每 10 秒读一次系统代理；端口变化时重新写入配置。
`start-host-proxy.vbs` 放在 Startup，隐藏启动，不需要管理员。

日志：`%LOCALAPPDATA%\proxy-auto-tun\host-proxy.log`

## 恢复

```powershell
git config --global --unset http.proxy
git config --global --unset https.proxy
python -m pip config unset global.proxy
npm.cmd config delete proxy
npm.cmd config delete https-proxy
[Environment]::SetEnvironmentVariable('HTTP_PROXY', $null, 'User')
[Environment]::SetEnvironmentVariable('HTTPS_PROXY', $null, 'User')
[Environment]::SetEnvironmentVariable('ALL_PROXY', $null, 'User')
Remove-Item "$([Environment]::GetFolderPath('Startup'))\start-host-proxy.vbs"
```

浏览器仍走系统代理，不受本脚本影响；pxt 不参与这条链路。
