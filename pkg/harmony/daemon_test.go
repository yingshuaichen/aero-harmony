package harmony

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"image/jpeg"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yingshuaichen/aero-harmony/pkg/protocol"
)

func TestUITestRPCFrameRoundTrip(t *testing.T) {
	payload := []byte(`{"module":"com.ohos.devicetest.hypiumApiHelper","method":"callHypiumApi","request_id":"at_1"}`)
	frame, err := EncodeUITestRPCFrame(42, payload)
	if err != nil {
		t.Fatalf("EncodeUITestRPCFrame: %v", err)
	}
	sid, got, err := DecodeUITestRPCFrame(bufio.NewReader(bytes.NewReader(frame)))
	if err != nil {
		t.Fatalf("DecodeUITestRPCFrame: %v", err)
	}
	if sid != 42 || !bytes.Equal(got, payload) {
		t.Fatalf("roundtrip mismatch: sid=%d payload=%q", sid, string(got))
	}

	if _, _, err := DecodeUITestRPCFrame(bufio.NewReader(bytes.NewReader([]byte("bad_header_bytes_1234567890")))); err == nil {
		t.Fatal("expected DecodeUITestRPCFrame to fail on invalid header")
	}
}

type fakeUITestDaemonServer struct {
	ln       net.Listener
	mu       sync.Mutex
	apis     []string
	conns    []net.Conn
	failNext bool
}

func startFakeUITestDaemon(t *testing.T) *fakeUITestDaemonServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srv := &fakeUITestDaemonServer{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			srv.mu.Lock()
			srv.conns = append(srv.conns, c)
			srv.mu.Unlock()
			go srv.handleConn(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		srv.closeAllConns()
	})
	return srv
}

func (s *fakeUITestDaemonServer) closeAllConns() {
	s.mu.Lock()
	conns := append([]net.Conn(nil), s.conns...)
	s.conns = nil
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (s *fakeUITestDaemonServer) recordedAPIs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.apis...)
}

func (s *fakeUITestDaemonServer) handleConn(c net.Conn) {
	defer c.Close()
	rd := bufio.NewReader(c)
	for {
		sid, raw, err := DecodeUITestRPCFrame(rd)
		if err != nil {
			return
		}
		var req UITestRPCRequest
		if uErr := json.Unmarshal(raw, &req); uErr != nil {
			return
		}
		apiName, _ := req.Params["api"].(string)
		s.mu.Lock()
		s.apis = append(s.apis, apiName)
		shouldDrop := s.failNext
		s.mu.Unlock()
		if shouldDrop {
			_ = c.Close()
			return
		}

		var result any = true
		if apiName == "captureLayout" {
			result = `{"attributes":{"type":"root","bundleName":"com.example.demo","pagePath":"pages/Home","bounds":"[0,0][1260,2720]"},"children":[{"attributes":{"type":"Button","id":"btn_go","text":"立即体验","bounds":"[100,200][500,320]"}}]}`
		}
		replyBytes, _ := json.Marshal(map[string]any{
			"request_id": req.RequestID,
			"result":     result,
		})
		frame, _ := EncodeUITestRPCFrame(sid, replyBytes)
		if _, wErr := c.Write(frame); wErr != nil {
			return
		}
	}
}

func TestDaemonController_And_HybridFallback(t *testing.T) {
	srv := startFakeUITestDaemon(t)
	runner := &mockRunner{}
	client := NewClientWithRunner(runner)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	dc, err := StartDaemonController(ctx, client, "FMR0224912000888", DaemonConfig{
		LocalAddr: srv.ln.Addr().String(),
	})
	if err != nil {
		t.Fatalf("StartDaemonController: %v", err)
	}
	hc := NewHybridController(NewCLIController(client, "FMR0224912000888"), dc)
	defer hc.Close()

	if hc.Mode() != "daemon" || !hc.SupportsRealtimeDrag() {
		t.Fatalf("expected daemon mode with realtime drag, got mode=%s drag=%v", hc.Mode(), hc.SupportsRealtimeDrag())
	}
	if err := hc.Tap(ctx, 200, 300); err != nil {
		t.Fatalf("Tap(daemon): %v", err)
	}
	if err := hc.TouchDown(ctx, 0, 100, 200); err != nil {
		t.Fatalf("TouchDown(daemon): %v", err)
	}
	if err := hc.TouchMove(ctx, 0, 150, 250); err != nil {
		t.Fatalf("TouchMove(daemon): %v", err)
	}
	if err := hc.TouchUp(ctx, 0, 160, 260); err != nil {
		t.Fatalf("TouchUp(daemon): %v", err)
	}
	if err := hc.SetClipboard(ctx, "你好鸿蒙"); err != nil {
		t.Fatalf("SetClipboard(daemon): %v", err)
	}
	rawLayout, err := hc.DumpLayoutJSON(ctx)
	if err != nil {
		t.Fatalf("DumpLayoutJSON(daemon): %v", err)
	}
	parsed, err := ParseHarmonyUITestJSON("FMR0224912000888", rawLayout, 1260, 2720)
	if err != nil {
		t.Fatalf("ParseHarmonyUITestJSON: %v", err)
	}
	if parsed.WindowTitle != "com.example.demo/pages/Home" {
		t.Fatalf("expected WindowTitle with pagePath, got %q", parsed.WindowTitle)
	}
	if len(parsed.Root.Children) != 1 || !parsed.Root.Children[0].Clickable {
		t.Fatalf("expected ArkUI Button to default Clickable=true, got %+v", parsed.Root.Children)
	}

	// Simulate daemon TCP drop -> next Tap must transparently fall back to CLI `uitest uiInput click` without error!
	srv.mu.Lock()
	srv.failNext = true
	srv.mu.Unlock()
	if err := hc.Tap(ctx, 333, 444); err != nil {
		t.Fatalf("Tap after daemon drop should fall back to CLI, got err=%v", err)
	}
	if hc.Mode() != "cli" {
		t.Fatalf("expected HybridController to drop broken daemon and enter cli mode, got %s", hc.Mode())
	}
	cmds := strings.Join(runner.recordedCommands(), "\n")
	if !strings.Contains(cmds, "uitest uiInput click 333 444") {
		t.Fatalf("expected CLI fallback click command, got:\n%s", cmds)
	}
}

func TestSession_DaemonRealtimeDrag_FoldableGeometry_And_QualityScale(t *testing.T) {
	srv := startFakeUITestDaemon(t)
	foldedFrame := makeTestJPEG(t, 1080, 2504)
	unfoldedFrame := makeTestJPEG(t, 2224, 2496)

	var frameMu sync.Mutex
	currentFrame := foldedFrame

	runner := &mockRunner{
		handler: func(args []string) ([]byte, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.Contains(joined, "file recv"):
				frameMu.Lock()
				f := currentFrame
				frameMu.Unlock()
				_ = os.WriteFile(args[len(args)-1], f, 0o600)
				return []byte("FileTransfer finish\n"), nil
			default:
				return []byte("OK\n"), nil
			}
		},
	}
	client := NewClientWithRunner(runner)
	dc, err := StartDaemonController(context.Background(), client, "FMR0224912000888", DaemonConfig{
		LocalAddr: srv.ln.Addr().String(),
	})
	if err != nil {
		t.Fatalf("StartDaemonController: %v", err)
	}

	pipe := newHarmonyTestPipe()
	sess, err := StartSession(context.Background(), SessionConfig{
		SessionID:       "ses_hm_fold",
		Serial:          "FMR0224912000888",
		PhysicalWidth:   1080,
		PhysicalHeight:  2504,
		Quality:         protocol.QualityConfig{MaxSize: 544, MaxFPS: 15},
		Client:          client,
		Pipe:            pipe,
		Daemon:          dc,
		CaptureInterval: 35 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Stop()

	// 1. Initial frame must be downscaled to short-side 544p (~544x1260)!
	f1 := <-pipe.upCh
	h1, pl1, err := protocol.DecodeFrame(f1)
	if err != nil || h1.Type != protocol.FrameScreenMeta {
		t.Fatalf("expected initial FrameScreenMeta, got %+v err=%v", h1, err)
	}
	meta1, _ := protocol.DecodeScreenMeta(h1, pl1)
	if meta1.CodedWidth != 544 || meta1.Rotation != 0 {
		t.Fatalf("expected 544p downscaled coded width and Rotation=0, got %+v", meta1)
	}
	f2 := <-pipe.upCh
	h2, pl2, _ := protocol.DecodeFrame(f2)
	if h2.Type != protocol.FrameVideoJPEG {
		t.Fatalf("expected FrameVideoJPEG, got %+v", h2)
	}
	jCfg, err := jpeg.DecodeConfig(bytes.NewReader(pl2))
	if err != nil || jCfg.Width != 544 {
		t.Fatalf("expected actual JPEG width 544, got %+v err=%v", jCfg, err)
	}

	// 2. Verify realtime daemon TouchDown -> TouchMove -> TouchUp forwarding
	pipe.downCh <- protocol.EncodeTouchFrame(100, protocol.TouchEvent{
		Action: protocol.TouchActionDown, PointerID: 0, X: 200, Y: 400, ScreenWidth: meta1.CodedWidth, ScreenHeight: meta1.CodedHeight,
	})
	pipe.downCh <- protocol.EncodeTouchFrame(120, protocol.TouchEvent{
		Action: protocol.TouchActionMove, PointerID: 0, X: 240, Y: 460, ScreenWidth: meta1.CodedWidth, ScreenHeight: meta1.CodedHeight,
	})
	pipe.downCh <- protocol.EncodeTouchFrame(140, protocol.TouchEvent{
		Action: protocol.TouchActionUp, PointerID: 0, X: 260, Y: 500, ScreenWidth: meta1.CodedWidth, ScreenHeight: meta1.CodedHeight,
	})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		apis := strings.Join(srv.recordedAPIs(), ",")
		if strings.Contains(apis, "Driver.touchDown") && strings.Contains(apis, "Driver.touchMove") && strings.Contains(apis, "Driver.touchUp") {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	apis := strings.Join(srv.recordedAPIs(), ",")
	if !strings.Contains(apis, "Driver.touchDown") || !strings.Contains(apis, "Driver.touchMove") || !strings.Contains(apis, "Driver.touchUp") {
		t.Fatalf("expected realtime daemon drag RPCs, got: %s", apis)
	}

	// 3. Simulate foldable unfold transition (1080x2504 -> 2224x2496, downscaled to 544x610)
	// Aspect ratio changes from ~0.43 to ~0.89 -> must emit new ScreenMeta with Rotation=0 and updated physical geometry!
	frameMu.Lock()
	currentFrame = unfoldedFrame
	frameMu.Unlock()

	var unfoldedMeta protocol.ScreenMeta
	gotUnfold := false
	metaDeadline := time.After(2 * time.Second)
	for !gotUnfold {
		select {
		case raw := <-pipe.upCh:
			hdr, pl, _ := protocol.DecodeFrame(raw)
			if hdr.Type == protocol.FrameScreenMeta {
				m, _ := protocol.DecodeScreenMeta(hdr, pl)
				if m.CodedWidth == 544 && m.CodedHeight < 700 {
					unfoldedMeta = m
					gotUnfold = true
				}
			}
		case <-metaDeadline:
			t.Fatal("timed out waiting for unfolded foldable ScreenMeta")
		}
	}
	if unfoldedMeta.Rotation != 0 || unfoldedMeta.PhysicalWidth != unfoldedMeta.CodedWidth || unfoldedMeta.PhysicalHeight != unfoldedMeta.CodedHeight {
		t.Fatalf("expected foldable transition to adopt new geometry with Rotation=0, got %+v", unfoldedMeta)
	}
}

func TestClient_InstallAppArchive_MultiModule(t *testing.T) {
	const udid = "FMR0224912000888"
	tmpDir := t.TempDir()
	appPath := filepath.Join(tmpDir, "demo-release.app")

	zf, err := os.Create(appPath)
	if err != nil {
		t.Fatalf("create app zip: %v", err)
	}
	zw := zip.NewWriter(zf)
	for name, content := range map[string]string{
		"entry-default.hap": "HAP_DATA_1",
		"shared-lib.hsp":    "HSP_DATA_2",
		"pack.info":         `{"app":{"bundleName":"com.example.multi"}}`,
	} {
		w, wErr := zw.Create(name)
		if wErr != nil {
			t.Fatalf("zip create %s: %v", name, wErr)
		}
		_, _ = w.Write([]byte(content))
	}
	_ = zw.Close()
	_ = zf.Close()

	runner := &mockRunner{
		handler: func(args []string) ([]byte, error) {
			return []byte("install bundle successfully.\n"), nil
		},
	}
	client := NewClientWithRunner(runner)
	if err := client.InstallHAP(context.Background(), udid, appPath); err != nil {
		t.Fatalf("InstallHAP(.app): %v", err)
	}

	cmds := strings.Join(runner.recordedCommands(), "\n")
	if !strings.Contains(cmds, "entry-default.hap") || !strings.Contains(cmds, "shared-lib.hsp") {
		t.Fatalf("expected both .hap and .hsp modules to be pushed, got:\n%s", cmds)
	}
	if !strings.Contains(cmds, "shell bm install -p /data/local/tmp/aerotest_pkg_") {
		t.Fatalf("expected atomic directory bm install -p command, got:\n%s", cmds)
	}
	if !strings.Contains(cmds, "shell rm -rf /data/local/tmp/aerotest_pkg_") {
		t.Fatalf("expected remote temp dir cleanup, got:\n%s", cmds)
	}
}

func TestClient_ReversePort_WirelessHDC_PullFileLimited_And_RestartServer(t *testing.T) {
	const udid = "FMR0224912000888"
	runner := &mockRunner{
		handler: func(args []string) ([]byte, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.Contains(joined, "ip addr show wlan0"):
				return []byte("inet 192.168.31.88/24 brd 192.168.31.255 scope global wlan0\n"), nil
			case strings.Contains(joined, "stat -c %s '/data/local/tmp/huge.bin'"):
				return []byte("99999999\n"), nil
			case strings.Contains(joined, "stat -c %s '/data/local/tmp/note.txt'"):
				return []byte("12\n"), nil
			case strings.Contains(joined, "file recv /data/local/tmp/note.txt"):
				_ = os.WriteFile(args[len(args)-1], []byte("hello-hmos!\n"), 0o600)
				return []byte("FileTransfer finish\n"), nil
			default:
				return []byte("OK\n"), nil
			}
		},
	}
	client := NewClientWithRunner(runner)
	ctx := context.Background()

	if err := client.ReversePort(ctx, udid, "tcp:18888", "tcp:8888"); err != nil {
		t.Fatalf("ReversePort: %v", err)
	}
	if err := client.RemoveReversePort(ctx, udid, "tcp:18888", "tcp:8888"); err != nil {
		t.Fatalf("RemoveReversePort: %v", err)
	}
	endpoint, err := client.EnableWirelessHDC(ctx, udid, 5555)
	if err != nil || endpoint != "192.168.31.88:5555" {
		t.Fatalf("EnableWirelessHDC = (%q, %v), want (192.168.31.88:5555, nil)", endpoint, err)
	}
	if err := client.RestartHDCServer(ctx); err != nil {
		t.Fatalf("RestartHDCServer: %v", err)
	}

	gotBytes, err := client.PullFileLimited(ctx, udid, "/data/local/tmp/note.txt", 1024)
	if err != nil || string(gotBytes) != "hello-hmos!\n" {
		t.Fatalf("PullFileLimited(note.txt) = (%q, %v)", string(gotBytes), err)
	}
	if _, err := client.PullFileLimited(ctx, udid, "/data/local/tmp/huge.bin", 1024); err == nil {
		t.Fatal("expected PullFileLimited to reject file exceeding maxBytes")
	}

	cmds := strings.Join(runner.recordedCommands(), "\n")
	for _, want := range []string{
		"-t " + udid + " rport tcp:18888 tcp:8888",
		"-t " + udid + " rport rm tcp:18888 tcp:8888",
		"-t " + udid + " tmode port 5555",
		"tconn 192.168.31.88:5555",
		"kill -r",
	} {
		if !strings.Contains(cmds, want) {
			t.Fatalf("missing expected hdc command %q in:\n%s", want, cmds)
		}
	}
}
