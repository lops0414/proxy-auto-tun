# proxy-auto-tun TUN 测速报告

- 时间：2026-12-02 19:10:55
- 代理：`127.0.0.1:57777`
- pxt 状态：运行中（TUN 运行中，流量正被劫持转发）
- 是否降级：否

| 任务 | 大小 (MB) | 耗时 (s) | 吞吐 (MB/s) | 备注 |
|---|---:|---:|---:|---|
| git clone --depth 1 git/git | 49.35 | 7.33 | 6.74 |  |
| pip download numpy | 12.12 | 3.59 | 3.38 |  |
| npm pack typescript | 0.35 | 11.65 | 0.03 |  |
| go mod download (gin + cobra) | 226.63 | 14.17 | 16 |  |
| docker pull alpine:3.19 | 0 | 0 | 0 | 跳过：Docker 守护进程未运行 |

**合计（TUN 有效四项）**：288.46 MB / 36.74 s ≈ **7.85 MB/s**（含 npm 小包与 registry 往返，仅作参考）。

## 补充测试（非 TUN，代理直连路径）

| 任务 | 大小 (MB) | 耗时 (s) | 吞吐 (MB/s) | 备注 |
|---|---:|---:|---:|---|
| npm pack typescript@5.9.3 | 4.17 | 2.69 | 1.55 | 经 `http://127.0.0.1:57777`，用于给 npm 一个正常大小包的参考 |

- 残留路由：0 条
- 残留 pxtun 网卡：0 块
- 临时目录：已删除

> npm 说明：本次装到的是 `typescript@7.0.2`（Go 重写后的原生版本），tgz 仅约 0.36 MB，
> 11.65s 主要耗在 registry 往返与 TLS 握手，不代表带宽；其余四项为有效吞吐。
>
> docker 说明：本机 Docker 守护进程未运行（`docker version --format` 无输出、`docker info` 失败），
> 因此这一项标记为跳过，未产生任何镜像缓存。

