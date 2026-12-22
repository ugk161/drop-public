@echo off
chcp 65001 >nul
title Drop Service (this PC)
powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0pc-drop-ctl.ps1" start
echo.
pause
