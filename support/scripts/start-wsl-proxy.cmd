@echo off
:loop
wsl.exe -d Ubuntu-26.04 -u root python3 /mnt/d/contribute/proxy-auto-tun/support/bench/wsl-proxy.py
timeout /t 3 /nobreak >nul
goto loop
