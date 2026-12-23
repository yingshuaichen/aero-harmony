package harmony

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yingshuaichen/aero-harmony/pkg/protocol"
)

const (
	DefaultScreenWidth    = 1260
	DefaultScreenHeight   = 2720
	DefaultCommandTimeout = 8 * time.Second
	DefaultCaptureTimeout = 6 * time.Second
)

var (
	// ErrHDCNotFound indicates no hdc binary is installed or discoverable on the host.
	ErrHDCNotFound = errors.New("harmony: hdc binary not found")

	udidPattern       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{1,127}$`)
	resolutionPattern  = regexp.MustCompile(`(\d{3,4})\s*[xX*]\s*(\d{3,4})`)
	batteryCapPattern  = regexp.MustCompile(`(?i)(?:capacity|level)\s*[:=]\s*(\d{1,3})`)
	batteryTempPattern = regexp.MustCompile(`(?i)temperature\s*[:=]\s*(-?\d+)`)
	semverPattern      = regexp.MustCompile(`\d+\.\d+(?:\.\d+)?`)
	oneshotCapSeq     atomic.Uint64
)

// Runner abstracts executing HarmonyOS `hdc` CLI commands and interactive streams for 100% unit-testable mocking.
type Runner interface {
	Run(ctx context.Context, args ...string) ([]byte, error)
	StartStream(ctx context.Context, args ...string) (io.ReadWriteCloser, error)
}

// ValidateUDID strictly validates a HarmonyOS target UDID / IP:port and prevents CLI option or shell injection.
func ValidateUDID(udid string) error {
	trimmed := strings.TrimSpace(udid)
	if trimmed == "" || udid != trimmed || strings.HasPrefix(trimmed, "-") || !udidPattern.MatchString(trimmed) {
		return fmt.Errorf("harmony: invalid device udid %q", udid)
	}
	return nil
}

// ResolveHDCBinary locates the HarmonyOS `hdc` binary across environment override, system PATH,
// macOS/Linux DevEco Studio SDK paths, and Windows Huawei SDK paths.
func ResolveHDCBinary() (string, error) {
	for _, envKey := range []string{"AERO_HARMONY_HDC_PATH", "AEROTEST_HDC_PATH", "HDC_PATH"} {
		if explicit := strings.TrimSpace(os.Getenv(envKey)); explicit != "" {
			if isExecutableFile(explicit) {
				return explicit, nil
			}
		}
	}

	if pathBin, err := exec.LookPath("hdc"); err == nil && strings.TrimSpace(pathBin) != "" {
		return pathBin, nil
	}

	candidates := candidateHDCGlobs(runtime.GOOS, userHomeDir(), os.Getenv("LOCALAPPDATA"), os.Getenv("ProgramFiles"))
	for _, pattern := range candidates {
		if strings.ContainsAny(pattern, "*?[]") {
			matches, err := filepath.Glob(pattern)
			if err != nil || len(matches) == 0 {
				continue
			}
			// Prefer lexicographically latest SDK version directory
			sort.Sort(sort.Reverse(sort.StringSlice(matches)))
			for _, m := range matches {
				if isExecutableFile(m) {
					return m, nil
				}
			}
			continue
		}
		if isExecutableFile(pattern) {
			return pattern, nil
		}
	}

	return "", ErrHDCNotFound
}

func candidateHDCGlobs(goos, homeDir, localAppData, programFiles string) []string {
	var patterns []string
	binName := "hdc"
	if goos == "windows" {
		binName = "hdc.exe"
	}

	switch goos {
	case "darwin":
		patterns = append(patterns,
			"/Applications/DevEco-Studio.app/Contents/sdk/default/openharmony/toolchains/hdc",
			"/Applications/DevEco-Studio.app/Contents/sdk/*/openharmony/toolchains/hdc",
			"/Applications/DevEco-Studio.app/Contents/sdk/*/hms/toolchains/hdc",
		)
		if homeDir != "" {
			patterns = append(patterns,
				filepath.Join(homeDir, "Library", "Huawei", "Sdk", "openharmony", "*", "toolchains", "hdc"),
				filepath.Join(homeDir, "Library", "Huawei", "Sdk", "*", "toolchains", "hdc"),
				filepath.Join(homeDir, "Library", "OpenHarmony", "Sdk", "*", "toolchains", "hdc"),
			)
		}
	case "windows":
		if localAppData != "" {
			patterns = append(patterns,
				filepath.Join(localAppData, "Huawei", "Sdk", "openharmony", "*", "toolchains", binName),
				filepath.Join(localAppData, "Huawei", "Sdk", "*", "toolchains", binName),
				filepath.Join(localAppData, "OpenHarmony", "Sdk", "*", "toolchains", binName),
			)
		}
		if programFiles != "" {
			patterns = append(patterns,
				filepath.Join(programFiles, "Huawei", "DevEco Studio", "sdk", "default", "openharmony", "toolchains", binName),
				filepath.Join(programFiles, "Huawei", "DevEco Studio", "sdk", "*", "openharmony", "toolchains", binName),
			)
		}
	default:
		if homeDir != "" {
			patterns = append(patterns,
				filepath.Join(homeDir, "Huawei", "Sdk", "openharmony", "*", "toolchains", binName),
				filepath.Join(homeDir, "Huawei", "Sdk", "*", "toolchains", binName),
				filepath.Join(homeDir, "OpenHarmony", "Sdk", "*", "toolchains", binName),
			)
		}
	}
	return patterns
}

func userHomeDir() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return h
}

func isExecutableFile(p string) bool {
	info, err := os.Stat(p)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return info.Mode()&0o111 != 0
}

// ExecRunner is the default production Runner backed by `os/exec` and `ResolveHDCBinary`.
type ExecRunner struct {
	ExplicitBinary string
}

func (r *ExecRunner) binary() (string, error) {
	if explicit := strings.TrimSpace(r.ExplicitBinary); explicit != "" {
		if isExecutableFile(explicit) {
			return explicit, nil
		}
		return "", fmt.Errorf("%w: %s", ErrHDCNotFound, explicit)
	}
	return ResolveHDCBinary()
}

// Run executes `hdc <args...>` and returns combined stdout/stderr output.
func (r *ExecRunner) Run(ctx context.Context, args ...string) ([]byte, error) {
	bin, err := r.binary()
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		return out, fmt.Errorf("hdc %s: %w (%s)", strings.Join(args, " "), runErr, summarizeOutput(out))
	}
	return out, nil
}

// StartStream launches a long-lived `hdc <args...>` subprocess (e.g. `hilog` or interactive `shell`)
// and exposes bidirectional stdin/stdout+stderr via an io.ReadWriteCloser.
func (r *ExecRunner) StartStream(ctx context.Context, args ...string) (io.ReadWriteCloser, error) {
	bin, err := r.binary()
	if err != nil {
		return nil, err
	}

	streamCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(streamCtx, bin, args...)

	stdinW, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("hdc stream stdin pipe: %w", err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = stdinW.Close()
		cancel()
		return nil, fmt.Errorf("hdc stream stdout pipe: %w", err)
	}
	cmd.Stdout = outW
	cmd.Stderr = outW

	if err := cmd.Start(); err != nil {
		_ = stdinW.Close()
		_ = outR.Close()
		_ = outW.Close()
		cancel()
		return nil, fmt.Errorf("hdc stream start %s: %w", strings.Join(args, " "), err)
	}
	// Close parent's write end so outR receives EOF promptly when child exits.
	_ = outW.Close()

	ps := &procStream{
		cancel: cancel,
		cmd:    cmd,
		stdin:  stdinW,
		stdout: outR,
		doneCh: make(chan struct{}),
	}
	go func() {
		defer close(ps.doneCh)
		_ = cmd.Wait()
		_ = outR.Close()
	}()
	return ps, nil
}

type procStream struct {
	cancel    context.CancelFunc
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    *os.File
	doneCh    chan struct{}
	closeOnce sync.Once
}

func (p *procStream) Read(b []byte) (int, error) {
	return p.stdout.Read(b)
}

func (p *procStream) Write(b []byte) (int, error) {
	return p.stdin.Write(b)
}

func (p *procStream) Close() error {
	p.closeOnce.Do(func() {
		p.cancel()
		_ = p.stdin.Close()
		_ = p.stdout.Close()
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		<-p.doneCh
	})
	return nil
}

// TargetRecord represents a single online target parsed from `hdc list targets -v`.
type TargetRecord struct {
	UDID           string
	ConnectionType string
}

// ParseListTargets parses `hdc list targets -v` output, ignoring `[Empty]` and offline entries.
func ParseListTargets(raw string) []TargetRecord {
	var targets []TargetRecord
	seen := make(map[string]bool)

	for _, rawLine := range strings.Split(raw, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.EqualFold(line, "[Empty]") || strings.Contains(strings.ToLower(line), "empty") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		udid := strings.TrimSpace(fields[0])
		if ValidateUDID(udid) != nil {
			continue
		}

		// Standard `hdc list targets -v` columns: <udid> <USB|TCP|WLAN> <Connected|Offline> <host> <type>
		connType := protocol.ConnectionUSB
		if strings.Contains(udid, ":") {
			connType = protocol.ConnectionWiFi
		}
		if len(fields) >= 2 {
			transport := strings.ToUpper(strings.TrimSpace(fields[1]))
			switch transport {
			case "TCP", "WLAN", "WIFI", "NETWORK":
				connType = protocol.ConnectionWiFi
			case "USB":
				connType = protocol.ConnectionUSB
			}
		}
		if len(fields) >= 3 {
			state := strings.ToLower(strings.TrimSpace(fields[2]))
			if state != "connected" && state != "device" && state != "online" {
				continue
			}
		}

		if seen[udid] {
			continue
		}
		seen[udid] = true
		targets = append(targets, TargetRecord{
			UDID:           udid,
			ConnectionType: connType,
		})
	}
	return targets
}

// Client manages HarmonyOS NEXT device discovery, metadata inspection, screen capture, `.hap` apps, and `uitest` UI dumps.
type Client struct {
	runner         Runner
	commandTimeout time.Duration
}

// NewClient constructs a HarmonyOS Client using an optional explicit `hdc` binary path.
func NewClient(explicitBinary string) *Client {
	return &Client{
		runner:         &ExecRunner{ExplicitBinary: strings.TrimSpace(explicitBinary)},
		commandTimeout: DefaultCommandTimeout,
	}
}

// NewClientWithRunner constructs a HarmonyOS Client backed by a custom Runner (for unit testing).
func NewClientWithRunner(runner Runner) *Client {
	if runner == nil {
		runner = &ExecRunner{}
	}
	return &Client{
		runner:         runner,
		commandTimeout: DefaultCommandTimeout,
	}
}

// Runner returns the underlying Runner instance.
func (c *Client) Runner() Runner {
	return c.runner
}

func (c *Client) runTimeout(ctx context.Context, timeout time.Duration, args ...string) ([]byte, error) {
	if timeout <= 0 {
		timeout = c.commandTimeout
	}
	rCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return c.runner.Run(rCtx, args...)
}

// DiscoverDevices enumerates connected HarmonyOS NEXT devices via `hdc list targets -v` and inspects their metadata.
// When `hdc` is not installed on the host, DiscoverDevices returns `nil, nil` silently.
func (c *Client) DiscoverDevices(ctx context.Context) ([]protocol.DeviceSnapshot, error) {
	out, err := c.runTimeout(ctx, 4*time.Second, "list", "targets", "-v")
	if err != nil {
		if errors.Is(err, ErrHDCNotFound) {
			return nil, nil
		}
		return nil, err
	}

	targets := ParseListTargets(string(out))
	if len(targets) == 0 {
		return nil, nil
	}

	snaps := make([]protocol.DeviceSnapshot, 0, len(targets))
	for _, tgt := range targets {
		if ctx.Err() != nil {
			return snaps, ctx.Err()
		}
		snap, inspErr := c.InspectDevice(ctx, tgt.UDID, tgt.ConnectionType)
		if inspErr != nil {
			continue
		}
		snaps = append(snaps, snap)
	}
	return snaps, nil
}

// InspectDevice queries `param get` and `hidumper` on `udid` to build a normalized HarmonyOS DeviceSnapshot.
func (c *Client) InspectDevice(ctx context.Context, udid string, connType string) (protocol.DeviceSnapshot, error) {
	if err := ValidateUDID(udid); err != nil {
		return protocol.DeviceSnapshot{}, err
	}

	paramOut, err := c.runTimeout(ctx, c.commandTimeout, "-t", udid, "shell", "param get")
	if err != nil {
		return protocol.DeviceSnapshot{}, fmt.Errorf("harmony inspect %s param get: %w", udid, err)
	}
	props := ParseHarmonyParams(string(paramOut))

	brand := firstNonEmpty(props["const.product.brand"], props["const.product.manufacturer"], "HUAWEI")
	model := firstNonEmpty(props["const.product.model"], props["const.product.name"], "HarmonyOS Device")
	osVersion := FormatHarmonyOSVersion(props, brand)

	sdkInt := 12
	if apiRaw := strings.TrimSpace(props["const.ohos.apiversion"]); apiRaw != "" {
		if parsed, pErr := strconv.Atoi(apiRaw); pErr == nil && parsed > 0 {
			sdkInt = parsed
		}
	}

	abi := "arm64-v8a"
	if abiList := strings.TrimSpace(props["const.product.cpu.abilist"]); abiList != "" {
		parts := strings.Split(abiList, ",")
		if first := strings.TrimSpace(parts[0]); first != "" {
			abi = first
		}
	}

	width, height := DefaultScreenWidth, DefaultScreenHeight
	if dispOut, dErr := c.runTimeout(ctx, 3*time.Second, "-t", udid, "shell", "hidumper -s RenderService -a screen"); dErr == nil {
		if w, h, ok := ParseHarmonyResolution(string(dispOut)); ok {
			width, height = w, h
		}
	}

	battery := 100
	var batteryTempC float64
	if bat, tempC, bErr := c.ReadBatteryInfo(ctx, udid); bErr == nil {
		battery = bat
		batteryTempC = tempC
	}

	if connType == "" {
		if strings.Contains(udid, ":") {
			connType = protocol.ConnectionWiFi
		} else {
			connType = protocol.ConnectionUSB
		}
	}

	return protocol.DeviceSnapshot{
		Serial:         udid,
		WorkspaceID:    protocol.DefaultWorkspaceID,
		Platform:       protocol.PlatformHarmonyOS,
		ConnectionType: connType,
		Brand:          brand,
		Model:          model,
		AndroidVersion: osVersion,
		OSVersion:      osVersion,
		SDKInt:         sdkInt,
		ABI:            abi,
		Width:          width,
		Height:         height,
		Battery:        battery,
		BatteryTempC:   batteryTempC,
		State:          protocol.DeviceStateIdle,
		LastOnlineAt:   time.Now().UnixMilli(),
	}, nil
}

// ReadBattery queries `hidumper -s 3302` on `udid` and extracts battery capacity percentage (defaulting to 100 if unavailable).
func (c *Client) ReadBattery(ctx context.Context, udid string) (int, error) {
	lvl, _, err := c.ReadBatteryInfo(ctx, udid)
	return lvl, err
}

// ReadBatteryInfo queries `hidumper -s 3302` on `udid` and extracts both battery percentage (0..100)
// and battery temperature in Celsius (`temperature: 325` -> `32.5 °C`, or `32` -> `32.0 °C`).
func (c *Client) ReadBatteryInfo(ctx context.Context, udid string) (int, float64, error) {
	if err := ValidateUDID(udid); err != nil {
		return 0, 0, err
	}
	out, err := c.runTimeout(ctx, 3*time.Second, "-t", udid, "shell", "hidumper -s 3302")
	if err != nil {
		return 100, 0, err
	}
	if lvl, tempC, ok := ParseHarmonyBatteryInfo(string(out)); ok {
		return lvl, tempC, nil
	}
	return 100, 0, nil
}

// ClearHilog clears the HarmonyOS device hilog ring buffer via `hdc -t <udid> shell hilog -r`.
func (c *Client) ClearHilog(ctx context.Context, udid string) error {
	if err := ValidateUDID(udid); err != nil {
		return err
	}
	out, err := c.runTimeout(ctx, 5*time.Second, "-t", udid, "shell", "hilog -r")
	if err != nil {
		return fmt.Errorf("harmony hilog -r on %s: %w (%s)", udid, err, summarizeOutput(out))
	}
	return nil
}

// DumpHilog reads a bounded non-blocking snapshot of recent HarmonyOS device logs via `hdc -t <udid> shell hilog -x`.
func (c *Client) DumpHilog(ctx context.Context, udid string, maxLines int) ([]string, error) {
	if err := ValidateUDID(udid); err != nil {
		return nil, err
	}
	if maxLines <= 0 {
		maxLines = 200
	}
	out, err := c.runTimeout(ctx, 6*time.Second, "-t", udid, "shell", "hilog -x")
	if err != nil && len(out) == 0 {
		return nil, fmt.Errorf("harmony hilog -x on %s: %w", udid, err)
	}
	var lines []string
	for _, rawLine := range strings.Split(string(out), "\n") {
		trimmed := strings.TrimRight(rawLine, "\r")
		if strings.TrimSpace(trimmed) == "" {
			continue
		}
		lines = append(lines, trimmed)
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return lines, nil
}

// OpenHilogStream opens a live `hdc -t <udid> shell hilog` stream, translating validated `<tag>:<priority>` filter tokens safely.
func (c *Client) OpenHilogStream(ctx context.Context, udid string, filterSpec string) (io.ReadWriteCloser, error) {
	if err := ValidateUDID(udid); err != nil {
		return nil, err
	}
	tokens, err := protocol.ValidateLogcatFilterSpec(filterSpec)
	if err != nil {
		return nil, err
	}
	cmd := buildHilogShellCmd(tokens)
	return c.runner.StartStream(ctx, "-t", udid, "shell", cmd)
}

func buildHilogShellCmd(tokens []string) string {
	if len(tokens) == 0 {
		return "hilog"
	}
	var tags []string
	var level string
	for _, tok := range tokens {
		parts := strings.SplitN(tok, ":", 2)
		if len(parts) != 2 {
			continue
		}
		tag, prio := parts[0], strings.ToUpper(parts[1])
		if prio == "S" {
			continue
		}
		if tag != "*" && tag != "" && !strings.ContainsAny(tag, "*.") {
			tags = append(tags, tag)
		}
		switch prio {
		case "D", "I", "W", "E", "F":
			level = prio
		case "V":
			level = "D"
		}
	}
	cmd := "hilog"
	if len(tags) > 0 {
		cmd += " -T " + shellSingleQuote(strings.Join(tags, ","))
	}
	if level != "" {
		cmd += " -L " + level
	}
	return cmd
}

// OpenShellStream opens an interactive `hdc -t <udid> shell` stream.
func (c *Client) OpenShellStream(ctx context.Context, udid string) (io.ReadWriteCloser, error) {
	if err := ValidateUDID(udid); err != nil {
		return nil, err
	}
	return c.runner.StartStream(ctx, "-t", udid, "shell")
}

// ShellCommand runs a one-shot shell command on a HarmonyOS device and returns its stdout output.
func (c *Client) ShellCommand(ctx context.Context, udid string, command string) (string, error) {
	if err := ValidateUDID(udid); err != nil {
		return "", err
	}
	cmd := strings.TrimSpace(command)
	if cmd == "" {
		return "", errors.New("harmony: shell command must not be empty")
	}
	out, err := c.runTimeout(ctx, c.commandTimeout, "-t", udid, "shell", cmd)
	if err != nil {
		return "", fmt.Errorf("harmony: shell %q on %s: %w (%s)", cmd, udid, err, summarizeOutput(out))
	}
	return string(out), nil
}

var safeHDCPortSpecPattern = regexp.MustCompile(`^(?:tcp:[1-9][0-9]{0,4}|localabstract:[A-Za-z0-9_.:-]{1,128})$`)

func validateHDCPortSpec(spec string) error {
	s := strings.TrimSpace(spec)
	if !safeHDCPortSpecPattern.MatchString(s) {
		return fmt.Errorf("harmony: invalid hdc port forward spec %q", spec)
	}
	return nil
}

// ForwardPort establishes a host-to-device hdc port forward (`hdc -t <udid> fport <localSpec> <remoteSpec>`).
func (c *Client) ForwardPort(ctx context.Context, udid, localSpec, remoteSpec string) error {
	if err := ValidateUDID(udid); err != nil {
		return err
	}
	if err := validateHDCPortSpec(localSpec); err != nil {
		return err
	}
	if err := validateHDCPortSpec(remoteSpec); err != nil {
		return err
	}
	out, err := c.runTimeout(ctx, c.commandTimeout, "-t", udid, "fport", strings.TrimSpace(localSpec), strings.TrimSpace(remoteSpec))
	if err != nil {
		return fmt.Errorf("harmony: fport %s -> %s on %s: %w (%s)", localSpec, remoteSpec, udid, err, summarizeOutput(out))
	}
	return nil
}

// RemoveForwardPort removes a previously established hdc port forward (`hdc -t <udid> fport rm <localSpec> <remoteSpec>`).
func (c *Client) RemoveForwardPort(ctx context.Context, udid, localSpec, remoteSpec string) error {
	if err := ValidateUDID(udid); err != nil {
		return err
	}
	if err := validateHDCPortSpec(localSpec); err != nil {
		return err
	}
	if err := validateHDCPortSpec(remoteSpec); err != nil {
		return err
	}
	_, err := c.runTimeout(ctx, c.commandTimeout, "-t", udid, "fport", "rm", strings.TrimSpace(localSpec), strings.TrimSpace(remoteSpec))
	return err
}

// ReversePort establishes a device-to-host hdc reverse port forward (`hdc -t <udid> rport <remoteSpec> <localSpec>`),
// enabling MITM HTTP/HTTPS proxy & weak-network interception on HarmonyOS devices over USB.
func (c *Client) ReversePort(ctx context.Context, udid, remoteSpec, localSpec string) error {
	if err := ValidateUDID(udid); err != nil {
		return err
	}
	if err := validateHDCPortSpec(remoteSpec); err != nil {
		return err
	}
	if err := validateHDCPortSpec(localSpec); err != nil {
		return err
	}
	out, err := c.runTimeout(ctx, c.commandTimeout, "-t", udid, "rport", strings.TrimSpace(remoteSpec), strings.TrimSpace(localSpec))
	if err != nil {
		return fmt.Errorf("harmony: rport %s -> %s on %s: %w (%s)", remoteSpec, localSpec, udid, err, summarizeOutput(out))
	}
	return nil
}

// RemoveReversePort removes a previously established hdc reverse port forward (`hdc -t <udid> rport rm <remoteSpec> <localSpec>`).
func (c *Client) RemoveReversePort(ctx context.Context, udid, remoteSpec, localSpec string) error {
	if err := ValidateUDID(udid); err != nil {
		return err
	}
	if err := validateHDCPortSpec(remoteSpec); err != nil {
		return err
	}
	if err := validateHDCPortSpec(localSpec); err != nil {
		return err
	}
	_, err := c.runTimeout(ctx, c.commandTimeout, "-t", udid, "rport", "rm", strings.TrimSpace(remoteSpec), strings.TrimSpace(localSpec))
	return err
}

// RestartHDCServer restarts a wedged host `hdc` daemon via `hdc kill -r`.
func (c *Client) RestartHDCServer(ctx context.Context) error {
	out, err := c.runTimeout(ctx, 6*time.Second, "kill", "-r")
	if err != nil {
		return fmt.Errorf("harmony: hdc kill -r failed: %w (%s)", err, summarizeOutput(out))
	}
	return nil
}

var ipv4AddrPattern = regexp.MustCompile(`\b(?:inet(?:\s+addr:)?\s*)((?:25[0-5]|2[0-4]\d|1?\d?\d)(?:\.(?:25[0-5]|2[0-4]\d|1?\d?\d)){3})\b`)

// ParseHarmonyWLANIP extracts the first non-loopback IPv4 address from `ip addr show wlan0` or `ifconfig wlan0` output.
func ParseHarmonyWLANIP(raw string) (string, bool) {
	matches := ipv4AddrPattern.FindAllStringSubmatch(raw, -1)
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		ip := strings.TrimSpace(m[1])
		if ip == "" || strings.HasPrefix(ip, "127.") || ip == "0.0.0.0" {
			continue
		}
		return ip, true
	}
	return "", false
}

// EnableWirelessHDC switches a USB-connected HarmonyOS device into TCP/IP wireless HDC mode (`tmode port <port>` + `tconn <ip>:<port>`).
func (c *Client) EnableWirelessHDC(ctx context.Context, udid string, port int) (string, error) {
	if err := ValidateUDID(udid); err != nil {
		return "", err
	}
	if port <= 0 {
		port = 5555
	}
	if port < 1024 || port > 65535 {
		return "", fmt.Errorf("harmony wireless hdc: invalid port %d (must be 1024..65535)", port)
	}
	ipOut, err := c.runTimeout(ctx, 4*time.Second, "-t", udid, "shell", "ip addr show wlan0 2>/dev/null || ip addr show wlan1 2>/dev/null || ifconfig wlan0 2>/dev/null || ifconfig eth0 2>/dev/null")
	if err != nil && len(ipOut) == 0 {
		return "", fmt.Errorf("harmony wireless hdc: query Wi-Fi IP on %s: %w", udid, err)
	}
	ip, ok := ParseHarmonyWLANIP(string(ipOut))
	if !ok {
		return "", fmt.Errorf("harmony wireless hdc: unable to detect Wi-Fi IPv4 address on %s (ensure Wi-Fi is connected)", udid)
	}
	if out, tErr := c.runTimeout(ctx, 5*time.Second, "-t", udid, "tmode", "port", strconv.Itoa(port)); tErr != nil {
		return "", fmt.Errorf("harmony wireless hdc: tmode port %d on %s: %w (%s)", port, udid, tErr, summarizeOutput(out))
	}
	endpoint := fmt.Sprintf("%s:%d", ip, port)
	var lastErr error
	var lastOut []byte
	for attempt := 0; attempt < 3; attempt++ {
		if attempt == 0 {
			// Give hdcd a brief moment to switch to TCP listening mode on physical devices.
			if _, isExec := c.runner.(*ExecRunner); isExec {
				select {
				case <-ctx.Done():
					return "", ctx.Err()
				case <-time.After(1200 * time.Millisecond):
				}
			}
		} else {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(time.Duration(attempt) * 800 * time.Millisecond):
			}
		}
		out, cErr := c.runTimeout(ctx, 6*time.Second, "tconn", endpoint)
		if cErr == nil && !strings.Contains(strings.ToLower(string(out)), "fail") {
			return endpoint, nil
		}
		lastOut = out
		if cErr != nil {
			lastErr = cErr
		} else {
			lastErr = fmt.Errorf("tconn failed: %s", summarizeOutput(out))
		}
	}
	return "", fmt.Errorf("harmony wireless hdc: tconn %s: %w (%s)", endpoint, lastErr, summarizeOutput(lastOut))
}

func hasPathTraversalSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// PullFileLimited pulls a file from a HarmonyOS device via `hdc file recv` (with streaming bounded `shell cat` fallback),
// enforcing `maxBytes` to protect memory when serving file downloads.
func (c *Client) PullFileLimited(ctx context.Context, udid, remotePath string, maxBytes int64) ([]byte, error) {
	if err := ValidateUDID(udid); err != nil {
		return nil, err
	}
	cleanPath := strings.TrimSpace(remotePath)
	if cleanPath == "" || !strings.HasPrefix(cleanPath, "/") || hasPathTraversalSegment(cleanPath) || strings.ContainsAny(cleanPath, "\x00\r\n") {
		return nil, fmt.Errorf("harmony pull file: invalid remote path %q", remotePath)
	}
	if maxBytes <= 0 {
		maxBytes = 20 << 20 // 20 MiB default
	}

	// Best-effort preflight file size check so oversized files fail fast before USB transfer.
	if statOut, sErr := c.runTimeout(ctx, 4*time.Second, "-t", udid, "shell", "stat -c %s "+shellSingleQuote(cleanPath)); sErr == nil {
		if sz, pErr := strconv.ParseInt(strings.TrimSpace(string(statOut)), 10, 64); pErr == nil && sz > maxBytes {
			return nil, fmt.Errorf("harmony pull file %q: size %d bytes exceeds limit of %d bytes", cleanPath, sz, maxBytes)
		}
	}

	tmpFile, err := os.CreateTemp("", "aero-harmony-pull-*")
	if err == nil {
		localPath := tmpFile.Name()
		_ = tmpFile.Close()
		defer os.Remove(localPath)

		if _, recvErr := c.runTimeout(ctx, 30*time.Second, "-t", udid, "file", "recv", cleanPath, localPath); recvErr == nil {
			info, stErr := os.Stat(localPath)
			if stErr == nil {
				if info.Size() > maxBytes {
					return nil, fmt.Errorf("harmony pull file %q: size %d bytes exceeds limit of %d bytes", cleanPath, info.Size(), maxBytes)
				}
				data, readErr := os.ReadFile(localPath)
				if readErr == nil {
					return data, nil
				}
			}
		}
	}

	// Stream cat fallback with io.LimitReader to prevent unbounded memory growth on oversized files.
	sCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if stream, sErr := c.runner.StartStream(sCtx, "-t", udid, "shell", "cat "+shellSingleQuote(cleanPath)); sErr == nil && stream != nil {
		defer stream.Close()
		data, rErr := io.ReadAll(io.LimitReader(stream, maxBytes+1))
		if rErr == nil {
			if int64(len(data)) > maxBytes {
				return nil, fmt.Errorf("harmony pull file %q: size exceeds limit of %d bytes", cleanPath, maxBytes)
			}
			return data, nil
		}
	}

	catOut, catErr := c.runTimeout(ctx, 20*time.Second, "-t", udid, "shell", "cat "+shellSingleQuote(cleanPath))
	if catErr != nil {
		return nil, fmt.Errorf("harmony pull file %q on %s: %w", cleanPath, udid, catErr)
	}
	if int64(len(catOut)) > maxBytes {
		return nil, fmt.Errorf("harmony pull file %q: size %d bytes exceeds limit of %d bytes", cleanPath, len(catOut), maxBytes)
	}
	return catOut, nil
}

// ExecShellAction runs a bounded shell command (such as `uitest uiInput ...`) on `udid`.
func (c *Client) ExecShellAction(ctx context.Context, udid string, shellCmd string) error {
	if err := ValidateUDID(udid); err != nil {
		return err
	}
	out, err := c.runTimeout(ctx, c.commandTimeout, "-t", udid, "shell", shellCmd)
	if err != nil {
		return fmt.Errorf("harmony shell %q on %s: %w (%s)", shellCmd, udid, err, summarizeOutput(out))
	}
	return nil
}

// ParseHarmonyParams parses `param get` key-value lines (`key = value` or `key: value`).
func ParseHarmonyParams(raw string) map[string]string {
	props := make(map[string]string)
	for _, rawLine := range strings.Split(raw, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		sepIdx := strings.IndexByte(line, '=')
		if sepIdx <= 0 {
			sepIdx = strings.IndexByte(line, ':')
		}
		if sepIdx <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:sepIdx])
		v := strings.TrimSpace(line[sepIdx+1:])
		if k != "" && v != "" {
			props[k] = v
		}
	}
	return props
}

// FormatHarmonyOSVersion formats a clean, user-friendly OSVersion display label from `param get` properties.
func FormatHarmonyOSVersion(props map[string]string, brand string) string {
	swVer := strings.TrimSpace(props["const.product.software.version"])
	fullName := strings.TrimSpace(props["const.ohos.fullname"])

	lowerSW := strings.ToLower(swVer)
	if strings.Contains(lowerSW, "harmonyos") {
		return swVer
	}
	if strings.Contains(strings.ToLower(fullName), "openharmony") {
		ver := semverPattern.FindString(fullName)
		if strings.EqualFold(strings.TrimSpace(brand), "HUAWEI") {
			if ver != "" && (strings.HasPrefix(ver, "5.") || strings.HasPrefix(ver, "6.")) {
				return "HarmonyOS NEXT " + ver
			}
			if swMatch := semverPattern.FindString(swVer); swMatch != "" {
				return "HarmonyOS NEXT " + swMatch
			}
		}
		if ver != "" {
			return "OpenHarmony " + ver
		}
		return strings.ReplaceAll(fullName, "-", " ")
	}
	if swMatch := semverPattern.FindString(swVer); swMatch != "" {
		return "HarmonyOS NEXT " + swMatch
	}
	if fullName != "" {
		return fullName
	}
	return "HarmonyOS NEXT 5.0"
}

// ParseHarmonyResolution extracts physical width x height from `hidumper -s RenderService -a screen` output.
func ParseHarmonyResolution(raw string) (int, int, bool) {
	// Prefer explicit physical / active resolution lines before generic WxH fallback
	for _, line := range strings.Split(raw, "\n") {
		lower := strings.ToLower(line)
		if strings.Contains(lower, "physical") || strings.Contains(lower, "resolution") || strings.Contains(lower, "activemode") {
			if w, h, ok := matchResPair(line); ok {
				return w, h, true
			}
		}
	}
	return matchResPair(raw)
}

func matchResPair(s string) (int, int, bool) {
	m := resolutionPattern.FindStringSubmatch(s)
	if len(m) != 3 {
		return 0, 0, false
	}
	w, err1 := strconv.Atoi(m[1])
	h, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil || w < 120 || h < 120 {
		return 0, 0, false
	}
	return w, h, true
}

// ParseHarmonyBattery extracts battery capacity 0..100 from `hidumper -s 3302` output.
func ParseHarmonyBattery(raw string) (int, bool) {
	m := batteryCapPattern.FindStringSubmatch(raw)
	if len(m) != 2 {
		return 0, false
	}
	val, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, false
	}
	if val < 0 {
		val = 0
	} else if val > 100 {
		val = 100
	}
	return val, true
}

// ParseHarmonyBatteryInfo extracts battery capacity (0..100) and temperature in Celsius
// (`temperature: 325` -> `32.5 °C`, or `< 100` -> direct `°C`) from `hidumper -s 3302` output.
func ParseHarmonyBatteryInfo(raw string) (level int, tempC float64, ok bool) {
	lvl, hasCap := ParseHarmonyBattery(raw)
	if !hasCap {
		lvl = 100
	}

	var hasTemp bool
	if tm := batteryTempPattern.FindStringSubmatch(raw); len(tm) == 2 {
		if rawTemp, err := strconv.Atoi(tm[1]); err == nil {
			absVal := rawTemp
			if absVal < 0 {
				absVal = -absVal
			}
			switch {
			case absVal >= 1000:
				tempC = float64(rawTemp) / 1000.0
			case absVal >= 100:
				tempC = float64(rawTemp) / 10.0
			default:
				tempC = float64(rawTemp)
			}
			tempC = float64(int(tempC*100+0.5)) / 100.0
			if rawTemp < 0 {
				tempC = -float64(int((-tempC)*100+0.5)) / 100.0
			}
			hasTemp = true
		}
	}

	return lvl, tempC, hasCap || hasTemp
}

// CaptureOptions controls optional downscaling and JPEG compression quality for HarmonyOS screen frames.
type CaptureOptions struct {
	MaxSize     int // Longest edge limit in pixels (e.g. 544 / 720 / 1080); <= 0 keeps original size.
	JPEGQuality int // JPEG quality 40..95; <= 0 selects a balanced default derived from MaxSize.
}

// CaptureScreenJPEG captures a screen frame on `udid` using `snapshot_display` (with `uitest screenCap` fallback)
// and pulls it binary-safely via `hdc file recv` (with `shell cat` SOI..EOI fallback), returning validated JPEG bytes.
// When `slotID` is empty (one-shot screenshot), a unique remote temp filename is generated and automatically removed.
func (c *Client) CaptureScreenJPEG(ctx context.Context, udid string, slotID string) ([]byte, error) {
	return c.CaptureScreenJPEGWithOptions(ctx, udid, slotID, CaptureOptions{})
}

// CaptureScreenJPEGWithOptions captures a screen frame and applies optional resolution downscaling and JPEG quality tuning.
func (c *Client) CaptureScreenJPEGWithOptions(ctx context.Context, udid string, slotID string, opts CaptureOptions) ([]byte, error) {
	if err := ValidateUDID(udid); err != nil {
		return nil, err
	}
	safeSlot := sanitizeFileToken(slotID)
	oneShot := safeSlot == ""
	if oneShot {
		safeSlot = fmt.Sprintf("oneshot_%d_%d", time.Now().UnixNano(), oneshotCapSeq.Add(1))
	}
	remotePath := fmt.Sprintf("/data/local/tmp/aerotest_cap_%s.jpeg", safeSlot)
	if oneShot {
		defer func() {
			cleanCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, _ = c.runTimeout(cleanCtx, 2*time.Second, "-t", udid, "shell", "rm -f "+remotePath)
			cancel()
		}()
	}

	capCmd := fmt.Sprintf("snapshot_display -f %s", remotePath)
	out, err := c.runTimeout(ctx, DefaultCaptureTimeout, "-t", udid, "shell", capCmd)
	if err != nil || looksLikeHarmonyCaptureFailure(out) {
		fbCmd := fmt.Sprintf("uitest screenCap -p %s", remotePath)
		fbOut, fbErr := c.runTimeout(ctx, DefaultCaptureTimeout, "-t", udid, "shell", fbCmd)
		if fbErr != nil {
			return nil, fmt.Errorf("harmony screen capture failed on %s (snapshot_display: %v; uitest: %w: %s)", udid, err, fbErr, summarizeOutput(fbOut))
		}
	}

	rawBytes, recvErr := c.pullRemoteBinaryFile(ctx, udid, remotePath)
	if recvErr != nil {
		return nil, fmt.Errorf("harmony read screen capture %s on %s: %w", remotePath, udid, recvErr)
	}

	jpegBytes, err := normalizeToJPEGBytes(rawBytes)
	if err != nil {
		return nil, err
	}
	if opts.MaxSize > 0 || opts.JPEGQuality > 0 {
		if resized, rErr := OptimizeJPEGFrame(jpegBytes, opts); rErr == nil && len(resized) > 0 {
			return resized, nil
		}
	}
	return jpegBytes, nil
}

// OptimizeJPEGFrame downscales a JPEG image so its shorter edge does not exceed opts.MaxSize (standard 540p/720p/1080p
// semantics while preserving aspect ratio on tall 20:9 phones and unfolded foldables) and re-encodes with target quality.
// When no scaling or recompression is needed, it returns the original bytes unchanged.
func OptimizeJPEGFrame(jpegBytes []byte, opts CaptureOptions) ([]byte, error) {
	if len(jpegBytes) < 4 || (opts.MaxSize <= 0 && opts.JPEGQuality <= 0) {
		return jpegBytes, nil
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(jpegBytes))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return jpegBytes, err
	}
	shorter := cfg.Width
	if cfg.Height < shorter {
		shorter = cfg.Height
	}
	needScale := opts.MaxSize > 0 && shorter > opts.MaxSize
	if !needScale && opts.JPEGQuality <= 0 {
		return jpegBytes, nil
	}

	img, err := jpeg.Decode(bytes.NewReader(jpegBytes))
	if err != nil {
		return jpegBytes, err
	}
	if needScale {
		img = downscaleImageBilinear(img, opts.MaxSize)
	}
	q := opts.JPEGQuality
	if q <= 0 {
		switch {
		case opts.MaxSize > 0 && opts.MaxSize <= 560:
			q = 68
		case opts.MaxSize > 0 && opts.MaxSize <= 760:
			q = 76
		default:
			q = 82
		}
	}
	if q < 40 {
		q = 40
	} else if q > 95 {
		q = 95
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: q}); err != nil {
		return jpegBytes, err
	}
	return buf.Bytes(), nil
}

func downscaleImageBilinear(src image.Image, maxShortEdge int) image.Image {
	b := src.Bounds()
	srcW := b.Dx()
	srcH := b.Dy()
	if srcW <= 0 || srcH <= 0 || maxShortEdge <= 0 {
		return src
	}
	shorter := srcW
	if srcH < shorter {
		shorter = srcH
	}
	if shorter <= maxShortEdge {
		return src
	}
	scale := float64(maxShortEdge) / float64(shorter)
	dstW := int(float64(srcW)*scale + 0.5)
	dstH := int(float64(srcH)*scale + 0.5)
	// Round even for clean encoder/canvas alignment while staying >= 2.
	if dstW > 2 && dstW%2 == 1 {
		dstW--
	}
	if dstH > 2 && dstH%2 == 1 {
		dstH--
	}
	if dstW < 2 {
		dstW = 2
	}
	if dstH < 2 {
		dstH = 2
	}

	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	xRatio := float64(srcW-1) / float64(max(1, dstW-1))
	yRatio := float64(srcH-1) / float64(max(1, dstH-1))

	for y := 0; y < dstH; y++ {
		sy := yRatio * float64(y)
		y0 := int(sy)
		y1 := y0 + 1
		if y1 >= srcH {
			y1 = srcH - 1
		}
		wy := sy - float64(y0)
		wy0 := 1.0 - wy

		for x := 0; x < dstW; x++ {
			sx := xRatio * float64(x)
			x0 := int(sx)
			x1 := x0 + 1
			if x1 >= srcW {
				x1 = srcW - 1
			}
			wx := sx - float64(x0)
			wx0 := 1.0 - wx

			r00, g00, b00, _ := src.At(b.Min.X+x0, b.Min.Y+y0).RGBA()
			r10, g10, b10, _ := src.At(b.Min.X+x1, b.Min.Y+y0).RGBA()
			r01, g01, b01, _ := src.At(b.Min.X+x0, b.Min.Y+y1).RGBA()
			r11, g11, b11, _ := src.At(b.Min.X+x1, b.Min.Y+y1).RGBA()

			w00 := wx0 * wy0
			w10 := wx * wy0
			w01 := wx0 * wy
			w11 := wx * wy

			rf := (float64(r00)*w00 + float64(r10)*w10 + float64(r01)*w01 + float64(r11)*w11) / 257.0
			gf := (float64(g00)*w00 + float64(g10)*w10 + float64(g01)*w01 + float64(g11)*w11) / 257.0
			bf := (float64(b00)*w00 + float64(b10)*w10 + float64(b01)*w01 + float64(b11)*w11) / 257.0

			dst.SetRGBA(x, y, color.RGBA{
				R: uint8(rf + 0.5),
				G: uint8(gf + 0.5),
				B: uint8(bf + 0.5),
				A: 0xff,
			})
		}
	}
	return dst
}

func (c *Client) pullRemoteBinaryFile(ctx context.Context, udid, remotePath string) ([]byte, error) {
	tmpFile, err := os.CreateTemp("", "aerotest-harmony-recv-*")
	if err == nil {
		localPath := tmpFile.Name()
		_ = tmpFile.Close()
		defer os.Remove(localPath)

		if _, recvErr := c.runTimeout(ctx, DefaultCaptureTimeout, "-t", udid, "file", "recv", remotePath, localPath); recvErr == nil {
			if data, readErr := os.ReadFile(localPath); readErr == nil && len(data) > 0 {
				return data, nil
			}
		}
	}

	catOut, catErr := c.runTimeout(ctx, DefaultCaptureTimeout, "-t", udid, "shell", "cat "+remotePath)
	if catErr != nil {
		return nil, catErr
	}
	if len(catOut) == 0 {
		return nil, errors.New("empty file payload")
	}
	return catOut, nil
}

func normalizeToJPEGBytes(raw []byte) ([]byte, error) {
	// Check PNG first (including legacy PTY CRLF-mangled PNG header)
	if crlfIdx := bytes.Index(raw, []byte{0x89, 'P', 'N', 'G', '\r', '\r', '\n'}); crlfIdx >= 0 {
		raw = bytes.ReplaceAll(raw[crlfIdx:], []byte("\r\n"), []byte("\n"))
	}
	if pngIdx := bytes.Index(raw, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}); pngIdx >= 0 {
		img, err := png.Decode(bytes.NewReader(raw[pngIdx:]))
		if err != nil {
			return nil, fmt.Errorf("decode harmony png capture: %w", err)
		}
		var out bytes.Buffer
		if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: 80}); err != nil {
			return nil, fmt.Errorf("encode harmony jpeg capture: %w", err)
		}
		return out.Bytes(), nil
	}

	// Locate JPEG SOI (FF D8) .. EOI (FF D9)
	soi := bytes.Index(raw, []byte{0xff, 0xd8})
	eoi := bytes.LastIndex(raw, []byte{0xff, 0xd9})
	if soi >= 0 && eoi > soi {
		candidate := raw[soi : eoi+2]
		if _, err := jpeg.DecodeConfig(bytes.NewReader(candidate)); err == nil {
			return candidate, nil
		}
		// Fallback for shell `cat` PTY CRLF translation corrupting JPEG stream bytes
		normalized := bytes.ReplaceAll(candidate, []byte("\r\n"), []byte("\n"))
		if _, err := jpeg.DecodeConfig(bytes.NewReader(normalized)); err == nil {
			return normalized, nil
		}
	}
	return nil, errors.New("harmony capture payload is not a valid JPEG or PNG image")
}

func looksLikeHarmonyCaptureFailure(out []byte) bool {
	lower := strings.ToLower(string(out))
	return strings.Contains(lower, "not found") ||
		strings.Contains(lower, "inaccessible") ||
		strings.Contains(lower, "error:") ||
		strings.Contains(lower, "failed")
}

func sanitizeFileToken(s string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if len(out) > 48 {
		out = out[:48]
	}
	return out
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func summarizeOutput(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 160 {
		return s[:160] + "..."
	}
	if s == "" {
		return "no output"
	}
	return s
}
