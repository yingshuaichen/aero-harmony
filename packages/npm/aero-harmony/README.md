# aero-harmony

Pure-Go HarmonyOS NEXT (API 12+) control engine: zero-install uitest daemon RPC, multi-tab Web remote, ArkWeb CDP, CLI & 23-tool MCP server

## Zero-Install Quick Start (`npx`)

```bash
# Start embedded multi-tab Web remote + #E1 inspector + Streamable HTTP MCP
npx -y aero-harmony up

# Run environment diagnostics
npx -y aero-harmony doctor

# Register into your AI coding assistant (Cursor / Claude Code / Codex / Trae / Windsurf / Antigravity / VS Code / Cline / OpenCode)
npx -y aero-harmony mcp install --client cursor --npx
```

### China Mirror (`npmmirror`)

```bash
npx --registry=https://registry.npmmirror.com -y aero-harmony up
# or install globally
npm install -g aero-harmony --registry=https://registry.npmmirror.com
```

### Universal MCP JSON (Zero-Install)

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

## Other Installation Channels

- **Homebrew (macOS / Linux)**: `brew install yingshuaichen/tap/aero-harmony`
- **Scoop (Windows)**: `scoop bucket add aerotest https://github.com/yingshuaichen/scoop-bucket && scoop install aero-harmony`
- **Go**: `go install github.com/yingshuaichen/aero-harmony/cmd/aero-harmony@latest`
- **GitHub & Full Docs**: https://github.com/yingshuaichen/aero-harmony
