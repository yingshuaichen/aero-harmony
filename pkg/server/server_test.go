package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yingshuaichen/aero-harmony/pkg/harmony"
)

type fakeServerRunner struct{}

func (fakeServerRunner) Run(_ context.Context, args ...string) ([]byte, error) {
	joined := strings.Join(args, " ")
	switch {
	case joined == "list targets -v":
		return []byte("HM_SRV_001\tUSB\tConnected\tlocalhost\tdevice\n"), nil
	case strings.Contains(joined, "param get"):
		return []byte("const.product.brand = HUAWEI\nconst.product.model = Mate X6\nconst.ohos.apiversion = 14\n"), nil
	case strings.Contains(joined, "hidumper -s RenderService -a screen"):
		return []byte("Physical resolution: 1260x2720\n"), nil
	case strings.Contains(joined, "hidumper -s 3302"):
		return []byte("capacity: 92\ntemperature: 300\n"), nil
	default:
		return []byte("OK\n"), nil
	}
}

func (fakeServerRunner) StartStream(_ context.Context, _ ...string) (io.ReadWriteCloser, error) {
	return nil, errors.New("unsupported")
}

func TestServer_HealthDevicesMCPAndEmbeddedWeb(t *testing.T) {
	mgr := harmony.NewManager(harmony.ManagerConfig{Client: harmony.NewClientWithRunner(fakeServerRunner{})})
	srv, err := New(Config{Version: "0.1.0", Manager: mgr})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer srv.Close()

	// Health
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"aero-harmony"`) {
		t.Fatalf("unexpected health response: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Devices
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/devices", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"Mate X6"`) {
		t.Fatalf("unexpected devices response: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// HTTP MCP
	mcpBody := bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/mcp", mcpBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for /api/v1/mcp, got %d", rec.Code)
	}
	var rpcResp struct {
		Result struct {
			Tools []any `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rpcResp); err != nil || len(rpcResp.Result.Tools) < 20 {
		t.Fatalf("unexpected MCP tools/list response: %s", rec.Body.String())
	}

	// Embedded Web UI
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "aero-harmony") {
		t.Fatalf("expected embedded index.html, got code=%d", rec.Code)
	}

	// Cross-origin CSRF on /api/v1/mcp MUST be blocked
	evilReq := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	evilReq.Header.Set("Origin", "https://evil.example")
	evilReq.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, evilReq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin MCP POST, got %d", rec.Code)
	}

	// Loopback simple-request CSRF (text/plain with Origin) MUST be blocked
	noCorsReq := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`))
	noCorsReq.Header.Set("Origin", "http://127.0.0.1:8787")
	noCorsReq.Header.Set("Content-Type", "text/plain")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, noCorsReq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for text/plain CSRF POST, got %d", rec.Code)
	}
}
