package webview

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/yingshuaichen/aero-harmony/pkg/protocol"
)

const (
	defaultCDPHTTPTimeout    = 4 * time.Second
	defaultCDPEvalTimeout    = 8 * time.Second
	maxCDPFrameBytes         = 16 << 20 // 16 MiB
	maxCDPCommandResultBytes = 2 << 20  // 2 MiB
)

var (
	safeSocketNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,128}$`)
	safeTargetIDPattern   = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,128}$`)
	trailingPIDPattern    = regexp.MustCompile(`_(\d+)$`)
)

// ValidateSocketName ensures socketName is a valid DevTools abstract socket identifier.
func ValidateSocketName(socketName string) error {
	s := strings.TrimSpace(socketName)
	if s == "" || s == "." || s == ".." || strings.Contains(s, "..") || !safeSocketNamePattern.MatchString(s) {
		return fmt.Errorf("webview: invalid devtools socketName %q", socketName)
	}
	if !strings.Contains(s, "devtools_remote") {
		return fmt.Errorf("webview: socketName %q is not a recognized *_devtools_remote socket", socketName)
	}
	return nil
}

// ValidateSocketNameForPlatform validates socketName strictly for HarmonyOS NEXT ArkWeb sockets.
func ValidateSocketNameForPlatform(platform string, socketName string) error {
	return protocol.ValidateWebViewSocketNameForPlatform(platform, socketName)
}

// ValidateTargetID ensures targetID cannot inject path traversal into /devtools/page/<targetID>.
func ValidateTargetID(targetID string) error {
	t := strings.TrimSpace(targetID)
	if t == "" || t == "." || t == ".." || strings.Contains(t, "..") || !safeTargetIDPattern.MatchString(t) {
		return fmt.Errorf("webview: invalid CDP targetId %q", targetID)
	}
	return protocol.ValidateWebViewTargetID(t)
}

// ParseProcNetUnixSockets extracts unique DevTools abstract Unix domain socket names from `/proc/net/unix`.
func ParseProcNetUnixSockets(procNetUnix string) []string {
	seen := make(map[string]bool)
	var sockets []string

	for _, rawLine := range strings.Split(procNetUnix, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		atIdx := strings.IndexByte(line, '@')
		if atIdx < 0 {
			continue
		}
		sock := strings.TrimSpace(line[atIdx+1:])
		sock = strings.TrimRight(sock, "\x00")
		if sp := strings.IndexAny(sock, " \t\r\n\x00"); sp > 0 {
			sock = sock[:sp]
		}
		if !strings.Contains(sock, "devtools_remote") {
			continue
		}
		if ValidateSocketName(sock) != nil {
			continue
		}
		if !seen[sock] {
			seen[sock] = true
			sockets = append(sockets, sock)
		}
	}

	sort.Strings(sockets)
	return sockets
}

type rawCDPTarget struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	Description          string `json:"description"`
	DevToolsFrontendURL  string `json:"devtoolsFrontendUrl"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

type rawCDPVersion struct {
	Browser        string `json:"Browser"`
	AndroidPackage string `json:"Android-Package"`
}

func extractTrailingPID(socketName string) int {
	m := trailingPIDPattern.FindStringSubmatch(socketName)
	if len(m) != 2 {
		return 0
	}
	pid, _ := strconv.Atoi(m[1])
	return pid
}

func parsePSOutputForPIDs(psOut string, wanted map[int]bool, dst map[int]string) {
	for _, rawLine := range strings.Split(psOut, "\n") {
		fields := strings.Fields(rawLine)
		if len(fields) < 3 {
			continue
		}
		pid, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		if !wanted[pid] || dst[pid] != "" {
			continue
		}
		pkg := cleanProcessToPackage(fields[len(fields)-1])
		if pkg != "" {
			dst[pid] = pkg
		}
	}
}

func cleanProcessToPackage(procName string) string {
	p := strings.TrimSpace(strings.Trim(procName, "\x00"))
	if colon := strings.IndexByte(p, ':'); colon > 0 {
		p = p[:colon]
	}
	return p
}

type cdpRPCResponse struct {
	ID    int `json:"id"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
	Result struct {
		FrameID string `json:"frameId,omitempty"`
		Result  struct {
			Type        string          `json:"type"`
			Subtype     string          `json:"subtype,omitempty"`
			ClassName   string          `json:"className,omitempty"`
			Description string          `json:"description,omitempty"`
			Value       json.RawMessage `json:"value,omitempty"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
				Value       any    `json:"value"`
			} `json:"exception,omitempty"`
		} `json:"exceptionDetails,omitempty"`
	} `json:"result"`
}

func evaluateOverCDPConn(ctx context.Context, conn *websocket.Conn, expression string) (protocol.WebViewEvalResult, error) {
	trimmed := strings.TrimSpace(expression)
	if trimmed == "" {
		return protocol.WebViewEvalResult{}, errors.New("webview: expression must not be empty")
	}

	const reqID = 1
	var rpcReq map[string]any

	switch {
	case trimmed == "__cdp__:Page.reload" || trimmed == "Page.reload":
		rpcReq = map[string]any{
			"id":     reqID,
			"method": "Page.reload",
			"params": map[string]any{},
		}
	case strings.HasPrefix(trimmed, "__cdp__:Page.navigate:"):
		navURL := strings.TrimSpace(strings.TrimPrefix(trimmed, "__cdp__:Page.navigate:"))
		rpcReq = map[string]any{
			"id":     reqID,
			"method": "Page.navigate",
			"params": map[string]any{"url": navURL},
		}
	default:
		rpcReq = map[string]any{
			"id":     reqID,
			"method": "Runtime.evaluate",
			"params": map[string]any{
				"expression":    expression,
				"returnByValue": true,
				"awaitPromise":  true,
				"userGesture":   true,
			},
		}
	}

	reqBytes, err := json.Marshal(rpcReq)
	if err != nil {
		return protocol.WebViewEvalResult{}, err
	}
	if err := conn.Write(ctx, websocket.MessageText, reqBytes); err != nil {
		return protocol.WebViewEvalResult{}, fmt.Errorf("webview: write CDP request: %w", err)
	}

	for {
		_, msgBytes, err := conn.Read(ctx)
		if err != nil {
			return protocol.WebViewEvalResult{}, fmt.Errorf("webview: read CDP response: %w", err)
		}
		var resp cdpRPCResponse
		if err := json.Unmarshal(msgBytes, &resp); err != nil {
			continue
		}
		if resp.ID != reqID {
			continue
		}
		if resp.Error != nil {
			return protocol.WebViewEvalResult{
				Result:  resp.Error.Message,
				Type:    "error",
				IsError: true,
			}, nil
		}
		if ex := resp.Result.ExceptionDetails; ex != nil {
			detail := strings.TrimSpace(ex.Text)
			if ex.Exception != nil && strings.TrimSpace(ex.Exception.Description) != "" {
				if detail != "" && !strings.Contains(ex.Exception.Description, detail) {
					detail = detail + ": " + strings.TrimSpace(ex.Exception.Description)
				} else {
					detail = strings.TrimSpace(ex.Exception.Description)
				}
			}
			if detail == "" {
				detail = "Uncaught JavaScript exception"
			}
			return protocol.WebViewEvalResult{
				Result:  detail,
				Type:    "exception",
				IsError: true,
			}, nil
		}
		if rpcReq["method"] != "Runtime.evaluate" {
			if resp.Result.FrameID != "" {
				return protocol.WebViewEvalResult{Result: resp.Result.FrameID, Type: "navigation", IsError: false}, nil
			}
			return protocol.WebViewEvalResult{Result: "ok", Type: "command", IsError: false}, nil
		}
		return formatCDPRemoteObject(resp.Result.Result.Type, resp.Result.Result.Subtype, resp.Result.Result.Description, resp.Result.Result.Value), nil
	}
}

func formatCDPRemoteObject(typ, subtype, desc string, rawVal json.RawMessage) protocol.WebViewEvalResult {
	if typ == "undefined" {
		return protocol.WebViewEvalResult{Result: "undefined", Type: "undefined"}
	}
	if subtype == "null" {
		return protocol.WebViewEvalResult{Result: "null", Type: "null"}
	}
	trimmed := bytes.TrimSpace(rawVal)
	if len(trimmed) > 0 {
		if typ == "string" && trimmed[0] == '"' {
			var s string
			if err := json.Unmarshal(trimmed, &s); err == nil {
				return protocol.WebViewEvalResult{Result: s, Type: typ}
			}
		}
		var pretty bytes.Buffer
		if (trimmed[0] == '{' || trimmed[0] == '[') && json.Indent(&pretty, trimmed, "", "  ") == nil {
			return protocol.WebViewEvalResult{Result: pretty.String(), Type: typ}
		}
		return protocol.WebViewEvalResult{Result: string(trimmed), Type: typ}
	}
	if desc != "" {
		return protocol.WebViewEvalResult{Result: desc, Type: typ}
	}
	return protocol.WebViewEvalResult{Result: "", Type: typ}
}

func validateCDPCommandArgs(method string, params json.RawMessage, preEnableDomains []string) error {
	if err := protocol.ValidateCDPMethod(method); err != nil {
		return fmt.Errorf("webview: %w", err)
	}
	if len(preEnableDomains) > protocol.MaxCDPPreEnableDomains {
		return fmt.Errorf("webview: too many preEnableDomains (%d > %d)", len(preEnableDomains), protocol.MaxCDPPreEnableDomains)
	}
	for _, d := range preEnableDomains {
		if err := protocol.ValidateCDPDomain(d); err != nil {
			return fmt.Errorf("webview: %w", err)
		}
	}
	trimmed := bytes.TrimSpace(params)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if !json.Valid(trimmed) || trimmed[0] != '{' {
			return errors.New("webview: CDP params must be a valid JSON object")
		}
	}
	return nil
}

type rawCDPCommandRPCResponse struct {
	ID    int `json:"id"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

func sendSingleCDPJSONRPC(
	ctx context.Context,
	conn *websocket.Conn,
	reqID int,
	method string,
	params json.RawMessage,
) (rawCDPCommandRPCResponse, error) {
	p := bytes.TrimSpace(params)
	if len(p) == 0 || bytes.Equal(p, []byte("null")) {
		p = json.RawMessage("{}")
	}
	frame := struct {
		ID     int             `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}{
		ID:     reqID,
		Method: method,
		Params: p,
	}
	rawReq, err := json.Marshal(frame)
	if err != nil {
		return rawCDPCommandRPCResponse{}, err
	}
	if err := conn.Write(ctx, websocket.MessageText, rawReq); err != nil {
		return rawCDPCommandRPCResponse{}, fmt.Errorf("webview: write CDP command %s: %w", method, err)
	}
	for {
		_, msgBytes, err := conn.Read(ctx)
		if err != nil {
			return rawCDPCommandRPCResponse{}, fmt.Errorf("webview: read CDP response for %s: %w", method, err)
		}
		var resp rawCDPCommandRPCResponse
		if err := json.Unmarshal(msgBytes, &resp); err != nil {
			continue
		}
		if resp.ID != reqID {
			continue
		}
		return resp, nil
	}
}

func executeCDPCommandOverConn(
	ctx context.Context,
	conn *websocket.Conn,
	method string,
	params json.RawMessage,
	preEnableDomains []string,
) (protocol.WebViewCDPCommandResult, error) {
	nextID := 1
	seenDomain := make(map[string]bool, len(preEnableDomains))
	for _, rawDom := range preEnableDomains {
		dom := strings.TrimSpace(rawDom)
		if dom == "" || seenDomain[dom] {
			continue
		}
		seenDomain[dom] = true
		_, err := sendSingleCDPJSONRPC(ctx, conn, nextID, dom+".enable", json.RawMessage("{}"))
		nextID++
		if err != nil {
			return protocol.WebViewCDPCommandResult{}, err
		}
	}

	resp, err := sendSingleCDPJSONRPC(ctx, conn, nextID, method, params)
	if err != nil {
		return protocol.WebViewCDPCommandResult{}, err
	}
	if resp.Error != nil {
		return protocol.WebViewCDPCommandResult{
			Method:       method,
			IsError:      true,
			ErrorCode:    resp.Error.Code,
			ErrorMessage: resp.Error.Message,
		}, nil
	}
	if len(resp.Result) > maxCDPCommandResultBytes {
		return protocol.WebViewCDPCommandResult{
			Method:       method,
			IsError:      true,
			ErrorMessage: fmt.Sprintf("CDP result exceeded maximum size (%d bytes > %d bytes)", len(resp.Result), maxCDPCommandResultBytes),
		}, nil
	}
	resCopy := bytes.TrimSpace(resp.Result)
	if len(resCopy) == 0 {
		resCopy = json.RawMessage("{}")
	}
	return protocol.WebViewCDPCommandResult{
		Method:  method,
		Result:  append(json.RawMessage(nil), resCopy...),
		IsError: false,
	}, nil
}

// BridgeCDPStream tunnels live CDP WebSocket messages bidirectionally over a StreamPipe.
func BridgeCDPStream(ctx context.Context, cdpConn *websocket.Conn, pipe protocol.StreamPipe) error {
	if cdpConn == nil {
		return errors.New("webview: cdpConn must not be nil")
	}
	if pipe == nil {
		return errors.New("webview: StreamPipe must not be nil")
	}
	cdpConn.SetReadLimit(maxCDPFrameBytes)

	bCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	errCh := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		for {
			_, msg, err := cdpConn.Read(bCtx)
			if err != nil {
				errCh <- err
				return
			}
			if len(msg) == 0 {
				continue
			}
			if err := pipe.SendBinaryFrame(bCtx, msg); err != nil {
				errCh <- err
				return
			}
		}
	}()

	go func() {
		defer wg.Done()
		for {
			raw, err := pipe.RecvBinaryFrame(bCtx)
			if err != nil {
				errCh <- err
				return
			}
			if len(raw) == 0 {
				continue
			}
			if err := cdpConn.Write(bCtx, websocket.MessageText, raw); err != nil {
				errCh <- err
				return
			}
		}
	}()

	err := <-errCh
	cancel()
	_ = cdpConn.CloseNow()
	_ = pipe.Close()
	wg.Wait()
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}
