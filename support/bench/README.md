# TUN 模式测速脚本

`run-bench.ps1` 负责把「建 TUN → 跑五项下载测速 → 清理」串成一条命令。
它不是单元测试，**会临时接管全系统流量并修改路由表**，请只在确认可以短时断网的环境里运行。

## 用法

```powershell
# 普通终端里执行；脚本会自己弹一次 UAC 申请管理员权限
powershell -NoProfile -ExecutionPolicy Bypass -File .\bench\run-bench.ps1

# 自定义代理端口 / 跳过 docker
powershell -NoProfile -ExecutionPolicy Bypass -File .\bench\run-bench.ps1 -Proxy 127.0.0.1:57777 -SkipDocker
```

前置条件：仓库根目录已有 `pxt.exe`（`go build -tags with_gvisor -o pxt.exe .`）。

## 测什么

| 任务 | 说明 |
|---|---|
| git | `git clone --depth 1 https://github.com/git/git.git` |
| pip | `python -m pip download --no-deps --no-cache-dir numpy` |
| npm | `npm pack typescript`（取最新版；包体积随版本变化） |
| go | 临时模块 `go mod download all`（gin + cobra 依赖图） |
| docker | `docker pull alpine:3.19`；守护进程未运行时自动跳过 |

每个任务后都会读 pxt 日志里的最后一条 `状态:`。一旦不是「运行中」（降级/停止），
脚本会停止后续任务，避免把直连数据当成 TUN 数据。

## 清理保证

- 下载物全部落在 `%TEMP%\pxt-bench`，结束时整目录删除；
- pip 使用 `--no-cache-dir`；
- npm 的 `cache`/`logs`、go 的 `GOMODCACHE`/`GOCACHE`/`GOPATH` 全部重定向到该临时目录；
- 退出时结束 pxt、等待看门狗撤路由、兜底 `Remove-NetRoute`、删除 `pxtun0` 适配器；
- 结束时输出残留路由/网卡数量，正常应为 `0 / 0`。

## 解读注意

- **MB/s 对很小的包没有意义**：例如 `typescript@7.0.2` 的原生（Go 重写）版本 tgz 只有约 0.36 MB，
  耗时主要来自 registry 往返与 TLS，不能代表带宽。
- **Docker 需要守护进程**：Docker Desktop 未启动时 `docker info` 失败，脚本会记为跳过。
- **可能降级**：本机若代理客户端自身也是 Wintun（例如 `vgate0`），两层 TUN 叠加大流量时可能触发健康检查降级；
  报告里的「是否降级」会如实记录。
- 脚本强制结束 pxt 进程（不走菜单退出），由看门狗负责撤路由，属于崩溃兜底路径的验证；
  正常使用请用托盘菜单或 Ctrl+C 退出。

## 产物

- `run.log`：带时间戳的执行日志；
- `result.md`：本次结果表格（每次运行覆盖）；
- 其它临时文件一律删除。
