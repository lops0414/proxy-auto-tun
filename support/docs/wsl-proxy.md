# WSL 兜底加速（宿主侧代理）

目标：宿主端访问国外慢的工具走 WSL 网络栈，作为 pxt/提供商之外的兜底路径。
**不修改系统代理，不动提供商；浏览器仍走系统代理。**

## 组成

```text
宿主 git/pip/npm/curl/...
  → 127.0.0.1:1081 (HTTP CONNECT) 或 127.0.0.1:1080 (SOCKS5)
  → WSL 内 wsl-proxy.py
  → WSL 网络栈出站
```

- WSL 必须保持 mirrored + hostAddressLoopback（AGENTS §13）；
- 禁止把 WSL 改成 NAT；
- 代理由 `support/bench/wsl-proxy.py` 提供，监听 1080/1081；
- 启动器：`support/scripts/start-wsl-proxy.vbs` → `start-wsl-proxy.cmd`，
  失败每 3 秒重启；
- Startup 文件夹放 VBS，登录后隐藏启动，不需要管理员。

## 宿主配置

- Git：
  ```powershell
  git config --global http.proxy socks5h://127.0.0.1:1080
  git config --global https.proxy socks5h://127.0.0.1:1080
  ```
- pip：
  ```powershell
  python -m pip config set global.proxy http://127.0.0.1:1081
  ```
- npm：
  ```powershell
  npm.cmd config set proxy http://127.0.0.1:1081
  npm.cmd config set https-proxy http://127.0.0.1:1081
  ```
- 用户环境变量（新进程生效）：
  ```text
  HTTP_PROXY=http://127.0.0.1:1081
  HTTPS_PROXY=http://127.0.0.1:1081
  ALL_PROXY=socks5h://127.0.0.1:1080
  ```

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
Remove-Item "$([Environment]::GetFolderPath('Startup'))\start-wsl-proxy.vbs"
```

## 注意

- 这条路径绕过提供商白名单，只作为“宿主端国外慢工具”的兜底；
- 不是 pxt 的数据面，也不是 NATIVE-003 的修复；
- 如果 WSL/Startup 未启动，宿主 git/pip/npm 会连接 127.0.0.1:1080/1081 失败；
- 浏览器系统代理不变。
