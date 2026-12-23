package harmony

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yingshuaichen/aero-harmony/pkg/protocol"
)

type mockRunner struct {
	mu      sync.Mutex
	calls   [][]string
	handler func(args []string) ([]byte, error)
	stream  func(args []string) (io.ReadWriteCloser, error)
}

func (m *mockRunner) Run(_ context.Context, args ...string) ([]byte, error) {
	cp := append([]string(nil), args...)
	m.mu.Lock()
	m.calls = append(m.calls, cp)
	h := m.handler
	m.mu.Unlock()
	if h != nil {
		return h(cp)
	}
	return nil, nil
}

func (m *mockRunner) StartStream(_ context.Context, args ...string) (io.ReadWriteCloser, error) {
	cp := append([]string(nil), args...)
	m.mu.Lock()
	m.calls = append(m.calls, cp)
	st := m.stream
	m.mu.Unlock()
	if st != nil {
		return st(cp)
	}
	return nil, ErrHDCNotFound
}

func (m *mockRunner) recordedCommands() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.calls))
	for i, c := range m.calls {
		out[i] = strings.Join(c, " ")
	}
	return out
}

func makeTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 10, G: 120, B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 75}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

type harmonyTestPipe struct {
	upCh     chan []byte
	downCh   chan []byte
	closedCh chan struct{}
	once     sync.Once
}

func newHarmonyTestPipe() *harmonyTestPipe {
	return &harmonyTestPipe{
		upCh:     make(chan []byte, 64),
		downCh:   make(chan []byte, 64),
		closedCh: make(chan struct{}),
	}
}

func (p *harmonyTestPipe) SessionID() string { return "ses_hm_test" }

func (p *harmonyTestPipe) SendBinaryFrame(ctx context.Context, frame []byte) error {
	cp := bytes.Clone(frame)
	select {
	case <-p.closedCh:
		return io.ErrClosedPipe
	case <-ctx.Done():
		return ctx.Err()
	case p.upCh <- cp:
		return nil
	}
}

func (p *harmonyTestPipe) RecvBinaryFrame(ctx context.Context) ([]byte, error) {
	select {
	case <-p.closedCh:
		return nil, io.EOF
	case <-ctx.Done():
		return nil, ctx.Err()
	case f := <-p.downCh:
		return f, nil
	}
}

func (p *harmonyTestPipe) Close() error {
	p.once.Do(func() { close(p.closedCh) })
	return nil
}

func TestResolveHDCBinaryAndSilentMissingDiscovery(t *testing.T) {
	// 1. Missing hdc binary -> DiscoverDevices returns nil, nil silently!
	missingClient := NewClientWithRunner(&mockRunner{
		handler: func(_ []string) ([]byte, error) {
			return nil, ErrHDCNotFound
		},
	})
	snaps, err := missingClient.DiscoverDevices(context.Background())
	if err != nil || len(snaps) != 0 {
		t.Fatalf("DiscoverDevices(missing hdc) = (%v, %v), want (nil, nil)", snaps, err)
	}

	// 2. Candidate glob generation for macOS & Windows
	macGlobs := candidateHDCGlobs("darwin", "/Users/tester", "", "")
	if len(macGlobs) < 4 || !strings.Contains(macGlobs[0], "DevEco-Studio.app") {
		t.Fatalf("unexpected darwin candidate globs: %v", macGlobs)
	}
	winGlobs := candidateHDCGlobs("windows", "", `C:\Users\qa\AppData\Local`, `C:\Program Files`)
	if len(winGlobs) < 3 || !strings.HasSuffix(winGlobs[0], "hdc.exe") {
		t.Fatalf("unexpected windows candidate globs: %v", winGlobs)
	}

	// 3. AEROTEST_HDC_PATH resolution
	if runtime.GOOS != "windows" {
		fakeHDC := filepath.Join(t.TempDir(), "hdc")
		if err := os.WriteFile(fakeHDC, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AEROTEST_HDC_PATH", fakeHDC)
		resolved, err := ResolveHDCBinary()
		if err != nil || resolved != fakeHDC {
			t.Fatalf("ResolveHDCBinary() = (%q, %v), want (%q, nil)", resolved, err, fakeHDC)
		}
	}
}

func TestDiscoverDevicesAndMetadataParsing(t *testing.T) {
	listTargetsOut := strings.Join([]string{
		"FMR0224912000888\tUSB\tConnected\tlocalhost\thdc",
		"192.168.1.66:5555\tTCP\tConnected\t192.168.1.66\thdc",
		"DEAD0001\tUSB\tOffline\tlocalhost\thdc",
		"[Empty]",
	}, "\n")

	paramOut := `
const.product.brand = HUAWEI
const.product.model = ALN-AL00
const.ohos.fullname = OpenHarmony-5.0.0.71
const.product.software.version = ALN-AL00 5.0.0.102(SP8C00E73R4P17)
const.ohos.apiversion = 13
const.product.cpu.abilist = arm64-v8a,armeabi-v7a
`
	screenOut := `RenderService screen 0: physical resolution=1260x2720, refreshRate=120`
	batteryOut := `BatteryService:
  capacity: 91
  voltage: 4280000
`

	runner := &mockRunner{
		handler: func(args []string) ([]byte, error) {
			joined := strings.Join(args, " ")
			switch {
			case joined == "list targets -v":
				return []byte(listTargetsOut), nil
			case strings.HasSuffix(joined, "shell param get"):
				return []byte(paramOut), nil
			case strings.Contains(joined, "RenderService"):
				return []byte(screenOut), nil
			case strings.Contains(joined, "hidumper -s 3302"):
				return []byte(batteryOut), nil
			default:
				return nil, nil
			}
		},
	}

	client := NewClientWithRunner(runner)
	devices, err := client.DiscoverDevices(context.Background())
	if err != nil {
		t.Fatalf("DiscoverDevices() error: %v", err)
	}
	if len(devices) != 2 {
		t.Fatalf("expected 2 online HarmonyOS devices, got %d: %+v", len(devices), devices)
	}

	usbDev := devices[0]
	if usbDev.Serial != "FMR0224912000888" ||
		usbDev.Platform != protocol.PlatformHarmonyOS ||
		usbDev.EffectivePlatform() != protocol.PlatformHarmonyOS ||
		!usbDev.IsHarmonyOS() ||
		usbDev.ConnectionType != protocol.ConnectionUSB ||
		usbDev.Brand != "HUAWEI" ||
		usbDev.Model != "ALN-AL00" ||
		usbDev.OSVersion != "HarmonyOS NEXT 5.0.0" ||
		usbDev.AndroidVersion != "HarmonyOS NEXT 5.0.0" ||
		usbDev.SDKInt != 13 ||
		usbDev.ABI != "arm64-v8a" ||
		usbDev.Width != 1260 ||
		usbDev.Height != 2720 ||
		usbDev.Battery != 91 {
		t.Fatalf("unexpected USB HarmonyOS snapshot: %+v", usbDev)
	}

	wifiDev := devices[1]
	if wifiDev.Serial != "192.168.1.66:5555" || wifiDev.ConnectionType != protocol.ConnectionWiFi {
		t.Fatalf("unexpected Wi-Fi HarmonyOS snapshot: %+v", wifiDev)
	}

	// Reject flag-injection UDID
	if err := ValidateUDID("-t malicious"); err == nil {
		t.Fatal("expected ValidateUDID to reject leading '-' flag injection")
	}
}

func TestHarmonySession_CaptureFallbackAndDownstreamControls(t *testing.T) {
	sampleJPEG := makeTestJPEG(t, 630, 1360)

	runner := &mockRunner{
		handler: func(args []string) ([]byte, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.Contains(joined, "snapshot_display"):
				// Simulate snapshot_display unavailable so session falls back to `uitest screenCap -p`
				return []byte("/bin/sh: snapshot_display: inaccessible or not found\n"), nil
			case strings.Contains(joined, "uitest screenCap -p"):
				return []byte("ScreenCap saved to /data/local/tmp/aerotest_cap_ses_hm_1.jpeg\n"), nil
			case len(args) == 6 && args[2] == "file" && args[3] == "recv":
				// Write binary JPEG directly into destination local temp path (binary-safe against CRLF!)
				dstPath := args[5]
				if err := os.WriteFile(dstPath, sampleJPEG, 0o600); err != nil {
					return nil, err
				}
				return []byte("FileTransfer finish\n"), nil
			default:
				return []byte("OK\n"), nil
			}
		},
	}

	client := NewClientWithRunner(runner)
	pipe := newHarmonyTestPipe()

	sess, err := StartSession(context.Background(), SessionConfig{
		SessionID:       "ses_hm_1",
		Serial:          "FMR0224912000888",
		PhysicalWidth:   1260,
		PhysicalHeight:  2720,
		Quality:         protocol.ResolveQualityPreset(protocol.QualityHD),
		Client:          client,
		Pipe:            pipe,
		CaptureInterval: 40 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartSession() error: %v", err)
	}
	defer sess.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	// 1. Expect 0x04 FrameScreenMeta + 0x07 FrameVideoJPEG
	f1 := <-pipe.upCh
	h1, pl1, err := protocol.DecodeFrame(f1)
	if err != nil || h1.Type != protocol.FrameScreenMeta {
		t.Fatalf("expected FrameScreenMeta first, got hdr=%+v err=%v", h1, err)
	}
	meta, err := protocol.DecodeScreenMeta(h1, pl1)
	if err != nil || meta.CodedWidth != 630 || meta.CodedHeight != 1360 || meta.PhysicalWidth != 1260 || meta.PhysicalHeight != 2720 {
		t.Fatalf("unexpected ScreenMeta: %+v err=%v", meta, err)
	}

	f2 := <-pipe.upCh
	h2, pl2, err := protocol.DecodeFrame(f2)
	if err != nil || h2.Type != protocol.FrameVideoJPEG || !bytes.Equal(pl2, sampleJPEG) {
		t.Fatalf("expected FrameVideoJPEG matching sampleJPEG, got hdr=%+v len=%d", h2, len(pl2))
	}

	// 2. Ping -> immediate Pong
	pipe.downCh <- protocol.EncodePingFrame(555_666)
	deadline := time.After(2 * time.Second)
	gotPong := false
	for !gotPong {
		select {
		case raw := <-pipe.upCh:
			hdr, _, _ := protocol.DecodeFrame(raw)
			if hdr.Type == protocol.FramePong && hdr.TimestampUs == 555_666 {
				gotPong = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for FramePong")
		}
	}

	// 3. Downstream Touch click (scaled from 630x1360 coded viewport -> 1260x2720 physical device pixels),
	// longClick, swipe, keyEvent, textInject (with shell-injection characters!), device command
	// Click:
	pipe.downCh <- protocol.EncodeTouchFrame(1000, protocol.TouchEvent{
		Action: protocol.TouchActionDown, X: 200, Y: 300, ScreenWidth: 630, ScreenHeight: 1360,
	})
	pipe.downCh <- protocol.EncodeTouchFrame(1020, protocol.TouchEvent{
		Action: protocol.TouchActionUp, X: 202, Y: 301, ScreenWidth: 630, ScreenHeight: 1360,
	})

	// LongClick (>=450ms):
	pipe.downCh <- protocol.EncodeTouchFrame(2000, protocol.TouchEvent{
		Action: protocol.TouchActionDown, X: 120, Y: 240, ScreenWidth: 630, ScreenHeight: 1360,
	})
	time.Sleep(470 * time.Millisecond)
	pipe.downCh <- protocol.EncodeTouchFrame(2500, protocol.TouchEvent{
		Action: protocol.TouchActionUp, X: 121, Y: 241, ScreenWidth: 630, ScreenHeight: 1360,
	})

	// Swipe (>12px):
	pipe.downCh <- protocol.EncodeTouchFrame(3000, protocol.TouchEvent{
		Action: protocol.TouchActionDown, X: 300, Y: 1000, ScreenWidth: 630, ScreenHeight: 1360,
	})
	pipe.downCh <- protocol.EncodeTouchFrame(3100, protocol.TouchEvent{
		Action: protocol.TouchActionUp, X: 300, Y: 300, ScreenWidth: 630, ScreenHeight: 1360,
	})

	// Keys: Home(3)->Home, Back(4)->Back, VolumeUp(24)->16, Enter(66)->2054
	pipe.downCh <- protocol.EncodeKeyFrame(4000, protocol.KeyEvent{Action: protocol.KeyActionClick, KeyCode: 3})
	pipe.downCh <- protocol.EncodeKeyFrame(4010, protocol.KeyEvent{Action: protocol.KeyActionClick, KeyCode: 4})
	pipe.downCh <- protocol.EncodeKeyFrame(4020, protocol.KeyEvent{Action: protocol.KeyActionClick, KeyCode: 24})
	pipe.downCh <- protocol.EncodeKeyFrame(4030, protocol.KeyEvent{Action: protocol.KeyActionClick, KeyCode: 66})

	// TextInject with single quote & $(id) shell metacharacters -> safely single-quoted
	pipe.downCh <- protocol.EncodeTextInjectFrame(4040, "Hi'$(id)")
	// DeviceCommand VolumeDown -> 17
	pipe.downCh <- protocol.EncodeDeviceCommandFrame(4050, protocol.DeviceCmdVolumeDown)

	_ = ctx
	waitDeadline := time.Now().Add(2 * time.Second)
	wantSubstrings := []string{
		"uitest uiInput click 404 602",
		"uitest uiInput longClick 240 480",
		"uitest uiInput swipe 600 2000 600 600 1200",
		"uitest uiInput keyEvent Home",
		"uitest uiInput keyEvent Back",
		"uitest uiInput keyEvent 16",
		"uitest uiInput keyEvent 2054",
		`uitest uiInput inputText 242 482 'Hi'\''$(id)'`,
		"uitest uiInput keyEvent 17",
	}

	for time.Now().Before(waitDeadline) {
		cmds := runner.recordedCommands()
		joinedAll := strings.Join(cmds, "\n")
		allFound := true
		for _, w := range wantSubstrings {
			if !strings.Contains(joinedAll, w) {
				allFound = false
				break
			}
		}
		if allFound {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	joinedAll := strings.Join(runner.recordedCommands(), "\n")
	for _, w := range wantSubstrings {
		if !strings.Contains(joinedAll, w) {
			t.Fatalf("missing expected hdc command %q in:\n%s", w, joinedAll)
		}
	}
}

func TestAppsFilePushAndUITestDumpHierarchy(t *testing.T) {
	layoutJSON := `{
		"attributes": {
			"type": "root",
			"bundleName": "com.example.hmshop",
			"abilityName": "EntryAbility",
			"bounds": "[0,0][1260,2720]",
			"enabled": "true"
		},
		"children": [
			{
				"attributes": {
					"id": "btn_buy_now",
					"text": "立即购买",
					"description": "购买主按钮",
					"type": "Button",
					"bounds": "[100,200][500,320]",
					"clickable": "true",
					"enabled": "true",
					"focused": "false",
					"scrollable": "false",
					"selected": "false",
					"checked": "false"
				},
				"children": []
			},
			{
				"attributes": {
					"id": "list_products",
					"type": "List",
					"bounds": "[0,360][1260,2500]",
					"scrollable": "true",
					"enabled": "true"
				},
				"children": [
					{
						"attributes": {
							"text": "鸿蒙智联礼盒",
							"type": "Text",
							"bounds": "[48,400][600,480]",
							"clickable": "true",
							"enabled": "true"
						}
					}
				]
			}
		]
	}`

	runner := &mockRunner{
		handler: func(args []string) ([]byte, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.HasSuffix(joined, "shell bm dump -a"):
				return []byte("ID: 100:\n\tcom.ohos.systemui\n\tohos.global.systemres\n\tcom.example.hmshop\n"), nil
			case strings.Contains(joined, " install "):
				return []byte("[Info]App install path:/tmp/demo.hap, queuesize:0, msg:install bundle successfully.\n"), nil
			case strings.Contains(joined, "shell bm dump -n com.example.hmshop"):
				return []byte(`com.example.hmshop: {"mainAbility": "MainAbility"}`), nil
			case strings.Contains(joined, "uitest dumpLayout"):
				return []byte("DumpLayout saved to:/data/local/tmp/aerotest_layout.json\n"), nil
			case len(args) == 6 && args[2] == "file" && args[3] == "recv":
				return []byte("ok"), os.WriteFile(args[5], []byte(layoutJSON), 0o600)
			default:
				return []byte("OK\n"), nil
			}
		},
	}

	client := NewClientWithRunner(runner)
	const udid = "FMR0224912000888"

	// 1. ListApps filtering system bundles vs including system bundles
	userApps, err := client.ListApps(context.Background(), udid, false)
	if err != nil || len(userApps) != 1 || userApps[0].PackageName != "com.example.hmshop" {
		t.Fatalf("ListApps(includeSystem=false) = %+v, err=%v", userApps, err)
	}
	allApps, err := client.ListApps(context.Background(), udid, true)
	if err != nil || len(allApps) != 3 {
		t.Fatalf("ListApps(includeSystem=true) = %+v, err=%v", allApps, err)
	}

	// 2. InstallHAP, LaunchApp (discovers MainAbility), StopApp, UninstallApp
	tmpDir := t.TempDir()
	hapFile := filepath.Join(tmpDir, "demo.hap")
	if err := os.WriteFile(hapFile, []byte("FAKE_HAP_ARCHIVE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := client.InstallHAP(context.Background(), udid, hapFile); err != nil {
		t.Fatalf("InstallHAP() error: %v", err)
	}
	if err := client.LaunchApp(context.Background(), udid, "com.example.hmshop"); err != nil {
		t.Fatalf("LaunchApp() error: %v", err)
	}
	if err := client.StopApp(context.Background(), udid, "com.example.hmshop"); err != nil {
		t.Fatalf("StopApp() error: %v", err)
	}
	if err := client.UninstallApp(context.Background(), udid, "com.example.hmshop"); err != nil {
		t.Fatalf("UninstallApp() error: %v", err)
	}
	// Shell injection attempt in bundleName must be rejected
	if err := client.LaunchApp(context.Background(), udid, "com.bad;rm -rf /"); err == nil {
		t.Fatal("expected LaunchApp to reject invalid bundleName")
	}

	// 3. PushFile with path traversal sanitization
	pushSrc := filepath.Join(tmpDir, "test_doc.pdf")
	if err := os.WriteFile(pushSrc, []byte("PDF_DATA_123"), 0o644); err != nil {
		t.Fatal(err)
	}
	pushRes, err := client.PushFile(context.Background(), udid, pushSrc, "", "../../report 2026.pdf")
	if err != nil {
		t.Fatalf("PushFile() error: %v", err)
	}
	if pushRes.RemotePath != "/data/local/tmp/Download/report_2026.pdf" || pushRes.SizeBytes != 12 {
		t.Fatalf("unexpected FilePushResult: %+v", pushRes)
	}
	if _, err := client.PushFile(context.Background(), udid, pushSrc, "/data/local/tmp/../etc", "a.txt"); err == nil {
		t.Fatal("expected PushFile to reject '..' in remoteDir")
	}
	if _, err := client.PushFile(context.Background(), udid, pushSrc, "/etc", "a.txt"); err == nil {
		t.Fatal("expected PushFile to reject targetDir outside /sdcard or /data/local/tmp")
	}

	// Symlink traversal via localPath must be rejected by os.Lstat in both InstallHAP and PushFile
	symlinkPath := filepath.Join(tmpDir, "symlink_target.hap")
	if sErr := os.Symlink(pushSrc, symlinkPath); sErr == nil {
		if err := client.InstallHAP(context.Background(), udid, symlinkPath); err == nil {
			t.Fatal("expected InstallHAP to reject symlink localPath via os.Lstat")
		}
		if _, err := client.PushFile(context.Background(), udid, symlinkPath, "", "leak.pdf"); err == nil {
			t.Fatal("expected PushFile to reject symlink localPath via os.Lstat")
		}
	}

	// 4. DumpUIHierarchy & locators verification
	hier, err := client.DumpUIHierarchy(context.Background(), udid, 1260, 2720)
	if err != nil {
		t.Fatalf("DumpUIHierarchy() error: %v", err)
	}
	if hier.DumpSource != protocol.UIDumpSourceHarmonyUITest || hier.Width != 1260 || hier.Height != 2720 {
		t.Fatalf("unexpected hierarchy metadata: %+v", hier)
	}
	if hier.WindowTitle != "com.example.hmshop/EntryAbility" || len(hier.Root.Children) != 2 {
		t.Fatalf("unexpected hierarchy root: %+v", hier)
	}
	buyBtn := hier.Root.Children[0]
	if buyBtn.ResourceID != "btn_buy_now" ||
		buyBtn.Text != "立即购买" ||
		buyBtn.ContentDesc != "购买主按钮" ||
		!buyBtn.Clickable ||
		buyBtn.Bounds != (protocol.UIBounds{Left: 100, Top: 200, Right: 500, Bottom: 320}) ||
		buyBtn.Locators.ByID != "btn_buy_now" ||
		buyBtn.Locators.ByAccessibilityID != "购买主按钮" ||
		buyBtn.Locators.ByText != "立即购买" ||
		buyBtn.Locators.XPath != `//*[@resource-id='btn_buy_now']` ||
		buyBtn.Locators.SemanticFingerprint != "com.example.hmshop|btn_buy_now|Button|立即购买" {
		t.Fatalf("unexpected buyBtn UINode or Locators: %+v", buyBtn)
	}

	cmdsJoined := strings.Join(runner.recordedCommands(), "\n")
	if !strings.Contains(cmdsJoined, "aa start -b com.example.hmshop -a MainAbility") {
		t.Fatalf("expected LaunchApp to discover MainAbility, commands:\n%s", cmdsJoined)
	}

	// 5. ClearHilog, OpenHilogStream (with filter validation), OpenShellStream
	if err := client.ClearHilog(context.Background(), udid); err != nil {
		t.Fatalf("ClearHilog() error: %v", err)
	}
	if _, err := client.OpenHilogStream(context.Background(), udid, "-c;id"); err == nil {
		t.Fatal("expected OpenHilogStream to reject malicious filterSpec")
	}

	// 6. Security & Cleanup regressions:
	// - ValidateUDID rejects leading/trailing spaces & newlines
	for _, badUDID := range []string{" FMR0224912000888", "FMR0224912000888 ", "FMR0224912000888\n"} {
		if err := ValidateUDID(badUDID); err == nil {
			t.Fatalf("expected ValidateUDID(%q) to fail", badUDID)
		}
	}
	// - ParseHarmonyParams supports colon-separated key: value lines
	colonProps := ParseHarmonyParams("const.product.brand: HUAWEI\nconst.product.model: Mate70\n")
	if colonProps["const.product.brand"] != "HUAWEI" || colonProps["const.product.model"] != "Mate70" {
		t.Fatalf("unexpected colon-parsed params: %+v", colonProps)
	}
	// - extractMainAbility rejects '$' shell expansion metacharacters
	if got := extractMainAbility(`{"mainAbility": "Evil$Ability"}`); got != "" {
		t.Fatalf("expected '$' in mainAbility to be rejected, got %q", got)
	}
	// - DumpUIHierarchy uses unique aerotest_layout_<nano>_<seq>.json and removes it via rm -f
	if !strings.Contains(cmdsJoined, "uitest dumpLayout -p /data/local/tmp/aerotest_layout_") ||
		!strings.Contains(cmdsJoined, "rm -f /data/local/tmp/aerotest_layout_") {
		t.Fatalf("expected unique layout JSON path + rm -f cleanup in:\n%s", cmdsJoined)
	}

	// - One-shot CaptureScreenJPEG(slotID=="") uses unique oneshot path and cleans up via rm -f
	sampleJPG := makeTestJPEG(t, 320, 640)
	oneshotRunner := &mockRunner{
		handler: func(args []string) ([]byte, error) {
			if len(args) == 6 && args[2] == "file" && args[3] == "recv" {
				return []byte("ok"), os.WriteFile(args[5], sampleJPG, 0o600)
			}
			return []byte("ok"), nil
		},
	}
	oneshotClient := NewClientWithRunner(oneshotRunner)
	if _, err := oneshotClient.CaptureScreenJPEG(context.Background(), udid, ""); err != nil {
		t.Fatalf("one-shot CaptureScreenJPEG error: %v", err)
	}
	oneshotCmds := strings.Join(oneshotRunner.recordedCommands(), "\n")
	if !strings.Contains(oneshotCmds, "/data/local/tmp/aerotest_cap_oneshot_") ||
		!strings.Contains(oneshotCmds, "rm -f /data/local/tmp/aerotest_cap_oneshot_") {
		t.Fatalf("expected oneshot capture + rm -f cleanup, got:\n%s", oneshotCmds)
	}
}

func TestHarmonyClient_ReadBatteryInfoTemperatureParsing(t *testing.T) {
	// 1. Decidegrees (325 -> 32.5 °C)
	lvl1, temp1, ok1 := ParseHarmonyBatteryInfo("BatteryService:\n  capacity: 88\n  temperature: 325\n")
	if !ok1 || lvl1 != 88 || temp1 != 32.5 {
		t.Fatalf("ParseHarmonyBatteryInfo(325) = (lvl=%d, temp=%v, ok=%v), want (88, 32.5, true)", lvl1, temp1, ok1)
	}

	// 2. Whole Celsius (< 100, 32 -> 32.0 °C)
	lvl2, temp2, ok2 := ParseHarmonyBatteryInfo("level=76\ntemperature: 32\n")
	if !ok2 || lvl2 != 76 || temp2 != 32 {
		t.Fatalf("ParseHarmonyBatteryInfo(32) = (lvl=%d, temp=%v, ok=%v), want (76, 32, true)", lvl2, temp2, ok2)
	}

	// 3. Client.ReadBatteryInfo over mockRunner
	runner := &mockRunner{
		handler: func(args []string) ([]byte, error) {
			return []byte("BatteryService:\n  capacity: 93\n  temperature: 368\n"), nil
		},
	}
	client := NewClientWithRunner(runner)
	lvl3, temp3, err := client.ReadBatteryInfo(context.Background(), "FMR0224912000888")
	if err != nil || lvl3 != 93 || temp3 != 36.8 {
		t.Fatalf("ReadBatteryInfo() = (lvl=%d, temp=%v, err=%v), want (93, 36.8, nil)", lvl3, temp3, err)
	}
}

func TestHarmonyClient_ClearAppData(t *testing.T) {
	const udid = "FMR0224912000888"
	runner := &mockRunner{
		handler: func(args []string) ([]byte, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "com.example.fail") {
				return []byte("error: failed to clean bundle data.\n"), nil
			}
			return []byte("clean bundle data successfully.\n"), nil
		},
	}
	client := NewClientWithRunner(runner)

	if err := client.ClearAppData(context.Background(), udid, "com.example.shop"); err != nil {
		t.Fatalf("ClearAppData(valid) error: %v", err)
	}
	cmds := strings.Join(runner.recordedCommands(), "\n")
	if !strings.Contains(cmds, "-t "+udid+" shell bm clean -n com.example.shop -d") {
		t.Fatalf("expected bm clean -n com.example.shop -d command, got:\n%s", cmds)
	}

	if err := client.ClearAppData(context.Background(), udid, "com.example.fail"); err == nil {
		t.Fatal("expected ClearAppData error when bm clean reports error")
	}

	before := len(runner.recordedCommands())
	if err := client.ClearAppData(context.Background(), udid, "com.bad;reboot"); err == nil {
		t.Fatal("expected ClearAppData to reject malicious package name")
	}
	if len(runner.recordedCommands()) != before {
		t.Fatal("expected zero hdc commands for rejected package name")
	}
}

func TestBoundedFrameQueue_DropOldestAntiBacklog(t *testing.T) {
	q := NewBoundedFrameQueue(2)
	defer q.Close()

	if dropped := q.Push([]byte("frame-1")); dropped {
		t.Fatalf("frame-1 should not drop")
	}
	if dropped := q.Push([]byte("frame-2")); dropped {
		t.Fatalf("frame-2 should not drop")
	}
	if dropped := q.Push([]byte("frame-3")); !dropped {
		t.Fatalf("frame-3 must drop oldest (frame-1)")
	}
	if dropped := q.Push([]byte("frame-4")); !dropped {
		t.Fatalf("frame-4 must drop oldest (frame-2)")
	}

	if q.Len() != 2 {
		t.Fatalf("queue len = %d, want 2", q.Len())
	}
	if q.Dropped() != 2 {
		t.Fatalf("dropped count = %d, want 2", q.Dropped())
	}

	f1, ok := q.Pop(context.Background())
	if !ok || string(f1) != "frame-3" {
		t.Fatalf("first pop = %q (ok=%v), want frame-3", string(f1), ok)
	}
	f2, ok := q.Pop(context.Background())
	if !ok || string(f2) != "frame-4" {
		t.Fatalf("second pop = %q (ok=%v), want frame-4", string(f2), ok)
	}
}

func TestHDCReconnectPolicy_ExponentialBackoffAndRecovery(t *testing.T) {
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	probeCalls := 0
	var probeErr error = io.ErrUnexpectedEOF

	policy := NewHDCReconnectPolicy(HDCReconnectConfig{
		Now: func() time.Time { return now },
		Probe: func(ctx context.Context) error {
			probeCalls++
			return probeErr
		},
	})

	d1, ok := policy.AttemptReconnect(context.Background())
	if ok || d1 != 1*time.Second || policy.Attempts() != 1 {
		t.Fatalf("attempt 1: d=%v ok=%v attempts=%d", d1, ok, policy.Attempts())
	}
	d2, ok := policy.AttemptReconnect(context.Background())
	if ok || d2 != 2*time.Second || policy.Attempts() != 2 {
		t.Fatalf("attempt 2: d=%v ok=%v attempts=%d", d2, ok, policy.Attempts())
	}

	// Succeed on 3rd attempt -> resets attempts to 0.
	probeErr = nil
	d3, ok := policy.AttemptReconnect(context.Background())
	if !ok || d3 != 0 || policy.Attempts() != 0 {
		t.Fatalf("attempt 3 recovery: d=%v ok=%v attempts=%d", d3, ok, policy.Attempts())
	}
	if probeCalls != 3 {
		t.Fatalf("probeCalls = %d, want 3", probeCalls)
	}
}

func TestBoundedFrameQueue_ConcurrentPushPopCloseRace(t *testing.T) {
	for round := 0; round < 50; round++ {
		q := NewBoundedFrameQueue(2)
		var wg sync.WaitGroup

		for p := 0; p < 4; p++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 100; i++ {
					q.Push([]byte("jpeg-payload"))
				}
			}()
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if _, ok := q.Pop(context.Background()); !ok {
					return
				}
			}
		}()

		wg.Add(1)
		go func() {
			defer wg.Done()
			q.Close()
		}()

		wg.Wait()
	}
}
