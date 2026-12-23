package harmony

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultUITestDaemonPort is the device-side TCP port used by HarmonyOS / OpenHarmony `uitest start-daemon`.
	DefaultUITestDaemonPort = 8012

	uitestFrameHead       = "_uitest_rpc_message_head_"
	uitestFrameTail       = "_uitest_rpc_message_tail_"
	maxUITestRPCFrameSize = 16 << 20 // 16 MiB cap for full ArkUI layout JSON responses

	defaultDaemonDialTimeout  = 500 * time.Millisecond
	defaultDaemonRPCTimeout   = 4 * time.Second
	defaultDaemonRetryBackoff = 15 * time.Second
)

// ErrDaemonUnavailable indicates `uitest start-daemon` could not be reached on the device and CLI fallback should be used.
var ErrDaemonUnavailable = errors.New("harmony: uitest daemon unavailable")

// InputController abstracts HarmonyOS touch, key, text, clipboard, and UI layout operations
// across persistent `uitest start-daemon` RPC and stateless `uitest uiInput` CLI fallback.
type InputController interface {
	Mode() string
	SupportsRealtimeDrag() bool
	Tap(ctx context.Context, x, y int) error
	DoubleTap(ctx context.Context, x, y int) error
	LongPress(ctx context.Context, x, y int, durationMs int) error
	TouchDown(ctx context.Context, pointerID, x, y int) error
	TouchMove(ctx context.Context, pointerID, x, y int) error
	TouchUp(ctx context.Context, pointerID, x, y int) error
	Swipe(ctx context.Context, x1, y1, x2, y2, speedPxSec int) error
	KeyEvent(ctx context.Context, harmonyKey string) error
	CombineKeys(ctx context.Context, keys ...string) error
	InputText(ctx context.Context, focusX, focusY int, text string) error
	SetClipboard(ctx context.Context, text string) error
	DumpLayoutJSON(ctx context.Context) ([]byte, error)
	Close() error
}

// UITestRPCRequest models a HarmonyOS `uitest start-daemon` JSON-RPC request body.
type UITestRPCRequest struct {
	Module    string         `json:"module"`
	Method    string         `json:"method"`
	Params    map[string]any `json:"params,omitempty"`
	RequestID string         `json:"request_id"`
}

// UITestRPCResponse models a HarmonyOS `uitest start-daemon` JSON-RPC reply body.
type UITestRPCResponse struct {
	RequestID string          `json:"request_id,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Exception *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"exception,omitempty"`
	Error string `json:"error,omitempty"`
}

// EncodeUITestRPCFrame encodes payload bytes using the OpenHarmony `uitest` IPC frame format:
// `_uitest_rpc_message_head_` (25B) + sessionID (uint32 BE) + payloadLen (uint32 BE) + payload + `_uitest_rpc_message_tail_` (25B).
func EncodeUITestRPCFrame(sessionID uint32, payload []byte) ([]byte, error) {
	if len(payload) > maxUITestRPCFrameSize {
		return nil, fmt.Errorf("harmony uitest rpc payload too large: %d bytes", len(payload))
	}
	total := len(uitestFrameHead) + 8 + len(payload) + len(uitestFrameTail)
	buf := make([]byte, total)
	off := copy(buf, uitestFrameHead)
	binary.BigEndian.PutUint32(buf[off:off+4], sessionID)
	binary.BigEndian.PutUint32(buf[off+4:off+8], uint32(len(payload)))
	off += 8
	off += copy(buf[off:], payload)
	copy(buf[off:], uitestFrameTail)
	return buf, nil
}

// DecodeUITestRPCFrame reads one OpenHarmony `uitest` framed IPC message from r.
func DecodeUITestRPCFrame(r *bufio.Reader) (uint32, []byte, error) {
	headBuf := make([]byte, len(uitestFrameHead))
	if _, err := io.ReadFull(r, headBuf); err != nil {
		return 0, nil, err
	}
	if string(headBuf) != uitestFrameHead {
		return 0, nil, fmt.Errorf("harmony uitest rpc: unexpected frame header %q", string(headBuf))
	}
	var meta [8]byte
	if _, err := io.ReadFull(r, meta[:]); err != nil {
		return 0, nil, err
	}
	sessionID := binary.BigEndian.Uint32(meta[0:4])
	payloadLen := binary.BigEndian.Uint32(meta[4:8])
	if payloadLen > maxUITestRPCFrameSize {
		return 0, nil, fmt.Errorf("harmony uitest rpc: frame payload length %d exceeds limit", payloadLen)
	}
	payload := make([]byte, payloadLen)
	if payloadLen > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
	}
	tailBuf := make([]byte, len(uitestFrameTail))
	if _, err := io.ReadFull(r, tailBuf); err != nil {
		return 0, nil, err
	}
	if string(tailBuf) != uitestFrameTail {
		return 0, nil, fmt.Errorf("harmony uitest rpc: unexpected frame trailer %q", string(tailBuf))
	}
	return sessionID, payload, nil
}

// CLIController implements InputController using stateless `hdc shell uitest uiInput` / `dumpLayout` commands.
// It serves as the zero-dependency fallback when `uitest start-daemon` is unavailable.
type CLIController struct {
	client *Client
	serial string
}

// NewCLIController creates a stateless CLI-backed HarmonyOS InputController.
func NewCLIController(client *Client, serial string) *CLIController {
	return &CLIController{
		client: client,
		serial: strings.TrimSpace(serial),
	}
}

func (c *CLIController) Mode() string               { return "cli" }
func (c *CLIController) SupportsRealtimeDrag() bool { return false }

func (c *CLIController) Tap(ctx context.Context, x, y int) error {
	return c.client.ExecShellAction(ctx, c.serial, fmt.Sprintf("uitest uiInput click %d %d", x, y))
}

func (c *CLIController) DoubleTap(ctx context.Context, x, y int) error {
	return c.client.ExecShellAction(ctx, c.serial, fmt.Sprintf("uitest uiInput doubleClick %d %d", x, y))
}

func (c *CLIController) LongPress(ctx context.Context, x, y int, _ int) error {
	return c.client.ExecShellAction(ctx, c.serial, fmt.Sprintf("uitest uiInput longClick %d %d", x, y))
}

func (c *CLIController) TouchDown(ctx context.Context, _, x, y int) error {
	return c.Tap(ctx, x, y)
}

func (c *CLIController) TouchMove(_ context.Context, _, _, _ int) error {
	return nil
}

func (c *CLIController) TouchUp(_ context.Context, _, _, _ int) error {
	return nil
}

func (c *CLIController) Swipe(ctx context.Context, x1, y1, x2, y2, speedPxSec int) error {
	if speedPxSec <= 0 {
		speedPxSec = harmonySwipeSpeedPxSec
	}
	cmd := fmt.Sprintf("uitest uiInput swipe %d %d %d %d %d", x1, y1, x2, y2, speedPxSec)
	return c.client.ExecShellAction(ctx, c.serial, cmd)
}

func isSafeHarmonyKeyToken(k string) bool {
	if k == "" || len(k) > 32 {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

func (c *CLIController) KeyEvent(ctx context.Context, harmonyKey string) error {
	k := strings.TrimSpace(harmonyKey)
	if k == "" {
		return nil
	}
	if !isSafeHarmonyKeyToken(k) {
		return fmt.Errorf("harmony: invalid key token %q", harmonyKey)
	}
	return c.client.ExecShellAction(ctx, c.serial, "uitest uiInput keyEvent "+k)
}

func (c *CLIController) CombineKeys(ctx context.Context, keys ...string) error {
	var clean []string
	for _, k := range keys {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			if !isSafeHarmonyKeyToken(trimmed) {
				return fmt.Errorf("harmony: invalid key token %q", k)
			}
			clean = append(clean, trimmed)
		}
	}
	if len(clean) == 0 {
		return nil
	}
	return c.client.ExecShellAction(ctx, c.serial, "uitest uiInput keyEvent "+strings.Join(clean, " "))
}

func (c *CLIController) InputText(ctx context.Context, focusX, focusY int, text string) error {
	clean := sanitizeHarmonyInputText(text)
	if clean == "" {
		return nil
	}
	// When coordinates are explicitly known (>0), pass them to `inputText <x> <y> <text>`;
	// when no focus coordinates were supplied (0,0), try API 12+ focused `uitest uiInput text` first.
	if focusX <= 0 && focusY <= 0 {
		focusedCmd := fmt.Sprintf("uitest uiInput text %s", shellSingleQuote(clean))
		if err := c.client.ExecShellAction(ctx, c.serial, focusedCmd); err == nil {
			return nil
		}
	}
	cmd := BuildSafeInputTextCmd(focusX, focusY, clean)
	if cmd == "" {
		return nil
	}
	return c.client.ExecShellAction(ctx, c.serial, cmd)
}

func (c *CLIController) SetClipboard(ctx context.Context, text string) error {
	clean := sanitizeHarmonyInputText(text)
	if clean == "" {
		return nil
	}
	// Try HarmonyOS pasteboard CLI / focused input fallback safely.
	return c.InputText(ctx, 0, 0, clean)
}

func (c *CLIController) DumpLayoutJSON(ctx context.Context) ([]byte, error) {
	remoteLayoutPath := fmt.Sprintf("/data/local/tmp/aerotest_layout_%d_%d.json", time.Now().UnixNano(), layoutDumpSeq.Add(1))
	dumpOut, err := c.client.runTimeout(ctx, uiDumpTimeout, "-t", c.serial, "shell", "uitest dumpLayout -p "+remoteLayoutPath)
	if err != nil {
		return nil, fmt.Errorf("harmony uitest dumpLayout on %s: %w (%s)", c.serial, err, summarizeOutput(dumpOut))
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _ = c.client.runTimeout(cleanCtx, 2*time.Second, "-t", c.serial, "shell", "rm -f "+remoteLayoutPath)
		cancel()
	}()
	rawJSON, readErr := c.client.pullRemoteBinaryFile(ctx, c.serial, remoteLayoutPath)
	if readErr != nil {
		return nil, fmt.Errorf("harmony read layout JSON on %s: %w", c.serial, readErr)
	}
	return rawJSON, nil
}

func (c *CLIController) Close() error { return nil }

// DaemonConfig configures optional persistent `uitest start-daemon` connection behavior.
type DaemonConfig struct {
	RemotePort  int
	LocalAddr   string // Optional explicit host:port override (primarily for tests)
	DialTimeout time.Duration
	RPCTimeout  time.Duration
}

// DaemonController maintains a persistent TCP RPC connection to HarmonyOS `uitest start-daemon` via `hdc fport`.
type DaemonController struct {
	client     *Client
	serial     string
	localAddr  string
	localSpec  string
	remoteSpec string
	ownsFport  bool
	rpcTimeout time.Duration
	sessionID  uint32
	driverRef  string
	reqSeq     atomic.Uint64
	closedFlag atomic.Bool

	mu     sync.Mutex
	conn   net.Conn
	reader *bufio.Reader
	closed bool
}

// LocalAddr returns the local host:port forwarded to the device's uitest daemon (empty if unavailable).
func (d *DaemonController) LocalAddr() string {
	if d == nil {
		return ""
	}
	return d.localAddr
}

// DialDaemonController connects to an already-listening `uitest` RPC endpoint (useful for unit tests or pre-forwarded ports).
func DialDaemonController(ctx context.Context, addr string, timeout time.Duration) (*DaemonController, error) {
	if timeout <= 0 {
		timeout = defaultDaemonDialTimeout
	}
	dialer := &net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("%w: dial %s: %v", ErrDaemonUnavailable, addr, err)
	}
	dc := &DaemonController{
		localAddr:  addr,
		rpcTimeout: defaultDaemonRPCTimeout,
		sessionID:  1,
		conn:       conn,
		reader:     bufio.NewReaderSize(conn, 64*1024),
	}
	if err := dc.handshake(ctx); err != nil {
		_ = dc.Close()
		return nil, fmt.Errorf("%w: handshake %s: %v", ErrDaemonUnavailable, addr, err)
	}
	return dc, nil
}

// StartDaemonController ensures `uitest start-daemon` is running on `serial`, forwards its TCP port via `hdc fport`,
// and completes an RPC readiness handshake. If anything fails, any created `fport` is immediately cleaned up.
func StartDaemonController(ctx context.Context, client *Client, serial string, cfg DaemonConfig) (*DaemonController, error) {
	if client == nil {
		return nil, errors.New("harmony daemon: client must not be nil")
	}
	if err := ValidateUDID(serial); err != nil {
		return nil, err
	}
	dialTimeout := cfg.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultDaemonDialTimeout
	}
	rpcTimeout := cfg.RPCTimeout
	if rpcTimeout <= 0 {
		rpcTimeout = defaultDaemonRPCTimeout
	}
	if strings.TrimSpace(cfg.LocalAddr) != "" {
		dc, err := DialDaemonController(ctx, strings.TrimSpace(cfg.LocalAddr), dialTimeout)
		if err != nil {
			return nil, err
		}
		dc.client = client
		dc.serial = serial
		dc.rpcTimeout = rpcTimeout
		return dc, nil
	}

	remotePort := cfg.RemotePort
	if remotePort <= 0 {
		remotePort = DefaultUITestDaemonPort
	}

	// Best-effort check/launch of device-side `uitest start-daemon` (never blocks indefinitely).
	probeCtx, probeCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	pidOut, _ := client.runTimeout(probeCtx, 800*time.Millisecond, "-t", serial, "shell", "pidof uitest")
	coldStarted := false
	if strings.TrimSpace(string(pidOut)) == "" {
		_, _ = client.runTimeout(probeCtx, 800*time.Millisecond, "-t", serial, "shell", "nohup uitest start-daemon </dev/null >/dev/null 2>&1 &")
		coldStarted = true
	}
	probeCancel()

	localPort, err := allocateEphemeralLoopbackPort()
	if err != nil {
		return nil, fmt.Errorf("%w: allocate local port: %v", ErrDaemonUnavailable, err)
	}
	localSpec := "tcp:" + strconv.Itoa(localPort)
	remoteSpec := "tcp:" + strconv.Itoa(remotePort)
	if err := client.ForwardPort(ctx, serial, localSpec, remoteSpec); err != nil {
		return nil, fmt.Errorf("%w: fport %s -> %s: %v", ErrDaemonUnavailable, localSpec, remoteSpec, err)
	}

	addr := fmt.Sprintf("127.0.0.1:%d", localPort)
	dialer := &net.Dialer{Timeout: dialTimeout}
	var conn net.Conn
	attempts := 1
	if coldStarted {
		attempts = 4
	}
	for i := 0; i < attempts; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				err = ctx.Err()
				break
			case <-time.After(150 * time.Millisecond):
			}
		}
		conn, err = dialer.DialContext(ctx, "tcp", addr)
		if err == nil {
			break
		}
	}
	if err != nil {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = client.RemoveForwardPort(cleanCtx, serial, localSpec, remoteSpec)
		cancel()
		return nil, fmt.Errorf("%w: dial %s: %v", ErrDaemonUnavailable, addr, err)
	}

	dc := &DaemonController{
		client:     client,
		serial:     serial,
		localAddr:  addr,
		localSpec:  localSpec,
		remoteSpec: remoteSpec,
		ownsFport:  true,
		rpcTimeout: rpcTimeout,
		sessionID:  1,
		conn:       conn,
		reader:     bufio.NewReaderSize(conn, 64*1024),
	}
	if err := dc.handshake(ctx); err != nil {
		_ = dc.Close()
		return nil, fmt.Errorf("%w: handshake: %v", ErrDaemonUnavailable, err)
	}
	return dc, nil
}

func allocateEphemeralLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port, nil
}

func (d *DaemonController) Mode() string               { return "daemon" }
func (d *DaemonController) SupportsRealtimeDrag() bool { return true }

func (d *DaemonController) call(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closedFlag.Load() || d.conn == nil {
		return nil, ErrDaemonUnavailable
	}

	reqID := fmt.Sprintf("ah_%d", d.reqSeq.Add(1))
	req := UITestRPCRequest{
		Module:    "com.ohos.devicetest.hypiumApiHelper",
		Method:    method,
		Params:    params,
		RequestID: reqID,
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	frame, err := EncodeUITestRPCFrame(d.sessionID, body)
	if err != nil {
		return nil, err
	}

	deadline := time.Now().Add(d.rpcTimeout)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(deadline) {
		deadline = ctxDL
	}
	_ = d.conn.SetDeadline(deadline)

	if _, err := d.conn.Write(frame); err != nil {
		return nil, fmt.Errorf("harmony daemon write %s: %w", method, err)
	}
	_, respBytes, err := DecodeUITestRPCFrame(d.reader)
	if err != nil {
		return nil, fmt.Errorf("harmony daemon read %s: %w", method, err)
	}

	var resp UITestRPCResponse
	if err := json.Unmarshal(respBytes, &resp); err != nil {
		return nil, fmt.Errorf("harmony daemon decode %s: %w", method, err)
	}
	if resp.Exception != nil && (resp.Exception.Code != 0 || resp.Exception.Message != "") {
		return nil, fmt.Errorf("harmony daemon exception %d: %s", resp.Exception.Code, resp.Exception.Message)
	}
	if strings.TrimSpace(resp.Error) != "" {
		return nil, fmt.Errorf("harmony daemon error: %s", strings.TrimSpace(resp.Error))
	}
	return resp.Result, nil
}

func (d *DaemonController) handshake(ctx context.Context) error {
	hCtx, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
	defer cancel()
	res, err := d.call(hCtx, "callHypiumApi", map[string]any{
		"api":  "Driver.create",
		"args": []any{},
	})
	if err != nil {
		return err
	}
	var ref string
	if json.Unmarshal(bytes.TrimSpace(res), &ref) == nil && strings.TrimSpace(ref) != "" {
		d.driverRef = strings.TrimSpace(ref)
	}
	return nil
}

func (d *DaemonController) driverParams(api string, args []any) map[string]any {
	p := map[string]any{
		"api":  api,
		"args": args,
	}
	if d.driverRef != "" {
		p["this"] = d.driverRef
	}
	return p
}

func harmonyKeyToDaemonCode(harmonyKey string) any {
	k := strings.TrimSpace(harmonyKey)
	if n, err := strconv.Atoi(k); err == nil {
		return n
	}
	switch strings.ToLower(k) {
	case "home":
		return 1
	case "back":
		return 2
	case "volume_up", "vol_up":
		return 16
	case "volume_down", "vol_down":
		return 17
	case "power", "lock":
		return 18
	case "mute", "volume_mute":
		return 22
	case "enter", "return":
		return 2054
	case "del", "delete", "backspace":
		return 2055
	case "recents", "overview":
		return 2078
	default:
		return k
	}
}

func (d *DaemonController) Tap(ctx context.Context, x, y int) error {
	_, err := d.call(ctx, "callHypiumApi", d.driverParams("Driver.click", []any{x, y}))
	return err
}

func (d *DaemonController) DoubleTap(ctx context.Context, x, y int) error {
	_, err := d.call(ctx, "callHypiumApi", d.driverParams("Driver.doubleClick", []any{x, y}))
	return err
}

func (d *DaemonController) LongPress(ctx context.Context, x, y int, _ int) error {
	_, err := d.call(ctx, "callHypiumApi", d.driverParams("Driver.longClick", []any{x, y}))
	return err
}

func (d *DaemonController) TouchDown(ctx context.Context, pointerID, x, y int) error {
	_, err := d.call(ctx, "callHypiumApi", d.driverParams("Driver.touchDown", []any{pointerID, x, y}))
	return err
}

func (d *DaemonController) TouchMove(ctx context.Context, pointerID, x, y int) error {
	_, err := d.call(ctx, "callHypiumApi", d.driverParams("Driver.touchMove", []any{pointerID, x, y}))
	return err
}

func (d *DaemonController) TouchUp(ctx context.Context, pointerID, x, y int) error {
	_, err := d.call(ctx, "callHypiumApi", d.driverParams("Driver.touchUp", []any{pointerID, x, y}))
	return err
}

func (d *DaemonController) Swipe(ctx context.Context, x1, y1, x2, y2, speedPxSec int) error {
	if speedPxSec <= 0 {
		speedPxSec = harmonySwipeSpeedPxSec
	}
	_, err := d.call(ctx, "callHypiumApi", d.driverParams("Driver.swipe", []any{x1, y1, x2, y2, speedPxSec}))
	return err
}

func (d *DaemonController) KeyEvent(ctx context.Context, harmonyKey string) error {
	_, err := d.call(ctx, "callHypiumApi", d.driverParams("Driver.triggerKey", []any{harmonyKeyToDaemonCode(harmonyKey)}))
	return err
}

func (d *DaemonController) CombineKeys(ctx context.Context, keys ...string) error {
	args := make([]any, 0, len(keys))
	for _, k := range keys {
		if t := strings.TrimSpace(k); t != "" {
			args = append(args, harmonyKeyToDaemonCode(t))
		}
	}
	if len(args) == 0 {
		return nil
	}
	_, err := d.call(ctx, "callHypiumApi", d.driverParams("Driver.triggerCombineKeys", args))
	return err
}

func (d *DaemonController) InputText(ctx context.Context, focusX, focusY int, text string) error {
	clean := sanitizeHarmonyInputText(text)
	if clean == "" {
		return nil
	}
	_, err := d.call(ctx, "callHypiumApi", d.driverParams("Driver.inputText", []any{map[string]int{"x": focusX, "y": focusY}, clean}))
	return err
}

func (d *DaemonController) SetClipboard(ctx context.Context, text string) error {
	clean := sanitizeHarmonyInputText(text)
	if clean == "" {
		return nil
	}
	_, err := d.call(ctx, "callHypiumApi", d.driverParams("Driver.setClipboard", []any{clean}))
	return err
}

func (d *DaemonController) DumpLayoutJSON(ctx context.Context) ([]byte, error) {
	res, err := d.call(ctx, "Captures", map[string]any{
		"api": "captureLayout",
	})
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(res)
	if len(trimmed) == 0 {
		return nil, errors.New("harmony daemon returned empty layout")
	}
	// Some daemon builds wrap the layout JSON as a quoted JSON string; unwrap transparently.
	if trimmed[0] == '"' {
		var unwrapped string
		if uErr := json.Unmarshal(trimmed, &unwrapped); uErr == nil && strings.TrimSpace(unwrapped) != "" {
			return []byte(unwrapped), nil
		}
	}
	return trimmed, nil
}

func (d *DaemonController) Close() error {
	if !d.closedFlag.CompareAndSwap(false, true) {
		return nil
	}
	// Close the underlying TCP socket immediately without waiting on d.mu so any blocked RPC
	// unblocks promptly instead of stalling Close() for up to rpcTimeout (4s).
	if d.conn != nil {
		_ = d.conn.Close()
	}
	d.mu.Lock()
	d.closed = true
	d.conn = nil
	d.mu.Unlock()

	if d.ownsFport && d.client != nil && d.serial != "" && d.localSpec != "" && d.remoteSpec != "" {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = d.client.RemoveForwardPort(cleanCtx, d.serial, d.localSpec, d.remoteSpec)
		cancel()
	}
	return nil
}

// HybridController routes HarmonyOS input & UI dump calls to a persistent DaemonController when healthy,
// and transparently falls back to CLIController on transport error or unsupported ROMs.
type HybridController struct {
	cli *CLIController

	mu         sync.RWMutex
	daemon     *DaemonController
	lastFailAt time.Time
}

// NewHybridController constructs a HybridController backed by CLIController and an optional initial DaemonController.
func NewHybridController(cli *CLIController, daemon *DaemonController) *HybridController {
	return &HybridController{
		cli:    cli,
		daemon: daemon,
	}
}

func (h *HybridController) currentDaemon() *DaemonController {
	h.mu.RLock()
	d := h.daemon
	h.mu.RUnlock()
	return d
}

func (h *HybridController) dropDaemon(broken *DaemonController) {
	if broken == nil {
		return
	}
	h.mu.Lock()
	if h.daemon == broken {
		h.daemon = nil
		h.lastFailAt = time.Now()
	}
	h.mu.Unlock()
	_ = broken.Close()
}

// AttachDaemon replaces the active daemon controller cleanly.
func (h *HybridController) AttachDaemon(d *DaemonController) {
	h.mu.Lock()
	old := h.daemon
	h.daemon = d
	h.mu.Unlock()
	if old != nil && old != d {
		_ = old.Close()
	}
}

func (h *HybridController) Mode() string {
	if h.currentDaemon() != nil {
		return "daemon"
	}
	return "cli"
}

func (h *HybridController) SupportsRealtimeDrag() bool {
	return h.currentDaemon() != nil
}

// DaemonLocalAddr returns the forwarded loopback TCP address of the active uitest daemon if attached.
func (h *HybridController) DaemonLocalAddr() string {
	if d := h.currentDaemon(); d != nil {
		return d.LocalAddr()
	}
	return ""
}

func (h *HybridController) maybeReconnectDaemon(ctx context.Context) *DaemonController {
	h.mu.RLock()
	d := h.daemon
	lastFail := h.lastFailAt
	h.mu.RUnlock()
	if d != nil {
		return d
	}
	if lastFail.IsZero() || time.Since(lastFail) < defaultDaemonRetryBackoff || h.cli == nil || h.cli.client == nil {
		return nil
	}
	// Only attempt automatic reconnection for real host ExecRunner (avoid unexpected probes in unit tests).
	if _, isRealExec := h.cli.client.Runner().(*ExecRunner); !isRealExec {
		return nil
	}
	h.mu.Lock()
	if h.daemon != nil {
		d = h.daemon
		h.mu.Unlock()
		return d
	}
	if time.Since(h.lastFailAt) < defaultDaemonRetryBackoff {
		h.mu.Unlock()
		return nil
	}
	h.lastFailAt = time.Now()
	h.mu.Unlock()

	pCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	reconn, err := StartDaemonController(pCtx, h.cli.client, h.cli.serial, DaemonConfig{})
	if err != nil {
		return nil
	}
	h.AttachDaemon(reconn)
	return reconn
}

func (h *HybridController) runWithFallback(daemonFn func(*DaemonController) error, cliFn func() error) error {
	if d := h.currentDaemon(); d != nil {
		if err := daemonFn(d); err == nil {
			return nil
		}
		h.dropDaemon(d)
	}
	return cliFn()
}

func (h *HybridController) Tap(ctx context.Context, x, y int) error {
	if h.currentDaemon() == nil {
		_ = h.maybeReconnectDaemon(ctx)
	}
	return h.runWithFallback(
		func(d *DaemonController) error { return d.Tap(ctx, x, y) },
		func() error { return h.cli.Tap(ctx, x, y) },
	)
}

func (h *HybridController) DoubleTap(ctx context.Context, x, y int) error {
	return h.runWithFallback(
		func(d *DaemonController) error { return d.DoubleTap(ctx, x, y) },
		func() error { return h.cli.DoubleTap(ctx, x, y) },
	)
}

func (h *HybridController) LongPress(ctx context.Context, x, y int, durationMs int) error {
	return h.runWithFallback(
		func(d *DaemonController) error { return d.LongPress(ctx, x, y, durationMs) },
		func() error { return h.cli.LongPress(ctx, x, y, durationMs) },
	)
}

func (h *HybridController) TouchDown(ctx context.Context, pointerID, x, y int) error {
	if d := h.currentDaemon(); d != nil {
		if err := d.TouchDown(ctx, pointerID, x, y); err == nil {
			return nil
		}
		h.dropDaemon(d)
	}
	return nil
}

func (h *HybridController) TouchMove(ctx context.Context, pointerID, x, y int) error {
	if d := h.currentDaemon(); d != nil {
		if err := d.TouchMove(ctx, pointerID, x, y); err == nil {
			return nil
		}
		h.dropDaemon(d)
	}
	return nil
}

func (h *HybridController) TouchUp(ctx context.Context, pointerID, x, y int) error {
	if d := h.currentDaemon(); d != nil {
		if err := d.TouchUp(ctx, pointerID, x, y); err == nil {
			return nil
		}
		h.dropDaemon(d)
	}
	return nil
}

func (h *HybridController) Swipe(ctx context.Context, x1, y1, x2, y2, speedPxSec int) error {
	return h.runWithFallback(
		func(d *DaemonController) error { return d.Swipe(ctx, x1, y1, x2, y2, speedPxSec) },
		func() error { return h.cli.Swipe(ctx, x1, y1, x2, y2, speedPxSec) },
	)
}

func (h *HybridController) KeyEvent(ctx context.Context, harmonyKey string) error {
	return h.runWithFallback(
		func(d *DaemonController) error { return d.KeyEvent(ctx, harmonyKey) },
		func() error { return h.cli.KeyEvent(ctx, harmonyKey) },
	)
}

func (h *HybridController) CombineKeys(ctx context.Context, keys ...string) error {
	return h.runWithFallback(
		func(d *DaemonController) error { return d.CombineKeys(ctx, keys...) },
		func() error { return h.cli.CombineKeys(ctx, keys...) },
	)
}

func (h *HybridController) InputText(ctx context.Context, focusX, focusY int, text string) error {
	return h.runWithFallback(
		func(d *DaemonController) error { return d.InputText(ctx, focusX, focusY, text) },
		func() error { return h.cli.InputText(ctx, focusX, focusY, text) },
	)
}

func (h *HybridController) SetClipboard(ctx context.Context, text string) error {
	return h.runWithFallback(
		func(d *DaemonController) error { return d.SetClipboard(ctx, text) },
		func() error { return h.cli.SetClipboard(ctx, text) },
	)
}

func (h *HybridController) DumpLayoutJSON(ctx context.Context) ([]byte, error) {
	if d := h.currentDaemon(); d != nil {
		if data, err := d.DumpLayoutJSON(ctx); err == nil && len(data) > 0 {
			return data, nil
		}
		h.dropDaemon(d)
	}
	return h.cli.DumpLayoutJSON(ctx)
}

func (h *HybridController) Close() error {
	h.mu.Lock()
	d := h.daemon
	h.daemon = nil
	h.mu.Unlock()
	if d != nil {
		_ = d.Close()
	}
	if h.cli != nil {
		return h.cli.Close()
	}
	return nil
}

func sanitizeHarmonyInputText(text string) string {
	return strings.Map(func(r rune) rune {
		if r == 0 || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, strings.ToValidUTF8(text, ""))
}
