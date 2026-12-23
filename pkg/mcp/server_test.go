package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yingshuaichen/aero-harmony/pkg/harmony"
	"github.com/yingshuaichen/aero-harmony/pkg/protocol"
)

type fakeBackend struct{}

func (f *fakeBackend) DiscoverDevices(context.Context) ([]protocol.DeviceSnapshot, error) {
	return []protocol.DeviceSnapshot{{Serial: "HM_001", Platform: protocol.PlatformHarmonyOS, Brand: "HUAWEI", Model: "Mate 70 Pro", OSVersion: "HarmonyOS NEXT 5.0", Width: 1260, Height: 2720}}, nil
}
func (f *fakeBackend) Doctor(context.Context) []harmony.DoctorReportItem {
	return []harmony.DoctorReportItem{{ID: "hdc", Status: "ok", Summary: "ok"}}
}
func (f *fakeBackend) InspectStatus(context.Context, string) (protocol.HarmonyControlStatus, error) {
	return protocol.HarmonyControlStatus{Serial: "HM_001", ControlMode: "daemon", DaemonReachable: true}, nil
}
func (f *fakeBackend) Screenshot(context.Context, string) ([]byte, string, error) {
	return []byte{0xff, 0xd8, 0xff, 0xd9}, "image/jpeg", nil
}
func (f *fakeBackend) DumpUI(context.Context, string) (protocol.UIHierarchyResult, error) {
	return protocol.UIHierarchyResult{
		Serial: "HM_001", SnapshotID: "snap_1234", DumpSource: protocol.UIDumpSourceHarmonyUITestDaemon,
		CompactElements: []protocol.CompactUIElement{{Ref: "#E1", Text: "登录", CenterX: 500, CenterY: 800}},
	}, nil
}
func (f *fakeBackend) TapRef(_ context.Context, _, ref, snap string) (protocol.CompactUIElement, error) {
	if snap != "" && snap != "snap_1234" {
		return protocol.CompactUIElement{}, protocol.ErrStaleSnapshot
	}
	return protocol.CompactUIElement{Ref: ref, Text: "登录", CenterX: 500, CenterY: 800}, nil
}
func (f *fakeBackend) InputRef(context.Context, string, string, string, string) error { return nil }
func (f *fakeBackend) ExecuteAction(context.Context, protocol.AutomationActionPayload) (protocol.AutomationActionResult, error) {
	return protocol.AutomationActionResult{Message: "ok"}, nil
}
func (f *fakeBackend) PressNamedKey(context.Context, string, string) error { return nil }
func (f *fakeBackend) ListApps(context.Context, string, bool) ([]protocol.AppPackageInfo, error) {
	return []protocol.AppPackageInfo{{PackageName: "com.example.hm"}}, nil
}
func (f *fakeBackend) InstallApp(context.Context, string, string) error  { return nil }
func (f *fakeBackend) LaunchApp(context.Context, string, string) error   { return nil }
func (f *fakeBackend) StopApp(context.Context, string, string) error     { return nil }
func (f *fakeBackend) UninstallApp(context.Context, string, string) error { return nil }
func (f *fakeBackend) ClearAppData(context.Context, string, string) error { return nil }
func (f *fakeBackend) DumpLogs(context.Context, string, int, string) ([]string, error) {
	return []string{"I MyTag: ready"}, nil
}
func (f *fakeBackend) ListFiles(context.Context, string, string) ([]protocol.DeviceFileEntry, error) {
	return []protocol.DeviceFileEntry{{Name: "a.txt", Path: "/data/local/tmp/a.txt", SizeBytes: 4}}, nil
}
func (f *fakeBackend) PushFile(context.Context, string, string, string) (protocol.FilePushResult, error) {
	return protocol.FilePushResult{RemotePath: "/data/local/tmp/a.txt", SizeBytes: 4}, nil
}
func (f *fakeBackend) PullFile(context.Context, string, string) ([]byte, error) {
	return []byte("hello"), nil
}
func (f *fakeBackend) EnableWirelessHDC(context.Context, string, int) (string, error) {
	return "192.168.1.50:5555", nil
}
func (f *fakeBackend) ListWebViews(context.Context, string) ([]protocol.WebViewTarget, error) {
	return []protocol.WebViewTarget{{ID: "page-1", SocketName: "webview_devtools_remote_100", Title: "ArkWeb"}}, nil
}
func (f *fakeBackend) EvalWebView(context.Context, string, string, string, string) (protocol.WebViewEvalResult, error) {
	return protocol.WebViewEvalResult{Result: "ArkWeb Title", Type: "string"}, nil
}

func TestMCPServer_InitializeToolsAndSmartProxy(t *testing.T) {
	srv := NewServer("0.1.0", &fakeBackend{})
	if len(srv.Tools()) != 23 {
		t.Fatalf("expected 23 MCP tools, got %d", len(srv.Tools()))
	}

	// Stdio round-trip
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_webviews","arguments":{}}}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"tap","arguments":{"ref":"#E1","expectedSnapshotId":"snap_wrong"}}}` + "\n")
	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), in, &out, &bytes.Buffer{}); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 JSON-RPC responses, got %d: %s", len(lines), out.String())
	}
	if !strings.Contains(lines[0], `"name":"aero-harmony"`) {
		t.Fatalf("unexpected initialize reply: %s", lines[0])
	}
	if !strings.Contains(lines[1], `ArkWeb`) {
		t.Fatalf("unexpected list_webviews reply: %s", lines[1])
	}
	if !strings.Contains(lines[2], `STALE_SNAPSHOT`) {
		t.Fatalf("expected STALE_SNAPSHOT error in tap reply: %s", lines[2])
	}

	// Smart proxy attaching to local HTTP server
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "name": "aero-harmony"})
	})
	mux.Handle("/api/v1/mcp", srv)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	var proxyOut bytes.Buffer
	err := srv.ServeStdioSmart(context.Background(), ts.URL, false,
		strings.NewReader(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"enable_wireless_hdc","arguments":{}}}`+"\n"),
		&proxyOut, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("ServeStdioSmart: %v", err)
	}
	if !strings.Contains(proxyOut.String(), "192.168.1.50:5555") {
		t.Fatalf("expected proxied wireless response, got: %s", proxyOut.String())
	}
}

func TestInstallClientConfigAndSkill(t *testing.T) {
	tmp := t.TempDir()
	res, err := InstallClientConfig(InstallOptions{
		Client:     "codex",
		BinaryPath: "/usr/local/bin/aero-harmony",
		HomeDir:    tmp,
	})
	if err != nil {
		t.Fatalf("InstallClientConfig: %v", err)
	}
	raw, err := os.ReadFile(res.TargetPath)
	if err != nil || !strings.Contains(string(raw), `"aero-harmony"`) {
		t.Fatalf("unexpected written MCP config: %s err=%v", string(raw), err)
	}

	skRes, err := InstallSkill(SkillInstallOptions{Target: "codex", HomeDir: tmp})
	if err != nil {
		t.Fatalf("InstallSkill: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tmp, ".codex", "skills", "aero-harmony", "SKILL.md")); err != nil {
		t.Fatalf("expected SKILL.md at %s: %v", skRes.TargetPath, err)
	}
}
