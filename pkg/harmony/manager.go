package harmony

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yingshuaichen/aero-harmony/pkg/protocol"
	"github.com/yingshuaichen/aero-harmony/pkg/webview"
)

// DoctorReportItem summarizes a single HarmonyOS environment diagnostic check.
type DoctorReportItem struct {
	ID      string `json:"id"`
	Status  string `json:"status"` // "ok" | "warn" | "error"
	Summary string `json:"summary"`
	Hint    string `json:"hint,omitempty"`
}

// ManagerConfig configures the unified high-level HarmonyOS NEXT Manager.
type ManagerConfig struct {
	HDCBinary         string
	Client            *Client
	EnableDaemonProbe bool
}

// Manager is the high-level Pure-Go HarmonyOS NEXT SDK entry point powering the CLI,
// embedded Web Remote Server, and built-in MCP Server.
type Manager struct {
	client            *Client
	enableDaemonProbe bool

	mu        sync.RWMutex
	snapshots map[string]protocol.UIHierarchyResult
	sessions  map[string]*Session
}

// NewManager constructs a HarmonyOS Manager with sensible defaults.
func NewManager(cfg ManagerConfig) *Manager {
	c := cfg.Client
	if c == nil {
		c = NewClient(cfg.HDCBinary)
	}
	return &Manager{
		client:            c,
		enableDaemonProbe: cfg.EnableDaemonProbe,
		snapshots:         make(map[string]protocol.UIHierarchyResult),
		sessions:          make(map[string]*Session),
	}
}

// Client returns the underlying low-level HDC Client.
func (m *Manager) Client() *Client { return m.client }

// DiscoverDevices enumerates connected HarmonyOS NEXT / OpenHarmony devices via `hdc`.
func (m *Manager) DiscoverDevices(ctx context.Context) ([]protocol.DeviceSnapshot, error) {
	devs, err := m.client.DiscoverDevices(ctx)
	if err != nil {
		return nil, err
	}
	if devs == nil {
		devs = []protocol.DeviceSnapshot{}
	}
	return devs, nil
}

// ResolveSerial returns `serial` when specified, or auto-selects the sole connected HarmonyOS device.
func (m *Manager) ResolveSerial(ctx context.Context, serial string) (string, error) {
	s := strings.TrimSpace(serial)
	if s != "" {
		if err := ValidateUDID(s); err != nil {
			return "", err
		}
		return s, nil
	}
	devs, err := m.DiscoverDevices(ctx)
	if err != nil {
		return "", err
	}
	switch len(devs) {
	case 0:
		return "", errors.New("no HarmonyOS NEXT device detected (check USB debugging, trust prompt, and `aero-harmony doctor`)")
	case 1:
		return devs[0].Serial, nil
	default:
		ids := make([]string, 0, len(devs))
		for _, d := range devs {
			ids = append(ids, d.Serial)
		}
		return "", fmt.Errorf("multiple HarmonyOS devices online (%s); specify --serial", strings.Join(ids, ", "))
	}
}

// Doctor inspects local `hdc`, DevEco SDK, connected HarmonyOS targets, and `uitest start-daemon` readiness.
func (m *Manager) Doctor(ctx context.Context) []DoctorReportItem {
	checks := make([]DoctorReportItem, 0, 5)

	hdcPath, hdcErr := ResolveHDCBinary()
	if hdcErr != nil {
		checks = append(checks, DoctorReportItem{
			ID:      "hdc",
			Status:  "error",
			Summary: "HarmonyOS `hdc` binary not found in PATH or DevEco Studio SDK paths",
			Hint:    "Install DevEco Studio / HarmonyOS Command Line Tools and add `toolchains` to PATH, or set AERO_HARMONY_HDC_PATH.",
		})
		return checks
	}

	verSummary := fmt.Sprintf("Found hdc at %s", hdcPath)
	if verOut, err := m.client.runTimeout(ctx, 3*time.Second, "-v"); err == nil {
		if line := strings.TrimSpace(string(verOut)); line != "" {
			verSummary = fmt.Sprintf("%s (%s)", verSummary, strings.Split(line, "\n")[0])
		}
	}
	checks = append(checks, DoctorReportItem{
		ID:      "hdc",
		Status:  "ok",
		Summary: verSummary,
	})

	rawTargets, listErr := m.client.runTimeout(ctx, 4*time.Second, "list", "targets", "-v")
	if listErr != nil {
		checks = append(checks, DoctorReportItem{
			ID:      "devices",
			Status:  "warn",
			Summary: fmt.Sprintf("hdc list targets failed: %v", listErr),
			Hint:    "Try `hdc kill -r` to restart a wedged hdc daemon, then reconnect USB.",
		})
		return checks
	}

	rawStr := string(rawTargets)
	targets := ParseListTargets(rawStr)
	if len(targets) == 0 {
		hint := "Enable Developer Options -> USB Debugging on HarmonyOS NEXT, unlock screen, and tap 'Always Allow' on the USB trust prompt."
		if strings.Contains(strings.ToLower(rawStr), "offline") || strings.Contains(strings.ToLower(rawStr), "unauthorized") {
			hint = "Device detected in Offline/Unauthorized state: unlock the HarmonyOS screen and accept the USB debugging trust dialog."
		}
		checks = append(checks, DoctorReportItem{
			ID:      "devices",
			Status:  "warn",
			Summary: "0 online HarmonyOS NEXT devices connected",
			Hint:    hint,
		})
		return checks
	}

	devs, _ := m.DiscoverDevices(ctx)
	checks = append(checks, DoctorReportItem{
		ID:      "devices",
		Status:  "ok",
		Summary: fmt.Sprintf("%d online HarmonyOS device(s) detected (%s)", len(targets), runtime.GOOS+"/"+runtime.GOARCH),
	})

	// Probe uitest daemon availability on the first online device.
	firstUDID := targets[0].UDID
	if len(devs) > 0 {
		firstUDID = devs[0].Serial
	}
	probeCtx, cancel := context.WithTimeout(ctx, 1800*time.Millisecond)
	dc, dErr := StartDaemonController(probeCtx, m.client, firstUDID, DaemonConfig{})
	cancel()
	if dErr == nil {
		_ = dc.Close()
		checks = append(checks, DoctorReportItem{
			ID:      "uitest_daemon",
			Status:  "ok",
			Summary: fmt.Sprintf("uitest start-daemon RPC handshake OK on %s (low-latency drag, clipboard & fast layout active)", firstUDID),
		})
	} else {
		checks = append(checks, DoctorReportItem{
			ID:      "uitest_daemon",
			Status:  "warn",
			Summary: fmt.Sprintf("uitest start-daemon unavailable on %s; automatic stateless CLI fallback is active", firstUDID),
			Hint:    "This is safe—aero-harmony automatically falls back to `uitest uiInput` & `uitest dumpLayout`.",
		})
	}

	checks = append(checks, DoctorReportItem{
		ID:      "hap_signing",
		Status:  "ok",
		Summary: "Supports .hap, .hsp, multi-module .app archives & ArkWeb CDP",
		Hint:    "If `app install` reports signature verification errors, register the device UDID in your HarmonyOS signing profile.",
	})

	return checks
}

// InspectStatus queries active HarmonyOS control channel, OS metadata, and daemon reachability.
func (m *Manager) InspectStatus(ctx context.Context, serial string) (protocol.HarmonyControlStatus, error) {
	udid, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return protocol.HarmonyControlStatus{}, err
	}
	snap, err := m.client.InspectDevice(ctx, udid, "")
	if err != nil {
		return protocol.HarmonyControlStatus{}, err
	}

	hdcBin, _ := ResolveHDCBinary()
	mode := "cli"
	screenEngine := "snapshot_display"
	daemonOK := false

	m.mu.RLock()
	activeSess := m.sessions[udid]
	m.mu.RUnlock()
	if activeSess != nil {
		mode = activeSess.ControlMode()
		daemonOK = mode == "daemon"
		screenEngine = activeSess.ScreenEngine()
	} else {
		if ResolveH264HelperBinary() != "" {
			screenEngine = "external_h264"
		}
		probeCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		if dc, dErr := StartDaemonController(probeCtx, m.client, udid, DaemonConfig{}); dErr == nil {
			daemonOK = true
			mode = "daemon"
			if screenEngine == "snapshot_display" {
				screenEngine = "uitest_daemon_stream"
			}
			_ = dc.Close()
		}
		cancel()
	}

	msg := "Stateless `uitest uiInput` CLI fallback mode active."
	if daemonOK {
		msg = "Persistent `uitest start-daemon` TCP RPC active (low-latency touch, clipboard & layout)."
	}
	return protocol.HarmonyControlStatus{
		Serial:          udid,
		OSVersion:       snap.EffectiveOSVersion(),
		SDKInt:          snap.SDKInt,
		ControlMode:     mode,
		ScreenEngine:    screenEngine,
		DaemonReachable: daemonOK,
		HDCBinary:       hdcBin,
		ConnectionType:  snap.EffectiveConnectionType(),
		Width:           snap.Width,
		Height:          snap.Height,
		Battery:         snap.Battery,
		BatteryTempC:    snap.BatteryTempC,
		Message:         msg,
	}, nil
}

// Screenshot captures a JPEG screenshot from `serial`.
func (m *Manager) Screenshot(ctx context.Context, serial string) ([]byte, string, error) {
	udid, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return nil, "", err
	}
	raw, err := m.client.CaptureScreenJPEG(ctx, udid, "")
	if err != nil {
		return nil, "", err
	}
	return raw, "image/jpeg", nil
}

// DumpUI captures the current ArkUI layout, enriches compact `#E1..#En` refs & `snapshotId`,
// and caches the snapshot for stale-page popup protection.
func (m *Manager) DumpUI(ctx context.Context, serial string) (protocol.UIHierarchyResult, error) {
	udid, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return protocol.UIHierarchyResult{}, err
	}

	m.mu.RLock()
	activeSess := m.sessions[udid]
	m.mu.RUnlock()

	var tree protocol.UIHierarchyResult
	if activeSess != nil {
		tree, err = activeSess.DumpUIHierarchy(ctx)
	} else {
		if m.enableDaemonProbe {
			probeCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
			if dc, dErr := StartDaemonController(probeCtx, m.client, udid, DaemonConfig{}); dErr == nil {
				rawJSON, dumpErr := dc.DumpLayoutJSON(ctx)
				_ = dc.Close()
				if dumpErr == nil && len(rawJSON) > 0 {
					if parsed, pErr := ParseHarmonyUITestJSON(udid, rawJSON, 0, 0); pErr == nil {
						parsed.DumpSource = protocol.UIDumpSourceHarmonyUITestDaemon
						tree = parsed
						err = nil
						cancel()
						goto cacheAndReturn
					}
				}
			}
			cancel()
		}
		tree, err = m.client.DumpUIHierarchy(ctx, udid, 0, 0)
	}
	if err != nil {
		return protocol.UIHierarchyResult{}, err
	}

cacheAndReturn:
	if tree.SnapshotID == "" || len(tree.CompactElements) == 0 {
		EnrichCompactSnapshot(&tree)
	}
	m.mu.Lock()
	m.snapshots[udid] = tree
	m.mu.Unlock()
	return tree, nil
}

// ResolveElementRef resolves `#E1` (or `E1`) against the latest snapshot for `serial`,
// enforcing `expectedSnapshotID` when supplied to prevent mis-taps on sudden popups.
func (m *Manager) ResolveElementRef(ctx context.Context, serial, ref, expectedSnapshotID string) (string, protocol.CompactUIElement, error) {
	udid, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return "", protocol.CompactUIElement{}, err
	}
	normRef := normalizeCompactRef(ref)
	if normRef == "" {
		return "", protocol.CompactUIElement{}, fmt.Errorf("invalid compact element ref %q (expected #E1..#En)", ref)
	}

	m.mu.RLock()
	snap, ok := m.snapshots[udid]
	m.mu.RUnlock()

	if expectedSnapshotID != "" {
		fresh, dumpErr := m.DumpUI(ctx, udid)
		if dumpErr != nil {
			return "", protocol.CompactUIElement{}, dumpErr
		}
		if fresh.SnapshotID != strings.TrimSpace(expectedSnapshotID) {
			return "", protocol.CompactUIElement{}, fmt.Errorf("%w: screen changed (expected %s, current %s); re-run ui-tree/dump_ui_hierarchy to inspect new popup or page",
				protocol.ErrStaleSnapshot, expectedSnapshotID, fresh.SnapshotID)
		}
		snap = fresh
		ok = true
	} else if !ok {
		fresh, dumpErr := m.DumpUI(ctx, udid)
		if dumpErr != nil {
			return "", protocol.CompactUIElement{}, dumpErr
		}
		snap = fresh
		ok = true
	}

	if ok {
		for _, el := range snap.CompactElements {
			if strings.EqualFold(el.Ref, normRef) {
				return udid, el, nil
			}
		}
	}
	return "", protocol.CompactUIElement{}, fmt.Errorf("element ref %s not found in current snapshot %s", normRef, snap.SnapshotID)
}

// TapRef taps compact element ref `#E1` with optional `expectedSnapshotID` anti-popup guard.
func (m *Manager) TapRef(ctx context.Context, serial, ref, expectedSnapshotID string) (protocol.CompactUIElement, error) {
	udid, el, err := m.ResolveElementRef(ctx, serial, ref, expectedSnapshotID)
	if err != nil {
		return protocol.CompactUIElement{}, err
	}
	_, err = m.ExecuteAction(ctx, protocol.AutomationActionPayload{
		Serial: udid,
		Action: protocol.AutomationActionTap,
		X:      el.CenterX,
		Y:      el.CenterY,
	})
	return el, err
}

// InputRef taps compact element ref `#E1` (if provided) and types UTF-8 text.
func (m *Manager) InputRef(ctx context.Context, serial, ref, expectedSnapshotID, text string) error {
	udid, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return err
	}
	fx, fy := 0, 0
	if strings.TrimSpace(ref) != "" {
		_, el, rErr := m.ResolveElementRef(ctx, udid, ref, expectedSnapshotID)
		if rErr != nil {
			return rErr
		}
		fx, fy = el.CenterX, el.CenterY
		// Only pre-tap in daemon mode; in CLI mode `uitest uiInput inputText fx fy` already taps (fx, fy).
		if ctrl := m.controllerFor(udid); ctrl != nil && ctrl.Mode() == "daemon" {
			if _, tapErr := m.ExecuteAction(ctx, protocol.AutomationActionPayload{
				Serial: udid,
				Action: protocol.AutomationActionTap,
				X:      fx,
				Y:      fy,
			}); tapErr != nil {
				return tapErr
			}
		}
	} else if strings.TrimSpace(expectedSnapshotID) != "" {
		fresh, dumpErr := m.DumpUI(ctx, udid)
		if dumpErr != nil {
			return dumpErr
		}
		if fresh.SnapshotID != strings.TrimSpace(expectedSnapshotID) {
			return fmt.Errorf("%w: screen changed (expected %s, current %s); re-run ui-tree/dump_ui_hierarchy to inspect new popup or page",
				protocol.ErrStaleSnapshot, expectedSnapshotID, fresh.SnapshotID)
		}
	}
	_, err = m.ExecuteAction(ctx, protocol.AutomationActionPayload{
		Serial: udid,
		Action: protocol.AutomationActionInputText,
		X:      fx,
		Y:      fy,
		Text:   text,
	})
	return err
}

// ExecuteAction runs one atomic UI interaction against `pl.Serial`.
func (m *Manager) ExecuteAction(ctx context.Context, pl protocol.AutomationActionPayload) (protocol.AutomationActionResult, error) {
	udid, err := m.ResolveSerial(ctx, pl.Serial)
	if err != nil {
		return protocol.AutomationActionResult{}, err
	}

	ctrl := m.controllerFor(udid)
	switch strings.TrimSpace(pl.Action) {
	case protocol.AutomationActionTap:
		if err := ctrl.Tap(ctx, pl.X, pl.Y); err != nil {
			return protocol.AutomationActionResult{}, err
		}
		return protocol.AutomationActionResult{Message: fmt.Sprintf("tapped (%d, %d)", pl.X, pl.Y)}, nil

	case protocol.AutomationActionDoubleTap:
		if err := ctrl.DoubleTap(ctx, pl.X, pl.Y); err != nil {
			return protocol.AutomationActionResult{}, err
		}
		return protocol.AutomationActionResult{Message: fmt.Sprintf("double-tapped (%d, %d)", pl.X, pl.Y)}, nil

	case protocol.AutomationActionLongPress:
		dur := pl.DurationMs
		if dur <= 0 {
			dur = 1000
		}
		if err := ctrl.LongPress(ctx, pl.X, pl.Y, dur); err != nil {
			return protocol.AutomationActionResult{}, err
		}
		return protocol.AutomationActionResult{Message: fmt.Sprintf("long-pressed (%d, %d) %dms", pl.X, pl.Y, dur)}, nil

	case protocol.AutomationActionSwipe:
		speed := harmonySwipeSpeedPxSec
		if pl.DurationMs > 0 {
			dx := float64(pl.EndX - pl.X)
			dy := float64(pl.EndY - pl.Y)
			dist := math.Hypot(dx, dy)
			if dist > 0 {
				pxPerSec := int(math.Round(1000.0 * dist / float64(pl.DurationMs)))
				speed = clampInt(pxPerSec, 200, 15000)
			}
		}
		if err := ctrl.Swipe(ctx, pl.X, pl.Y, pl.EndX, pl.EndY, speed); err != nil {
			return protocol.AutomationActionResult{}, err
		}
		return protocol.AutomationActionResult{Message: fmt.Sprintf("swiped (%d,%d)->(%d,%d)", pl.X, pl.Y, pl.EndX, pl.EndY)}, nil

	case protocol.AutomationActionInputText:
		if err := ctrl.InputText(ctx, pl.X, pl.Y, pl.Text); err != nil {
			return protocol.AutomationActionResult{}, err
		}
		return protocol.AutomationActionResult{Message: "text input sent"}, nil

	case protocol.AutomationActionClearText:
		_ = ctrl.CombineKeys(ctx, "2072", "2017") // Ctrl+A
		if err := ctrl.KeyEvent(ctx, "2055"); err != nil {
			return protocol.AutomationActionResult{}, err
		}
		return protocol.AutomationActionResult{Message: "cleared text"}, nil

	case protocol.AutomationActionKeyEvent:
		key := MapAndroidKeyToHarmony(pl.KeyCode)
		if err := ctrl.KeyEvent(ctx, key); err != nil {
			return protocol.AutomationActionResult{}, err
		}
		return protocol.AutomationActionResult{Message: fmt.Sprintf("keyEvent %s", key)}, nil

	case protocol.AutomationActionLock, protocol.AutomationActionUnlock:
		if err := ctrl.KeyEvent(ctx, "Power"); err != nil {
			return protocol.AutomationActionResult{}, err
		}
		return protocol.AutomationActionResult{Message: "power key toggled"}, nil

	case protocol.AutomationActionScreenshot:
		raw, _, sErr := m.Screenshot(ctx, udid)
		if sErr != nil {
			return protocol.AutomationActionResult{}, sErr
		}
		return protocol.AutomationActionResult{
			ScreenshotBase64: base64.StdEncoding.EncodeToString(raw),
			Message:          "captured screenshot",
		}, nil

	default:
		return protocol.AutomationActionResult{}, fmt.Errorf("unsupported action %q", pl.Action)
	}
}

// PressNamedKey maps human-readable key names (`home`, `back`, `recents`, `enter`, `delete`, `power`, `volume_up`, `volume_down`, `mute`)
// to HarmonyOS key events.
func (m *Manager) PressNamedKey(ctx context.Context, serial, keyName string) error {
	udid, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return err
	}
	var mapped string
	switch strings.ToLower(strings.TrimSpace(keyName)) {
	case "home":
		mapped = "Home"
	case "back":
		mapped = "Back"
	case "recents", "app_switch", "overview":
		mapped = "2078"
	case "power", "lock":
		mapped = "Power"
	case "volume_up", "vol_up":
		mapped = "16"
	case "volume_down", "vol_down":
		mapped = "17"
	case "mute", "volume_mute":
		mapped = "22"
	case "enter", "return":
		mapped = "2054"
	case "delete", "backspace", "del":
		mapped = "2055"
	case "tab":
		mapped = "2049"
	case "escape", "esc":
		mapped = "2070"
	default:
		if code, convErr := strconv.Atoi(strings.TrimSpace(keyName)); convErr == nil {
			mapped = MapAndroidKeyToHarmony(code)
		} else {
			return fmt.Errorf("unsupported HarmonyOS key %q", keyName)
		}
	}
	return m.controllerFor(udid).KeyEvent(ctx, mapped)
}

func (m *Manager) controllerFor(udid string) InputController {
	m.mu.RLock()
	activeSess := m.sessions[udid]
	m.mu.RUnlock()
	if activeSess != nil && activeSess.controller != nil {
		return activeSess.controller
	}
	return NewCLIController(m.client, udid)
}

// StartStream starts a HarmonyOS live stream & control session wired to `pipe` (for streampool.Pool).
func (m *Manager) StartStream(
	ctx context.Context,
	serial string,
	quality protocol.QualityConfig,
	pipe protocol.StreamPipe,
	onExit func(error),
) (*Session, error) {
	udid, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return nil, err
	}

	var physW, physH uint16
	if snap, inspErr := m.client.InspectDevice(ctx, udid, ""); inspErr == nil {
		if snap.Width > 0 && snap.Height > 0 {
			physW = uint16(snap.Width)
			physH = uint16(snap.Height)
		}
	}

	var sessPtr atomic.Pointer[Session]
	cleanupSession := func() {
		cur := sessPtr.Load()
		if cur == nil {
			return
		}
		m.mu.Lock()
		if m.sessions[udid] == cur {
			delete(m.sessions, udid)
		}
		m.mu.Unlock()
	}

	sess, err := StartSession(ctx, SessionConfig{
		SessionID:         pipe.SessionID(),
		Serial:            udid,
		PhysicalWidth:     physW,
		PhysicalHeight:    physH,
		Quality:           quality,
		Client:            m.client,
		Pipe:              pipe,
		EnableDaemonProbe: m.enableDaemonProbe,
		OnClosed:          cleanupSession,
		OnExit: func(exitErr error) {
			cleanupSession()
			if onExit != nil {
				onExit(exitErr)
			}
		},
	})
	if err != nil {
		return nil, err
	}

	sessPtr.Store(sess)
	m.mu.Lock()
	// Check if session already exited synchronously before registration.
	if sess.ctx.Err() == nil {
		m.sessions[udid] = sess
	}
	m.mu.Unlock()
	return sess, nil
}

// Close stops all active HarmonyOS streaming sessions tracked by this Manager.
func (m *Manager) Close() error {
	m.mu.Lock()
	active := make([]*Session, 0, len(m.sessions))
	for k, s := range m.sessions {
		if s != nil {
			active = append(active, s)
		}
		delete(m.sessions, k)
	}
	m.mu.Unlock()
	for _, s := range active {
		_ = s.Stop()
	}
	return nil
}

// ListApps enumerates installed HarmonyOS bundles.
func (m *Manager) ListApps(ctx context.Context, serial string, includeSystem bool) ([]protocol.AppPackageInfo, error) {
	udid, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return nil, err
	}
	return m.client.ListApps(ctx, udid, includeSystem)
}

// InstallApp installs a local `.hap`, `.hsp`, `.app` archive, or module directory onto `serial`.
func (m *Manager) InstallApp(ctx context.Context, serial, localPath string) error {
	udid, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return err
	}
	return m.client.InstallHAP(ctx, udid, localPath)
}

// LaunchApp launches a HarmonyOS bundle (auto-resolving its mainAbility).
func (m *Manager) LaunchApp(ctx context.Context, serial, bundleName string) error {
	udid, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return err
	}
	return m.client.LaunchApp(ctx, udid, bundleName)
}

// StopApp force-stops a HarmonyOS bundle.
func (m *Manager) StopApp(ctx context.Context, serial, bundleName string) error {
	udid, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return err
	}
	return m.client.StopApp(ctx, udid, bundleName)
}

// UninstallApp uninstalls a HarmonyOS bundle.
func (m *Manager) UninstallApp(ctx context.Context, serial, bundleName string) error {
	udid, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return err
	}
	return m.client.UninstallApp(ctx, udid, bundleName)
}

// ClearAppData clears a HarmonyOS bundle's local data via `bm clean -n <bundle> -d`.
func (m *Manager) ClearAppData(ctx context.Context, serial, bundleName string) error {
	udid, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return err
	}
	return m.client.ClearAppData(ctx, udid, bundleName)
}

// DumpLogs retrieves recent hilog lines (optionally filtered by substring/tag).
func (m *Manager) DumpLogs(ctx context.Context, serial string, maxLines int, filter string) ([]string, error) {
	udid, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return nil, err
	}
	f := strings.TrimSpace(filter)
	fetchLimit := maxLines
	if fetchLimit <= 0 {
		fetchLimit = 200
	}
	if f != "" {
		// Fetch a wider window before filtering so matching lines are not truncated away.
		fetchLimit = max(fetchLimit*8, 1000)
	}
	lines, err := m.client.DumpHilog(ctx, udid, fetchLimit)
	if err != nil {
		return nil, err
	}
	if f != "" {
		lowerF := strings.ToLower(f)
		filtered := make([]string, 0, len(lines))
		for _, line := range lines {
			if strings.Contains(strings.ToLower(line), lowerF) {
				filtered = append(filtered, line)
			}
		}
		lines = filtered
	}
	if maxLines > 0 && len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return lines, nil
}

// ListFiles lists files inside a HarmonyOS device directory.
func (m *Manager) ListFiles(ctx context.Context, serial, remoteDir string) ([]protocol.DeviceFileEntry, error) {
	udid, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return nil, err
	}
	dir := strings.TrimSpace(remoteDir)
	if dir == "" {
		dir = DefaultRemoteDownloadDir
	}
	cleaned := path.Clean(dir)
	if !strings.HasPrefix(cleaned, "/") || hasPathTraversalSegment(dir) || strings.ContainsAny(dir, "\x00\r\n") {
		return nil, fmt.Errorf("harmony list files: invalid remote path %q", remoteDir)
	}
	out, err := m.client.ShellCommand(ctx, udid, "ls -la "+shellSingleQuote(cleaned))
	if err != nil {
		return nil, err
	}
	return parsePOSIXLSOutput(cleaned, out), nil
}

// PushFile uploads a local file onto the HarmonyOS device.
func (m *Manager) PushFile(ctx context.Context, serial, localPath, targetDir string) (protocol.FilePushResult, error) {
	udid, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return protocol.FilePushResult{}, err
	}
	return m.client.PushFile(ctx, udid, localPath, targetDir, "")
}

// PullFile downloads a file from the HarmonyOS device (bounded at 20 MiB).
func (m *Manager) PullFile(ctx context.Context, serial, remotePath string) ([]byte, error) {
	udid, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return nil, err
	}
	return m.client.PullFileLimited(ctx, udid, remotePath, 20<<20)
}

// EnableWirelessHDC enables TCP/IP wireless HDC on `port` (default 5555) and connects to `<wlan0_ip>:<port>`.
func (m *Manager) EnableWirelessHDC(ctx context.Context, serial string, port int) (string, error) {
	udid, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return "", err
	}
	return m.client.EnableWirelessHDC(ctx, udid, port)
}

// ListWebViews discovers inspectable ArkWeb H5 pages via `/proc/net/unix` + ephemeral `hdc fport` CDP.
func (m *Manager) ListWebViews(ctx context.Context, serial string) ([]protocol.WebViewTarget, error) {
	udid, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return nil, err
	}
	return webview.ListHarmonyWebViews(ctx, m.client, udid)
}

// EvalWebView executes JavaScript inside a HarmonyOS ArkWeb page target (auto-resolving socketName when omitted).
func (m *Manager) EvalWebView(ctx context.Context, serial, socketName, targetID, expression string) (protocol.WebViewEvalResult, error) {
	udid, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return protocol.WebViewEvalResult{}, err
	}
	sock, tgt, err := m.resolveWebViewTarget(ctx, udid, socketName, targetID)
	if err != nil {
		return protocol.WebViewEvalResult{}, err
	}
	return webview.EvaluateHarmonyJavaScript(ctx, m.client, udid, sock, tgt, expression)
}

// ExecWebViewCDP executes a structured CDP JSON-RPC command against an ArkWeb target.
func (m *Manager) ExecWebViewCDP(ctx context.Context, serial, socketName, targetID, method string, params json.RawMessage, preEnable []string) (protocol.WebViewCDPCommandResult, error) {
	udid, err := m.ResolveSerial(ctx, serial)
	if err != nil {
		return protocol.WebViewCDPCommandResult{}, err
	}
	sock, tgt, err := m.resolveWebViewTarget(ctx, udid, socketName, targetID)
	if err != nil {
		return protocol.WebViewCDPCommandResult{}, err
	}
	return webview.ExecuteHarmonyCDPCommand(ctx, m.client, udid, sock, tgt, method, params, preEnable)
}

func (m *Manager) resolveWebViewTarget(ctx context.Context, udid, socketName, targetID string) (string, string, error) {
	sock := strings.TrimSpace(socketName)
	tgt := strings.TrimSpace(targetID)
	if sock != "" && tgt != "" {
		return sock, tgt, nil
	}
	list, err := webview.ListHarmonyWebViews(ctx, m.client, udid)
	if err != nil {
		return "", "", err
	}
	if len(list) == 0 {
		return "", "", errors.New("no inspectable HarmonyOS ArkWeb targets found (ensure Web.setWebDebuggingAccess(true) is enabled)")
	}
	if tgt == "" {
		return list[0].SocketName, list[0].ID, nil
	}
	for _, item := range list {
		if item.ID == tgt && (sock == "" || item.SocketName == sock) {
			return item.SocketName, item.ID, nil
		}
	}
	return "", "", fmt.Errorf("ArkWeb target %q not found on %s", tgt, udid)
}

func normalizeCompactRef(ref string) string {
	s := strings.TrimSpace(ref)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "@e") || strings.HasPrefix(s, "@E") {
		s = "#E" + s[2:]
	} else if strings.HasPrefix(s, "e") || strings.HasPrefix(s, "E") {
		s = "#E" + s[1:]
	} else if strings.HasPrefix(s, "#e") {
		s = "#E" + s[2:]
	}
	if !strings.HasPrefix(s, "#E") || len(s) < 3 {
		return ""
	}
	if _, err := strconv.Atoi(s[2:]); err != nil {
		return ""
	}
	return s
}

func parsePOSIXLSOutput(baseDir, raw string) []protocol.DeviceFileEntry {
	var out []protocol.DeviceFileEntry
	for _, rawLine := range strings.Split(raw, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "total ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		mode := fields[0]
		if len(mode) < 4 {
			continue
		}
		isDir := strings.HasPrefix(mode, "d")
		// Typical `ls -la`: perms links owner group size date time name...
		var size int64
		var modTime, name string
		if len(fields) >= 8 {
			size, _ = strconv.ParseInt(fields[4], 10, 64)
			modTime = fields[5] + " " + fields[6]
			name = strings.Join(fields[7:], " ")
		} else {
			size, _ = strconv.ParseInt(fields[3], 10, 64)
			name = fields[len(fields)-1]
		}
		if idx := strings.Index(name, " -> "); idx > 0 {
			name = name[:idx]
		}
		if name == "" || name == "." || name == ".." {
			continue
		}
		out = append(out, protocol.DeviceFileEntry{
			Name:      name,
			Path:      path.Join(baseDir, name),
			IsDir:     isDir,
			SizeBytes: size,
			ModTime:   modTime,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return out[i].Name < out[j].Name
	})
	if out == nil {
		out = []protocol.DeviceFileEntry{}
	}
	return out
}
