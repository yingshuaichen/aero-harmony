package mcp

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SupportedSkillTargets lists all AI tools supported by `aero-harmony skill install`.
const SupportedSkillTargets = "codex | claude-code | antigravity | cursor | trae | windsurf | gemini-cli | qwen-code | opencode | agents | dir"

// DefaultSkillMarkdown is the embedded official aero-harmony SKILL.md installed by `aero-harmony skill install`.
const DefaultSkillMarkdown = `---
name: aero-harmony
description: Control physical HarmonyOS NEXT (API 12+) devices via aero-harmony MCP & CLI using #E1 ArkUI refs, snapshotId anti-popup guards, uitest daemon RPC, ArkWeb CDP H5 inspection, and hilog triage.
---

# aero-harmony — AI Coding Agent Real-HarmonyOS Testing Skill

1. **ArkUI tree first**: Call ` + "`" + `dump_ui_hierarchy` + "`" + ` to obtain compact ` + "`" + `#E1..#En` + "`" + ` refs and ` + "`" + `snapshotId` + "`" + `. Only call ` + "`" + `capture_screenshot` + "`" + ` when visual verification is needed.
2. **Guard every tap against system popups**: Pass ` + "`" + `expectedSnapshotId` + "`" + ` on ` + "`" + `tap` + "`" + ` and ` + "`" + `input_text` + "`" + `. If ` + "`" + `STALE_SNAPSHOT` + "`" + ` is returned, re-dump the tree, handle any HarmonyOS permission dialog, and resume.
3. **Hybrid ArkWeb H5 pages**: Call ` + "`" + `list_webviews` + "`" + ` and ` + "`" + `eval_webview_js` + "`" + ` to inspect or script embedded ArkWeb H5 screens directly via CDP.
4. **Hilog & app cycle triage**: On ArkTS errors or freezes, call ` + "`" + `read_device_logs` + "`" + ` with a tag/error filter, rebuild ` + "`" + `.hap` + "`" + `/` + "`" + `.app` + "`" + `, run ` + "`" + `install_app` + "`" + `, and re-verify.
`

// SkillInstallOptions configures `aero-harmony skill install`.
type SkillInstallOptions struct {
	Target  string
	Dir     string
	HomeDir string
}

// SkillInstallResult describes where SKILL.md was written.
type SkillInstallResult struct {
	Target     string `json:"target"`
	TargetPath string `json:"targetPath"`
}

// InstallSkill writes the official aero-harmony SKILL.md into the chosen AI coding tool's skills folder.
func InstallSkill(opts SkillInstallOptions) (SkillInstallResult, error) {
	target := strings.ToLower(strings.TrimSpace(opts.Target))
	if target == "" {
		return SkillInstallResult{}, fmt.Errorf("--target is required (%s)", SupportedSkillTargets)
	}
	home := strings.TrimSpace(opts.HomeDir)
	if home == "" && target != "dir" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil || home == "" {
			return SkillInstallResult{}, errors.New("cannot resolve home directory; use --target dir --dir <path>")
		}
	}

	var baseDir string
	switch target {
	case "codex":
		baseDir = filepath.Join(home, ".codex", "skills", "aero-harmony")
	case "claude", "claude-code":
		baseDir = filepath.Join(home, ".claude", "skills", "aero-harmony")
	case "antigravity":
		baseDir = filepath.Join(home, ".gemini", "antigravity", "skills", "aero-harmony")
	case "cursor":
		baseDir = filepath.Join(home, ".cursor", "skills", "aero-harmony")
	case "trae", "trae-cn":
		baseDir = filepath.Join(home, ".trae", "skills", "aero-harmony")
	case "windsurf":
		baseDir = filepath.Join(home, ".codeium", "windsurf", "skills", "aero-harmony")
	case "gemini-cli":
		baseDir = filepath.Join(home, ".gemini", "skills", "aero-harmony")
	case "qwen-code":
		baseDir = filepath.Join(home, ".qwen", "skills", "aero-harmony")
	case "opencode":
		baseDir = filepath.Join(home, ".config", "opencode", "skills", "aero-harmony")
	case "agents":
		baseDir = filepath.Join(home, ".agents", "skills", "aero-harmony")
	case "dir":
		if strings.TrimSpace(opts.Dir) == "" {
			return SkillInstallResult{}, errors.New("--dir is required when --target=dir")
		}
		baseDir = filepath.Join(strings.TrimSpace(opts.Dir), "aero-harmony")
	default:
		return SkillInstallResult{}, fmt.Errorf("unsupported --target %q (expected %s)", target, SupportedSkillTargets)
	}

	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return SkillInstallResult{}, err
	}
	dest := filepath.Join(baseDir, "SKILL.md")
	if err := os.WriteFile(dest, []byte(DefaultSkillMarkdown), 0o644); err != nil {
		return SkillInstallResult{}, err
	}
	return SkillInstallResult{Target: target, TargetPath: dest}, nil
}
