package webview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yingshuaichen/aero-harmony/pkg/protocol"
	"github.com/coder/websocket"
)

// HarmonyCDPTransport abstracts HarmonyOS NEXT `hdc` shell & port-forward operations for ArkWeb CDP inspection.
// *harmony.Client satisfies this interface directly.
type HarmonyCDPTransport interface {
	ShellCommand(ctx context.Context, udid string, command string) (string, error)
	ForwardPort(ctx context.Context, udid, localSpec, remoteSpec string) error
	RemoveForwardPort(ctx context.Context, udid, localSpec, remoteSpec string) error
}

// allocateLoopbackPort asks the kernel for a currently free ephemeral TCP port on 127.0.0.1.
func allocateLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("webview: allocate ephemeral loopback port: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port, nil
}

// ListHarmonyWebViews scans HarmonyOS NEXT ArkWeb DevTools abstract Unix sockets
// (`webview_devtools_remote_<pid>` / `chrome_devtools_remote*`) via `hdc`, temporarily forwards each
// socket to an ephemeral loopback port to read `/json`, and immediately cleans up the forward rules.
func ListHarmonyWebViews(
	ctx context.Context,
	hdc HarmonyCDPTransport,
	udid string,
) ([]protocol.WebViewTarget, error) {
	if hdc == nil {
		return nil, errors.New("webview: harmony hdc transport must not be nil")
	}
	udid = strings.TrimSpace(udid)
	if udid == "" {
		return nil, errors.New("webview: harmony udid must not be empty")
	}

	unixOut, err := hdc.ShellCommand(ctx, udid, "cat /proc/net/unix")
	if err != nil {
		return nil, fmt.Errorf("webview: scan harmony /proc/net/unix on %s: %w", udid, err)
	}
	sockets := ParseProcNetUnixSockets(unixOut)
	if len(sockets) == 0 {
		return []protocol.WebViewTarget{}, nil
	}

	pidPackages := resolveHarmonySocketPIDPackages(ctx, hdc, udid, sockets)

	type socketResult struct {
		targets []protocol.WebViewTarget
	}
	results := make([]socketResult, len(sockets))
	var wg sync.WaitGroup

	for i, sock := range sockets {
		wg.Add(1)
		go func(idx int, socketName string) {
			defer wg.Done()
			pkg := pidPackages[extractTrailingPID(socketName)]
			targets, sErr := queryHarmonySocketTargets(ctx, hdc, udid, socketName, pkg)
			if sErr == nil && len(targets) > 0 {
				results[idx] = socketResult{targets: targets}
			}
		}(i, sock)
	}
	wg.Wait()

	out := make([]protocol.WebViewTarget, 0)
	for _, r := range results {
		out = append(out, r.targets...)
	}
	return out, nil
}

func resolveHarmonySocketPIDPackages(ctx context.Context, hdc HarmonyCDPTransport, udid string, sockets []string) map[int]string {
	out := make(map[int]string)
	seenPID := make(map[int]bool)
	var pids []int
	for _, sock := range sockets {
		if pid := extractTrailingPID(sock); pid > 0 && !seenPID[pid] {
			seenPID[pid] = true
			pids = append(pids, pid)
		}
	}
	if len(pids) == 0 {
		return out
	}

	var parts []string
	for _, pid := range pids {
		parts = append(parts, fmt.Sprintf(`printf "%d\t"; tr '\000' ' ' < /proc/%d/cmdline 2>/dev/null; printf "\n"`, pid, pid))
	}
	if cmdOut, err := hdc.ShellCommand(ctx, udid, strings.Join(parts, "; ")); err == nil {
		for _, rawLine := range strings.Split(cmdOut, "\n") {
			line := strings.TrimSpace(rawLine)
			tab := strings.IndexByte(line, '\t')
			if tab <= 0 {
				continue
			}
			pid, pErr := strconv.Atoi(strings.TrimSpace(line[:tab]))
			if pErr != nil || pid <= 0 {
				continue
			}
			fields := strings.Fields(strings.TrimSpace(line[tab+1:]))
			if len(fields) > 0 {
				pkg := cleanProcessToPackage(fields[0])
				if pkg != "" {
					out[pid] = pkg
				}
			}
		}
	}

	var missing bool
	for _, pid := range pids {
		if out[pid] == "" {
			missing = true
			break
		}
	}
	if missing {
		if psOut, err := hdc.ShellCommand(ctx, udid, "ps -ef 2>/dev/null || ps"); err == nil {
			parsePSOutputForPIDs(psOut, seenPID, out)
		}
	}
	return out
}

func queryHarmonySocketTargets(
	ctx context.Context,
	hdc HarmonyCDPTransport,
	udid string,
	socketName string,
	pkgHint string,
) ([]protocol.WebViewTarget, error) {
	qCtx, cancel := context.WithTimeout(ctx, defaultCDPHTTPTimeout)
	defer cancel()

	localPort, err := allocateLoopbackPort()
	if err != nil {
		return nil, err
	}
	localSpec := fmt.Sprintf("tcp:%d", localPort)
	remoteSpec := "localabstract:" + strings.TrimSpace(socketName)
	if err := hdc.ForwardPort(qCtx, udid, localSpec, remoteSpec); err != nil {
		return nil, err
	}
	defer func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cleanCancel()
		_ = hdc.RemoveForwardPort(cleanCtx, udid, localSpec, remoteSpec)
	}()

	hc := &http.Client{Timeout: defaultCDPHTTPTimeout}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", localPort)

	pkg := strings.TrimSpace(pkgHint)
	if pkg == "" {
		if vReq, err := http.NewRequestWithContext(qCtx, http.MethodGet, baseURL+"/json/version", nil); err == nil {
			if vResp, vErr := hc.Do(vReq); vErr == nil {
				body, _ := io.ReadAll(io.LimitReader(vResp.Body, 256*1024))
				_ = vResp.Body.Close()
				var ver rawCDPVersion
				if json.Unmarshal(body, &ver) == nil && strings.TrimSpace(ver.AndroidPackage) != "" {
					pkg = strings.TrimSpace(ver.AndroidPackage)
				}
			}
		}
	}

	req, err := http.NewRequestWithContext(qCtx, http.MethodGet, baseURL+"/json", nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("harmony cdp /json HTTP %d", resp.StatusCode)
	}
	rawBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}

	var rawTargets []rawCDPTarget
	if err := json.Unmarshal(rawBytes, &rawTargets); err != nil {
		return nil, err
	}

	targets := make([]protocol.WebViewTarget, 0, len(rawTargets))
	for _, rt := range rawTargets {
		id := strings.TrimSpace(rt.ID)
		if id == "" && rt.WebSocketDebuggerURL != "" {
			if slash := strings.LastIndexByte(rt.WebSocketDebuggerURL, '/'); slash >= 0 {
				id = strings.TrimSpace(rt.WebSocketDebuggerURL[slash+1:])
			}
		}
		if id == "" {
			continue
		}
		typ := strings.TrimSpace(rt.Type)
		if typ == "" {
			typ = "page"
		}
		targets = append(targets, protocol.WebViewTarget{
			ID:                   id,
			SocketName:           socketName,
			PackageName:          pkg,
			Type:                 typ,
			Title:                rt.Title,
			URL:                  rt.URL,
			DevToolsFrontendURL:  rt.DevToolsFrontendURL,
			WebSocketDebuggerURL: rt.WebSocketDebuggerURL,
			Inspectable:          rt.WebSocketDebuggerURL != "" || id != "",
		})
	}
	return targets, nil
}

// DialHarmonyCDPTarget opens a live CDP WebSocket to a HarmonyOS NEXT ArkWeb page target
// using a scoped `hdc fport` loopback forward and returns a cleanup function removing the forward.
func DialHarmonyCDPTarget(
	ctx context.Context,
	hdc HarmonyCDPTransport,
	udid string,
	socketName string,
	targetID string,
) (*websocket.Conn, func(), error) {
	if hdc == nil {
		return nil, nil, errors.New("webview: harmony hdc transport must not be nil")
	}
	if err := ValidateSocketNameForPlatform(protocol.PlatformHarmonyOS, socketName); err != nil {
		return nil, nil, err
	}
	if err := ValidateTargetID(targetID); err != nil {
		return nil, nil, err
	}

	localPort, err := allocateLoopbackPort()
	if err != nil {
		return nil, nil, err
	}
	localSpec := fmt.Sprintf("tcp:%d", localPort)
	remoteSpec := "localabstract:" + strings.TrimSpace(socketName)
	if err := hdc.ForwardPort(ctx, udid, localSpec, remoteSpec); err != nil {
		return nil, nil, err
	}

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cleanCancel()
			_ = hdc.RemoveForwardPort(cleanCtx, udid, localSpec, remoteSpec)
		})
	}

	wsURL := fmt.Sprintf("ws://127.0.0.1:%d/devtools/page/%s", localPort, strings.TrimSpace(targetID))
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("webview: dial HarmonyOS CDP %s on %s (%s): %w", wsURL, udid, socketName, err)
	}
	conn.SetReadLimit(maxCDPFrameBytes)
	return conn, cleanup, nil
}

// EvaluateHarmonyJavaScript evaluates JavaScript inside a HarmonyOS NEXT ArkWeb target via CDP.
func EvaluateHarmonyJavaScript(
	ctx context.Context,
	hdc HarmonyCDPTransport,
	udid string,
	socketName string,
	targetID string,
	expression string,
) (protocol.WebViewEvalResult, error) {
	eCtx, cancel := context.WithTimeout(ctx, defaultCDPEvalTimeout)
	defer cancel()

	conn, cleanup, err := DialHarmonyCDPTarget(eCtx, hdc, udid, socketName, targetID)
	if err != nil {
		return protocol.WebViewEvalResult{}, err
	}
	defer cleanup()
	defer conn.CloseNow()

	return evaluateOverCDPConn(eCtx, conn, expression)
}

// ExecuteHarmonyCDPCommand executes a structured CDP JSON-RPC command against a HarmonyOS NEXT ArkWeb target.
func ExecuteHarmonyCDPCommand(
	ctx context.Context,
	hdc HarmonyCDPTransport,
	udid string,
	socketName string,
	targetID string,
	method string,
	params json.RawMessage,
	preEnableDomains []string,
) (protocol.WebViewCDPCommandResult, error) {
	if err := validateCDPCommandArgs(method, params, preEnableDomains); err != nil {
		return protocol.WebViewCDPCommandResult{}, err
	}
	cCtx, cancel := context.WithTimeout(ctx, defaultCDPEvalTimeout)
	defer cancel()

	conn, cleanup, err := DialHarmonyCDPTarget(cCtx, hdc, udid, socketName, targetID)
	if err != nil {
		return protocol.WebViewCDPCommandResult{}, err
	}
	defer cleanup()
	defer conn.CloseNow()

	return executeCDPCommandOverConn(cCtx, conn, strings.TrimSpace(method), params, preEnableDomains)
}
