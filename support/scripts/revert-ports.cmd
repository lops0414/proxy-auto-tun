@echo off
chcp 65001 >nul
echo 正在把 Windows 动态端口范围恢复为默认值（49152 / 16384）...
netsh int ipv4 set dynamicport tcp start=49152 num=16384
netsh int ipv4 set dynamicport udp start=49152 num=16384
netsh int ipv6 set dynamicport tcp start=49152 num=16384
netsh int ipv6 set dynamicport udp start=49152 num=16384
echo.
echo 当前 IPv4 TCP 范围：
netsh int ipv4 show dynamicport tcp
echo.
echo 完成。建议重启一次电脑，清掉残留的 TIME_WAIT 和临时网络状态。
pause
