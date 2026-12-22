@echo off
chcp 65001 >nul
title Stop Drop Service (this PC)
powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0pc-drop-ctl.ps1" stop
echo.
pause
