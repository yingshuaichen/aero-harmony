<div align="center">

# aero-harmony

**纯 Go 零 CGO 的 HarmonyOS NEXT（API 12+）控制引擎：零装包 `uitest` 守护长连接 RPC、多标签 Web 远控流池、ArkWeb CDP、CLI、Go SDK 与内置 23 工具 MCP Server**

*单文件 ~7.4 MB · 零 Python · 零 Node.js · 零 Java · 100% 纯离线零遥测 · AGPLv3*

[**`English`**](./README.md) | **`简体中文`**

</div>

---

## 为什么做 `aero-harmony`？

在纯血鸿蒙（HarmonyOS NEXT / API 12+）日常开发调试、CI 自动化与 AI 编程助手真机验证中，开发者往往需要同时折腾 Python 运行环境、重型桌面客户端、慢速一次性命令行和割裂的 H5 调试工具。

**`aero-harmony`** 将完整的纯 Go 鸿蒙底层控制引擎打包进一个 **~7.4 MB** 单文件二进制，同时面向 **人类开发者、CI 流水线、Go 服务与 AI Agent**：

- **零装包 `uitest start-daemon` 长连接 RPC + 自动降级 CLI（`pkg/harmony`）**
  - 纯 Go 原生实现 OpenHarmony 帧化二进制 IPC 协议（通过 `hdc fport` 直连 `8012` 端口），**无需在真机安装任何签名测试包**即可获得：**实时按下/移动/抬起拖拽**、**UTF-8 / 中文剪贴板注入**、**流式推帧画面（`startCaptureScreen`）** 与高速 ArkUI 布局抓取。
  - `HybridController` 在遇到受限 ROM 或连接异常时毫秒级无感降级至 `uitest uiInput` 与 `snapshot_display`。
- **内置 ArkWeb（鸿蒙混合 H5）CDP 调试与自动化（`pkg/webview`）**
  - 自动扫描 `/proc/net/unix` 中的 `webview_devtools_remote_<pid>` 并反查所属鸿蒙应用包名，自动管理临时 `hdc fport` 隧道，支持列出 ArkWeb 页面、执行 JS、调用任意 CDP 命令并自动清理端口转发。
- **多标签 Web 远控台与折叠屏/三折叠自适应（`aero-harmony up`）**
  - 内置零构建暗色/浅色双主题远控工作台：支持 **多标签共享流池（`pkg/streampool`）**、清晰度切换、WebM 录屏、多机 **Grid Wall 监控墙**、右侧 **`#E1` ArkUI 实时控件高亮点击** 与 **ArkWeb H5 调试控制台**。
  - 自动识别 **折叠屏 / 三折叠展开与折叠形态切换**（区分 90° 旋转与宽高比突变），动态更新触控坐标映射。
  - 预留开放式 `AVScreenCapture` H.264 外部推流扩展协议（`AERO_HARMONY_H264_HELPER`，见 [`tools/harmony-h264-stream/PROTOCOL.md`](./tools/harmony-h264-stream/PROTOCOL.md)），接入即直通浏览器硬件 WebCodecs GPU 解码。
- **AI 原生 23 工具 MCP Server + `#E1` 索引与 `STALE_SNAPSHOT` 防弹窗误触（`aero-harmony mcp`）**
  - 智能感知本机运行中的 `aero-harmony up`（自动共享同一条守护与视频流池，零通道争抢），未启动远控台时自动以无头 `stdio` 模式直连真机。
  - 每次抓树生成 `#E1..#En` 极简编号与确定性 `snapshotId`；点击或输入携带 `expectedSnapshotId` 时，如遇突发权限弹窗立刻返回 `STALE_SNAPSHOT` 阻断误触。

---

## 快速上手

### 1. 多种安装方式（`npx` / Homebrew / Scoop / 一键脚本 / Go）

```bash
# 方式 A：npx 零安装直启
npx -y aero-harmony up
# 国内加速源：
npx --registry=https://registry.npmmirror.com -y aero-harmony up

# 方式 B：Homebrew（macOS / Linux）
brew install yingshuaichen/tap/aero-harmony

# 方式 C：Windows Scoop
scoop bucket add aerotest https://github.com/yingshuaichen/scoop-bucket
scoop install aero-harmony

# 方式 D：一键脚本（macOS / Linux，内置 SHA-256 校验与国内镜像自动兜底）
curl -fsSL https://raw.githubusercontent.com/yingshuaichen/aero-harmony/main/scripts/install.sh | sh

# 方式 E：Windows PowerShell
irm https://raw.githubusercontent.com/yingshuaichen/aero-harmony/main/scripts/install.ps1 | iex

# 方式 F：Go 直接安装（国内可配 GOPROXY=https://goproxy.cn,direct）
go install github.com/yingshuaichen/aero-harmony/cmd/aero-harmony@latest
```

或从源码零依赖编译（仅需 Go 1.24+，零 CGO）：

```bash
git clone https://github.com/yingshuaichen/aero-harmony.git
cd aero-harmony
make build
```

### 2. 启动多标签 Web 远控台、ArkUI/ArkWeb 检视器与 HTTP MCP

```bash
npx -y aero-harmony up
# 自动打开 http://127.0.0.1:8787
#   - 多标签共享流池 + 多机 Grid Wall 监控墙 + WebM 录屏
#   - 右侧内置 #E1 ArkUI 控件树高亮器 + ArkWeb H5 CDP 控制台
#   - 同时在 http://127.0.0.1:8787/api/v1/mcp 暴露 Streamable HTTP MCP
```

### 3. 一行接入国内外主流 AI 编程工具与 MCP 客户端

```bash
# 支持：cursor | claude-code | claude-desktop | codex | antigravity | trae | trae-cn |
#      windsurf | vscode | cline | roo-code | kiro | gemini-cli | qwen-code | opencode | cherry-studio
npx -y aero-harmony mcp install --client cursor --npx
npx -y aero-harmony mcp install --client claude-code --npx
npx -y aero-harmony mcp install --client trae-cn --npx
npx -y aero-harmony mcp install --client antigravity --npx
npx -y aero-harmony mcp install --client windsurf --npx

# 安装官方 SKILL.md（支持 codex | claude-code | antigravity | cursor | trae | windsurf | gemini-cli | qwen-code | opencode | agents | dir）
npx -y aero-harmony skill install --target agents
```

也可直接复制零安装 MCP JSON 粘贴到任意客户端（Cursor、Claude Desktop、Trae / Trae CN、Windsurf、Cline、Cherry Studio 等）：

```json
{
  "mcpServers": {
    "aero-harmony": {
      "command": "npx",
      "args": ["-y", "aero-harmony", "mcp"]
    }
  }
}
```

### 4. 日常 CLI 与 CI 自动化命令

```bash
aero-harmony doctor                                   # 一键体检 hdc / DevEco SDK / USB 信任 / uitest 守护
aero-harmony devices --json                           # 列出在线鸿蒙真机（型号、系统版本、API 级别、分辨率、电量）
aero-harmony wireless --port 5555                     # 一键把 USB 鸿蒙真机切换为 Wi-Fi 无线调试

aero-harmony ui-tree --json                           # 输出带 #E1 编号与 snapshotId 的 ArkUI 控件树
aero-harmony tap --snapshot snap_xxxxxxxx #E1         # 带防弹窗误触护栏的精准点击
aero-harmony input --ref #E2 "你好鸿蒙"                # UTF-8 / 中文输入

aero-harmony app install ./entry-default-signed.hap   # 支持 .hap / .hsp / 多模块 .app / 目录原子安装
aero-harmony app launch com.example.demo              # 自动解析 mainAbility 启动
aero-harmony app clear com.example.demo               # 一键清缓存数据

aero-harmony webview ls                               # 发现鸿蒙应用内嵌 ArkWeb H5 页面
aero-harmony webview eval "document.title"            # 直接通过 CDP 执行页面 JS

aero-harmony logs --filter "MyTag" --lines 120        # 按关键词过滤拉取 hilog
aero-harmony file push ./mock.json /data/local/tmp/Download
aero-harmony file pull /data/local/tmp/Download/mock.json ./out.json
```

### 5. 作为纯 Go SDK 嵌入企业平台

```go
package main

import (
	"context"
	"fmt"

	"github.com/yingshuaichen/aero-harmony/pkg/harmony"
)

func main() {
	ctx := context.Background()
	mgr := harmony.NewManager(harmony.ManagerConfig{EnableDaemonProbe: true})

	devices, _ := mgr.DiscoverDevices(ctx)
	fmt.Println("在线鸿蒙设备数:", len(devices))

	tree, _ := mgr.DumpUI(ctx, "")
	_, _ = mgr.TapRef(ctx, tree.Serial, "#E1", tree.SnapshotID)
}
```

---

## Aero 开源移动底层驱动矩阵

| 项目 | 目标平台 | 核心能力 |
| :--- | :--- | :--- |
| **[aero-harmony](https://github.com/yingshuaichen/aero-harmony)** | **HarmonyOS NEXT (API 12+)** | 纯 Go `hdc` + `uitest` 长连接 RPC + ArkWeb CDP + 折叠屏自适应 + 23 工具 MCP |
| **[aero-android](https://github.com/yingshuaichen/aero-android)** | **Android 5–16+** | 纯 Go ADB Smart Socket + 60fps Scrcpy + 零装包常驻 `aero-u2.dex` + IME + WebView CDP + MCP |
| **[aero-ios](https://github.com/yingshuaichen/aero-ios)** | **iOS 15–27+ 与模拟器** | 纯 Go `usbmuxd` + CoreMediaIO 60fps/48kHz 音视频流池 + RSD/DTX + WDA + WebKit + MCP |

---

## 开源协议与商业双授权

`aero-harmony` 采用 **GNU Affero General Public License v3.0（[AGPL-3.0](./LICENSE)）** 协议开源：

- 个人使用、学习研究、开源项目及企业内部开发/测试使用完全免费开放；
- 如需在闭源商业 SaaS、公有云真机房或商业闭源产品中集成而免除 AGPLv3 开源义务，欢迎联系作者获取商业授权。

---

## 由 AeroTest 团队开源与维护

`aero-harmony` 剥离并开源自 **[AeroTest](https://github.com/yingshuaichen/aerotest)**（[中文官方文档](https://yingshuaichen.github.io/aerotest/zh/)）。

如果你需要覆盖 **Android + iOS + HarmonyOS NEXT（鸿蒙）** 三端的一体化 AI 真机测试与诊断工作台（含 AI 三联总控台、验证码/密码页 4 态互斥人工接管、自然录制与页面多模元素库、纯 Go 图像兜底、零 Root 性能示波器 + USB 零配抓包 + 自然语言接口 Mock、多机并发回归与团队局域网协作），欢迎体验 **[AeroTest](https://github.com/yingshuaichen/aerotest)**。
