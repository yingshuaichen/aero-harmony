package webview

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"
)

type fakeHarmonyCDPTransport struct {
	mu          sync.Mutex
	unixOutput  string
	cmdlineOut  string
	handler     http.Handler
	servers     map[string]*http.Server
	removedList []string
}

func (f *fakeHarmonyCDPTransport) ShellCommand(_ context.Context, _, cmd string) (string, error) {
	if strings.Contains(cmd, "/proc/net/unix") {
		return f.unixOutput, nil
	}
	return f.cmdlineOut, nil
}

func (f *fakeHarmonyCDPTransport) ForwardPort(_ context.Context, _, localSpec, _ string) error {
	portStr := strings.TrimPrefix(localSpec, "tcp:")
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: f.handler}
	f.mu.Lock()
	if f.servers == nil {
		f.servers = make(map[string]*http.Server)
	}
	f.servers[localSpec] = srv
	f.mu.Unlock()
	go func() { _ = srv.Serve(ln) }()
	return nil
}

func (f *fakeHarmonyCDPTransport) RemoveForwardPort(_ context.Context, _, localSpec, _ string) error {
	f.mu.Lock()
	f.removedList = append(f.removedList, localSpec)
	srv := f.servers[localSpec]
	delete(f.servers, localSpec)
	f.mu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
	return nil
}

func TestHarmonyArkWebCDP_ListEvalCommandAndCleanup(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"id":"ark-page-1","type":"page","title":"鸿蒙收银台 H5","url":"https://pay.harmony.example/home","webSocketDebuggerUrl":"ws://localhost/devtools/page/ark-page-1"}]`))
	})
	mux.HandleFunc("/devtools/page/ark-page-1", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			_, raw, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var req struct {
				ID     int    `json:"id"`
				Method string `json:"method"`
			}
			_ = json.Unmarshal(raw, &req)
			var resp []byte
			if req.Method == "Runtime.evaluate" {
				resp, _ = json.Marshal(map[string]any{
					"id":     req.ID,
					"result": map[string]any{"result": map[string]any{"type": "string", "value": "ArkWeb OK"}},
				})
			} else {
				resp, _ = json.Marshal(map[string]any{
					"id":     req.ID,
					"result": map[string]any{"root": map[string]any{"nodeId": 7}},
				})
			}
			_ = conn.Write(r.Context(), websocket.MessageText, resp)
		}
	})

	hdc := &fakeHarmonyCDPTransport{
		unixOutput: "0000000000000000: 00000002 00000000 00010000 0001 01 12345 @webview_devtools_remote_8812\n",
		cmdlineOut: "8812\tcom.example.harmony.pay\n",
		handler:    mux,
	}

	targets, err := ListHarmonyWebViews(context.Background(), hdc, "HM_NEXT_001")
	if err != nil {
		t.Fatalf("ListHarmonyWebViews: %v", err)
	}
	if len(targets) != 1 || targets[0].ID != "ark-page-1" || targets[0].PackageName != "com.example.harmony.pay" {
		t.Fatalf("unexpected HarmonyOS targets: %+v", targets)
	}

	evalRes, err := EvaluateHarmonyJavaScript(context.Background(), hdc, "HM_NEXT_001", "webview_devtools_remote_8812", "ark-page-1", "document.title")
	if err != nil || evalRes.IsError || evalRes.Result != "ArkWeb OK" {
		t.Fatalf("EvaluateHarmonyJavaScript failed: res=%+v err=%v", evalRes, err)
	}

	cmdRes, err := ExecuteHarmonyCDPCommand(context.Background(), hdc, "HM_NEXT_001", "webview_devtools_remote_8812", "ark-page-1", "DOM.getDocument", json.RawMessage(`{"depth":1}`), nil)
	if err != nil || cmdRes.IsError || !strings.Contains(string(cmdRes.Result), `"nodeId":7`) {
		t.Fatalf("ExecuteHarmonyCDPCommand failed: res=%+v err=%v", cmdRes, err)
	}

	hdc.mu.Lock()
	removedCount := len(hdc.removedList)
	hdc.mu.Unlock()
	if removedCount != 3 {
		t.Fatalf("expected all 3 temporary hdc fport forwards to be cleaned up, got %d", removedCount)
	}
}
