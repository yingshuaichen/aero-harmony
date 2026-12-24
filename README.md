<div align="center">

# aero-harmony

**Pure-Go HarmonyOS NEXT (API 12+) Control Engine: Zero-Install `uitest` Daemon RPC, Multi-Tab Web Remote Pool, ArkWeb CDP, CLI, Go SDK &amp; Built-in 23-Tool MCP Server**

*One ~7.4 MB zero-CGO binary · Zero Python · Zero Node.js · Zero Java · 100% Offline &amp; Zero Telemetry · AGPLv3*

[![Go](https://img.shields.io/badge/Go-1.24%2B%20Zero--CGO-00ADD8?logo=go&logoColor=white)](#quick-start)
[![Platform](https://img.shields.io/badge/HarmonyOS-NEXT%20API%2012%2B%20%2F%205.0%2B-0ea5e9)](#capabilities)
[![ArkWeb](https://img.shields.io/badge/Hybrid%20H5-Built--in%20ArkWeb%20CDP-16a34a)](#arkweb-cdp-inspection)
[![MCP & CLI](https://img.shields.io/badge/AI%20%26%20CLI-23%20MCP%20Tools%20%2B%20SDK-2563eb)](#connect-ai-coding-agents)
[![License](https://img.shields.io/badge/License-AGPL--3.0-6366f1)](./LICENSE)

**`English`** | [**`简体中文`**](./README.zh-CN.md)

</div>

---

## Why `aero-harmony`?

Driving real **HarmonyOS NEXT (API 12+)** devices for everyday development, CI regression, and AI coding agents shouldn't require stitching together Python virtualenvs, heavy desktop runtimes, one-shot shell commands, and separate WebView debuggers.

**`aero-harmony`** compiles an entire zero-CGO pure-Go HarmonyOS NEXT engine into a single portable **~7.4 MB** binary serving **humans, CI pipelines, Go services, and AI coding agents**:

- **Zero-Install Persistent `uitest start-daemon` RPC + Automatic CLI Fallback (`pkg/harmony`)**
  - Speaks OpenHarmony's native framed binary IPC protocol (`_uitest_rpc_message_head_` / `tail_` over `hdc fport` TCP `8012`) directly in pure Go — enabling **realtime `touchDown`/`touchMove`/`touchUp` dragging**, **UTF-8 / Chinese clipboard input**, **push-mode `startCaptureScreen` streaming**, and fast ArkUI layout dumps with **zero test-runner `.hap` installation**.
  - `HybridController` automatically falls back to stateless `uitest uiInput` & `snapshot_display` whenever a ROM restricts daemon mode.
- **Built-in ArkWeb CDP H5 Inspector (`pkg/webview`)**
  - Scans `/proc/net/unix` for `webview_devtools_remote_<pid>`, maps PIDs to HarmonyOS bundle names, creates ephemeral `hdc fport` tunnels, lists inspectable ArkWeb pages, evaluates JavaScript, and executes structured CDP JSON-RPC commands — with automatic port-forward cleanup.
- **Multi-Tab Web Remote Studio &amp; Foldable Auto-Adaptation (`aero-harmony up`)**
  - Embedded zero-build dark/light remote UI with **multi-tab stream pooling (`pkg/streampool`)**, quality presets, WebM recording, multi-device **Grid Wall**, live **`#E1` ArkUI element highlighter**, and **ArkWeb H5 CDP console**.
  - Automatically detects **foldable / tri-fold aspect-ratio transitions** (distinct from 90° rotation) and updates touch mapping seamlessly.
  - Supports an open optional `AVScreenCapture` H.264 helper hook (`AERO_HARMONY_H264_HELPER`, see [`tools/harmony-h264-stream/PROTOCOL.md`](./tools/harmony-h264-stream/PROTOCOL.md)) feeding straight into the browser's hardware WebCodecs decoder.
- **AI-Native 23-Tool MCP Server with `#E1` Refs &amp; `STALE_SNAPSHOT` Popup Guard (`aero-harmony mcp`)**
  - Automatically attaches to a running `aero-harmony up` server (sharing the live daemon & stream pool with zero contention) or runs headless over `stdio`.
  - Every `dump_ui_hierarchy` produces compact `#E1..#En` interactive refs plus a deterministic `snapshotId`; passing `expectedSnapshotId` on `tap` / `input_text` aborts immediately with `STALE_SNAPSHOT` whenever an unexpected permission popup interrupts the screen.

---

## Quick Start

### 1. Install via `npx` / Homebrew / Scoop / One-Line Script / Go

```bash
# Option A: Zero-install via npx
npx -y aero-harmony up
# China mirror: npx --registry=https://registry.npmmirror.com -y aero-harmony up

# Option B: Homebrew (macOS & Linux)
brew install yingshuaichen/tap/aero-harmony

# Option C: Scoop (Windows)
scoop bucket add aerotest https://github.com/yingshuaichen/scoop-bucket
scoop install aero-harmony

# Option D: One-line script (macOS / Linux, SHA-256 verified + auto China mirror fallback)
curl -fsSL https://raw.githubusercontent.com/yingshuaichen/aero-harmony/main/scripts/install.sh | sh

# Option E: Windows PowerShell
irm https://raw.githubusercontent.com/yingshuaichen/aero-harmony/main/scripts/install.ps1 | iex

# Option F: Go install (requires Go 1.24+)
go install github.com/yingshuaichen/aero-harmony/cmd/aero-harmony@latest
```

Or build from source (requires Go 1.24+, zero CGO):

```bash
git clone https://github.com/yingshuaichen/aero-harmony.git
cd aero-harmony
make build
```

### 2. Launch Multi-Tab Web Remote, ArkUI/ArkWeb Inspector &amp; HTTP MCP

```bash
npx -y aero-harmony up
# Opens http://127.0.0.1:8787
#   - Shared Multi-Tab Stream Pool + Multi-Device Grid Wall + WebM Recording
#   - Live #E1 ArkUI Inspector & ArkWeb H5 CDP Console
#   - Streamable HTTP MCP endpoint at http://127.0.0.1:8787/api/v1/mcp
```

### 3. Connect AI Coding Agents (Global &amp; Domestic MCP Clients)

```bash
# Supported clients: cursor | claude-code | claude-desktop | codex | antigravity | trae | trae-cn |
#                    windsurf | vscode | cline | roo-code | kiro | gemini-cli | qwen-code | opencode | cherry-studio
npx -y aero-harmony mcp install --client cursor --npx
npx -y aero-harmony mcp install --client claude-code --npx
npx -y aero-harmony mcp install --client trae-cn --npx
npx -y aero-harmony mcp install --client antigravity --npx
npx -y aero-harmony mcp install --client windsurf --npx

# Install official SKILL.md (codex | claude-code | antigravity | cursor | trae | windsurf | gemini-cli | qwen-code | opencode | agents | dir)
npx -y aero-harmony skill install --target agents
```

Or paste the zero-install MCP JSON directly:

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

### 4. Everyday CLI &amp; CI Commands

```bash
# Diagnose hdc, DevEco Studio SDK paths, USB trust & uitest daemon readiness
aero-harmony doctor

# List online HarmonyOS NEXT devices (model, OS version, API level, resolution, battery)
aero-harmony devices --json

# One-click USB -> Wi-Fi wireless HDC debugging
aero-harmony wireless --port 5555

# Dump compact #E1 ArkUI tree + tap with anti-popup snapshotId guard
aero-harmony ui-tree --json
aero-harmony tap --snapshot snap_xxxxxxxx #E1
aero-harmony input --ref #E2 "你好鸿蒙"

# Install single .hap / .hsp, multi-module .app archive, or module directory
aero-harmony app install ./entry-default-signed.hap
aero-harmony app launch com.example.demo       # Auto-discovers mainAbility
aero-harmony app clear com.example.demo

# Inspect & script embedded HarmonyOS ArkWeb H5 pages via CDP
aero-harmony webview ls
aero-harmony webview eval "document.title"

# Hilog & safe file transfer
aero-harmony logs --filter "MyTag" --lines 120
aero-harmony file push ./mock.json /data/local/tmp/Download
aero-harmony file pull /data/local/tmp/Download/mock.json ./out.json
```

### 5. Use as a Pure-Go SDK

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
	fmt.Println("Online HarmonyOS devices:", len(devices))

	tree, _ := mgr.DumpUI(ctx, "")
	_, _ = mgr.TapRef(ctx, tree.Serial, "#E1", tree.SnapshotID)
}
```

---

## Built-In MCP Tools (23 Tools)

| Category | Tools |
| :--- | :--- |
| **Discovery &amp; Health (3)** | `list_devices`, `doctor`, `get_device_status` |
| **Observation (2)** | `dump_ui_hierarchy` (`#E1..#En` + `snapshotId`), `capture_screenshot` |
| **Interaction (5)** | `tap` (with `#E1` + `expectedSnapshotId` guard or `x, y`), `long_press`, `swipe`, `input_text`, `press_key` |
| **App Lifecycle (6)** | `list_apps`, `install_app`, `launch_app`, `terminate_app`, `uninstall_app`, `clear_app_data` |
| **Diagnostics, Files &amp; Wireless (5)** | `read_device_logs`, `list_files`, `push_file`, `pull_file`, `enable_wireless_hdc` |
| **ArkWeb H5 CDP (2)** | `list_webviews`, `eval_webview_js` |

---

## Architecture Overview

```text
aero-harmony/
├── cmd/aero-harmony/          # Unified CLI + Web Remote Server + Headless/Smart MCP binary
├── pkg/protocol/              # 12-byte big-endian binary media/control frame wire protocol & HarmonyOS types
├── pkg/harmony/               # Pure-Go HarmonyOS NEXT SDK (hdc, uitest RPC, streaming capture, .hap/.app, ArkUI tree)
├── pkg/webview/               # Pure-Go HarmonyOS ArkWeb CDP discovery, WebSocket eval & structured commands
├── pkg/streampool/            # Multi-tab stream fan-out pool (ScreenMeta/GOP/JPEG cache + per-viewer backpressure)
├── pkg/mcp/                   # 23-tool MCP Server (stdio + smart proxy + Streamable HTTP) & IDE/Skill installers
├── pkg/server/                # REST API, WebSocket multi-tab stream endpoint & embedded Web Studio
├── skills/aero-harmony/       # Official AI Coding Agent SKILL.md
└── tools/harmony-h264-stream/ # Open protocol spec for optional external AVScreenCapture H.264 helpers
```

---

## Aero Open-Source Mobile Engine Family

| Project | Target OS | Highlights |
| :--- | :--- | :--- |
| **[aero-harmony](https://github.com/yingshuaichen/aero-harmony)** | **HarmonyOS NEXT (API 12+)** | Pure-Go `hdc` + `uitest` daemon RPC + ArkWeb CDP + foldable adaptation + 23-tool MCP |
| **[aero-android](https://github.com/yingshuaichen/aero-android)** | **Android 5–16+** | Pure-Go ADB Smart Socket + 60fps Scrcpy + zero-install `aero-u2.dex` + IME + WebView CDP + MCP |
| **[aero-ios](https://github.com/yingshuaichen/aero-ios)** | **iOS 15–27+ &amp; Simulators** | Pure-Go `usbmuxd` + CoreMediaIO 60fps H.264/48kHz audio + RSD/DTX + WDA + WebKit + MCP |

---

## License &amp; Commercial Dual Licensing

`aero-harmony` is open-source software licensed under the **GNU Affero General Public License v3.0 ([AGPL-3.0](./LICENSE))**.

- **Free &amp; open** for personal use, research, open-source projects, and internal QA/development.
- If you wish to embed `aero-harmony` inside a closed-source commercial SaaS, cloud device farm, or proprietary product without AGPLv3 obligations, please contact the author for a commercial license.

---

## Maintained by AeroTest

`aero-harmony` is extracted from and maintained by **[AeroTest](https://github.com/yingshuaichen/aerotest)** ([Official Docs](https://yingshuaichen.github.io/aerotest/)).

If your team needs an **all-in-one real-device testing &amp; diagnostics workbench** unifying **Android + iOS + HarmonyOS NEXT** with AI multi-pane orchestration, 4-state human takeover on CAPTCHAs/secure screens, zero-code recording, multi-modal page/element libraries, pure-Go template-matching fallback, zero-root performance/HTTP capture &amp; natural-language API mocking, and multi-device CI regression suites, check out **[AeroTest](https://github.com/yingshuaichen/aerotest)**.
