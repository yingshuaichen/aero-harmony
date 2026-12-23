---
name: aero-harmony
description: Control physical HarmonyOS NEXT (API 12+) devices via aero-harmony MCP & CLI using #E1 ArkUI refs, snapshotId anti-popup guards, uitest daemon RPC, ArkWeb CDP H5 inspection, and hilog triage.
---

# aero-harmony — AI Coding Agent Real-HarmonyOS Testing Skill

1. **ArkUI tree first**: Call `dump_ui_hierarchy` to obtain compact `#E1..#En` refs and `snapshotId`. Only call `capture_screenshot` when visual verification is needed.
2. **Guard every tap against system popups**: Pass `expectedSnapshotId` on `tap` and `input_text`. If `STALE_SNAPSHOT` is returned, re-dump the tree, handle any HarmonyOS permission dialog, and resume.
3. **Hybrid ArkWeb H5 pages**: Call `list_webviews` and `eval_webview_js` to inspect or script embedded ArkWeb H5 screens directly via CDP.
4. **Hilog & app cycle triage**: On ArkTS errors or freezes, call `read_device_logs` with a tag/error filter, rebuild `.hap`/`.app`, run `install_app`, and re-verify.
