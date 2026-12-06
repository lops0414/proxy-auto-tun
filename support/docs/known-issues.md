# 已知问题 / 待办

## 当前定位

pxt 已改为宿主工具代理配置器：探测提供商端口，自动配置 git/pip/npm/env，
不可用自动还原。**不再使用全局 TUN。**

## 历史 TUN 问题

NATIVE-001（浏览器国内慢）、NATIVE-002（Stop+Start 换上游）、
NATIVE-003（提供商出站被 TUN 捕获）均属于已退役的 TUN 模式，
不再适用于当前 pxt；保留在 git 历史中，不再作为当前验收项。

## HOST-001 纯 SOCKS 提供商

当前只接受支持 HTTP CONNECT 的提供商。若提供商只支持纯 SOCKS，
pxt 会报告不可用，不会硬套到 pip/npm。

## HOST-002 已运行进程不继承新环境变量

用户环境变量 `HTTP_PROXY` 等只对新启动进程生效；已运行的 IDE/终端需重启。
git/pip/npm 的显式配置文件不受此限制。

## HOST-003 Docker daemon 等未管理

Docker daemon、IDE 内置代理等需要独立配置，当前不在 pxt 自动管理范围。

## HOST-004 旧 TUN 代码仍在仓库

新 pxt 默认不导入/不启动 TUN；旧 netstack/TUN 代码与回滚二进制暂留，
后续可单独清理。
