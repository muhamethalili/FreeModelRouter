@echo off
setlocal
cd /d "%~dp0"
if not exist "dist\freemodelrouter-windows-arm64.exe" (
  echo dist\freemodelrouter-windows-arm64.exe not found.
  echo Download it from https://github.com/muhamethalili/FreeModelRouter/releases/tag/exe-latest
  echo or build it with scripts\build-arm64.ps1 ^(requires Go 1.27+^).
  pause
  exit /b 1
)
echo Starting Free Model Router on http://127.0.0.1:8787/ ...
start "" "dist\freemodelrouter-windows-arm64.exe"
timeout /t 1 /nobreak >nul
start "" "http://127.0.0.1:8787/"
endlocal
