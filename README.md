# Drop

局域网文字 / 文件投递工具：电脑上启动服务，同一 Wi-Fi 下的手机或电脑打开网页即可互发文字、投递文件，还带一个灯带控制页。

## 功能

- 局域网聊天：文字、文件、复制、删除，显示发送设备
- 背景设置：预设背景、图片/视频背景、气泡透明度与模糊
- 灯带控制：MR Star / ELK 灯带调色、亮度、速度、开关与灯效
- MCP 服务：让支持 MCP 的 AI 客户端读取和发送消息、控制灯带

## 快速开始（Windows）

1. 双击 `启动投递.exe`（或 `启动投递.bat`），按弹窗提示打开 `http://<本机IP>:8088/`。
2. 灯带控制页：`http://<本机IP>:8088/led`。
3. 停止服务：双击 `停止投递.bat`。

首次使用灯带时，点页面右上角“重连”或扫描，会按广播名自动匹配附近灯带并把地址写入 `led/strips.json`；仓库里的蓝牙地址只是占位示例。

## 从源码构建

需要 Go 1.27+ 和 Node.js。

```powershell
cd lansend
go build -trimpath -ldflags "-s -w" -o ..\dist\lansend.exe .
cd ..
go build -trimpath -ldflags "-s -w" -o 启动投递.exe .\launcher\main.go
```

运行测试：

```powershell
cd lansend
go vet ./...
go test ./...
cd ..
node --test led/lib/
```

## 目录

- `lansend/`：Go 服务源码（网页内嵌在 `main.go`）
- `launcher/`：`启动投递.exe` 源码
- `dist/`：编译好的 `lansend.exe` 和图标
- `led/`：灯带服务（Node + PowerShell 蓝牙桥 + 内置 Python 依赖）
- `mcp/drop-mcp.js`：MCP 服务（Node，零依赖）
- `pc-drop-ctl.ps1`：Windows 启动/停止/状态脚本
- `pc-drop-proxy.js`：8088 → 18088 本机转发
- `使用说明.txt`：详细使用说明

## MCP 配置

服务启动后，在支持 MCP 的客户端里添加 stdio 配置（路径改成自己的）：

```json
{
  "mcpServers": {
    "drop": {
      "command": "C:\\Program Files\\nodejs\\node.exe",
      "args": ["C:\\path\\to\\drop\\mcp\\drop-mcp.js"],
      "env": { "DROP_URL": "http://127.0.0.1:8088" }
    }
  }
}
```

## 说明

- 运行时数据保存在 `pc-drop/`，不会提交到仓库。
- 本项目没有附带开源许可证；如需复用代码请先联系仓库作者。
