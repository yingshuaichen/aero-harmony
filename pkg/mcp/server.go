package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/yingshuaichen/aero-harmony/pkg/harmony"
	"github.com/yingshuaichen/aero-harmony/pkg/protocol"
)

const (
	MCPProtocolVersion = "2024-11-05"
	maxStdioLineBytes  = 32 << 20
)

// Backend defines the HarmonyOS operations invoked by the built-in MCP Server.
// `*harmony.Manager` implements Backend directly; unit tests can supply a lightweight fake.
type Backend interface {
	DiscoverDevices(ctx context.Context) ([]protocol.DeviceSnapshot, error)
	Doctor(ctx context.Context) []harmony.DoctorReportItem
	InspectStatus(ctx context.Context, serial string) (protocol.HarmonyControlStatus, error)
	Screenshot(ctx context.Context, serial string) ([]byte, string, error)
	DumpUI(ctx context.Context, serial string) (protocol.UIHierarchyResult, error)
	TapRef(ctx context.Context, serial, ref, expectedSnapshotID string) (protocol.CompactUIElement, error)
	InputRef(ctx context.Context, serial, ref, expectedSnapshotID, text string) error
	ExecuteAction(ctx context.Context, pl protocol.AutomationActionPayload) (protocol.AutomationActionResult, error)
	PressNamedKey(ctx context.Context, serial, keyName string) error
	ListApps(ctx context.Context, serial string, includeSystem bool) ([]protocol.AppPackageInfo, error)
	InstallApp(ctx context.Context, serial, localPath string) error
	LaunchApp(ctx context.Context, serial, bundleName string) error
	StopApp(ctx context.Context, serial, bundleName string) error
	UninstallApp(ctx context.Context, serial, bundleName string) error
	ClearAppData(ctx context.Context, serial, bundleName string) error
	DumpLogs(ctx context.Context, serial string, maxLines int, filter string) ([]string, error)
	ListFiles(ctx context.Context, serial, remoteDir string) ([]protocol.DeviceFileEntry, error)
	PushFile(ctx context.Context, serial, localPath, targetDir string) (protocol.FilePushResult, error)
	PullFile(ctx context.Context, serial, remotePath string) ([]byte, error)
	EnableWirelessHDC(ctx context.Context, serial string, port int) (string, error)
	ListWebViews(ctx context.Context, serial string) ([]protocol.WebViewTarget, error)
	EvalWebView(ctx context.Context, serial, socketName, targetID, expression string) (protocol.WebViewEvalResult, error)
}

type RPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type RPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type ToolContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

type ToolCallResult struct {
	Content []ToolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

// Server serves aero-harmony MCP tools over both headless stdio (`aero-harmony mcp`) and
// Streamable HTTP (`POST /api/v1/mcp`).
type Server struct {
	version string
	backend Backend
	tools   []ToolDefinition
}

// NewServer constructs a HarmonyOS NEXT MCP Server backed by `backend`.
func NewServer(version string, backend Backend) *Server {
	if strings.TrimSpace(version) == "" {
		version = "0.3.0"
	}
	return &Server{
		version: version,
		backend: backend,
		tools:   buildToolCatalog(),
	}
}

// Tools returns the full list of built-in HarmonyOS MCP tools.
func (s *Server) Tools() []ToolDefinition {
	out := make([]ToolDefinition, len(s.tools))
	copy(out, s.tools)
	return out
}

// HandleRPC processes one JSON-RPC 2.0 MCP request. Returns (nil, nil) for notifications.
func (s *Server) HandleRPC(ctx context.Context, req RPCRequest) (*RPCResponse, error) {
	isNotification := len(bytes.TrimSpace(req.ID)) == 0
	resp := func(result any) *RPCResponse {
		if isNotification {
			return nil
		}
		return &RPCResponse{JSONRPC: "2.0", ID: normalizeID(req.ID), Result: result}
	}
	fail := func(code int, msg string) *RPCResponse {
		if isNotification {
			return nil
		}
		return &RPCResponse{JSONRPC: "2.0", ID: normalizeID(req.ID), Error: &RPCError{Code: code, Message: msg}}
	}

	switch strings.TrimSpace(req.Method) {
	case "initialize":
		return resp(map[string]any{
			"protocolVersion": MCPProtocolVersion,
			"capabilities": map[string]any{
				"tools": map[string]any{"listChanged": false},
			},
			"serverInfo": map[string]any{
				"name":    "aero-harmony",
				"version": s.version,
			},
		}), nil
	case "notifications/initialized", "notifications/cancelled":
		return nil, nil
	case "ping":
		return resp(map[string]any{}), nil
	case "tools/list":
		return resp(map[string]any{"tools": s.tools}), nil
	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return fail(-32602, "invalid tools/call params: "+err.Error()), nil
		}
		result := s.callTool(ctx, strings.TrimSpace(params.Name), params.Arguments)
		return resp(result), nil
	default:
		return fail(-32601, fmt.Sprintf("method not found: %s", req.Method)), nil
	}
}

// ServeStdio runs a headless line-delimited JSON-RPC 2.0 MCP server over stdin/stdout.
func (s *Server) ServeStdio(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) error {
	if stdin == nil || stdout == nil {
		return errors.New("mcp: stdin and stdout must not be nil")
	}
	if stderr == nil {
		stderr = io.Discard
	}
	br := bufio.NewReaderSize(stdin, 64*1024)
	outW := bufio.NewWriter(stdout)
	defer outW.Flush()

	for {
		if ctx.Err() != nil {
			return nil
		}
		line, readErr := readLineBounded(br, maxStdioLineBytes)
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var req RPCRequest
			if err := json.Unmarshal(trimmed, &req); err != nil {
				errResp := &RPCResponse{
					JSONRPC: "2.0",
					ID:      json.RawMessage("null"),
					Error:   &RPCError{Code: -32700, Message: "parse error: " + err.Error()},
				}
				_ = writeSingleLineJSON(outW, errResp)
			} else {
				resp, _ := s.HandleRPC(ctx, req)
				if resp != nil {
					if err := writeSingleLineJSON(outW, resp); err != nil {
						return err
					}
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			_, _ = fmt.Fprintf(stderr, "[aero-harmony mcp] read error: %v\n", readErr)
			return readErr
		}
	}
}

// ServeHTTP handles Streamable HTTP MCP requests (`POST /api/v1/mcp`).
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxStdioLineBytes))
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}
	var req RPCRequest
	if err := json.Unmarshal(bytes.TrimSpace(body), &req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(RPCResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &RPCError{Code: -32700, Message: "parse error: " + err.Error()},
		})
		return
	}
	resp, _ := s.HandleRPC(r.Context(), req)
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) callTool(ctx context.Context, name string, args map[string]any) ToolCallResult {
	if s.backend == nil {
		return errToolResult("backend is not configured")
	}
	if args == nil {
		args = map[string]any{}
	}
	serial := strArg(args, "serial")

	switch name {
	case "list_devices":
		list, err := s.backend.DiscoverDevices(ctx)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"devices": list, "count": len(list)})

	case "doctor":
		return jsonToolResult(map[string]any{"version": s.version, "checks": s.backend.Doctor(ctx)})

	case "get_device_status":
		st, err := s.backend.InspectStatus(ctx, serial)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(st)

	case "dump_ui_hierarchy":
		tree, err := s.backend.DumpUI(ctx, serial)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{
			"serial":          tree.Serial,
			"windowTitle":     tree.WindowTitle,
			"width":           tree.Width,
			"height":          tree.Height,
			"dumpSource":      tree.DumpSource,
			"snapshotId":      tree.SnapshotID,
			"capturedAt":      tree.CapturedAt,
			"elementCount":    len(tree.CompactElements),
			"compactElements": tree.CompactElements,
		})

	case "capture_screenshot":
		raw, mime, err := s.backend.Screenshot(ctx, serial)
		if err != nil {
			return errToolResult(err.Error())
		}
		if mime == "" {
			mime = "image/jpeg"
		}
		return ToolCallResult{
			Content: []ToolContent{
				{Type: "image", Data: base64.StdEncoding.EncodeToString(raw), MimeType: mime},
			},
		}

	case "tap":
		ref := strArg(args, "ref")
		expectedSnap := strArg(args, "expectedSnapshotId")
		if ref != "" {
			el, err := s.backend.TapRef(ctx, serial, ref, expectedSnap)
			if err != nil {
				if errors.Is(err, protocol.ErrStaleSnapshot) {
					return errToolResult("STALE_SNAPSHOT: " + err.Error())
				}
				return errToolResult(err.Error())
			}
			return jsonToolResult(map[string]any{"ok": true, "tapped": el})
		}
		x, okX := intArg(args, "x")
		y, okY := intArg(args, "y")
		if !okX || !okY {
			return errToolResult("tap requires either `ref` (e.g. #E1) or integer `(x, y)` coordinates")
		}
		res, err := s.backend.ExecuteAction(ctx, protocol.AutomationActionPayload{
			Serial: serial,
			Action: protocol.AutomationActionTap,
			X:      x,
			Y:      y,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"ok": true, "message": res.Message})

	case "long_press":
		x, okX := intArg(args, "x")
		y, okY := intArg(args, "y")
		if !okX || !okY {
			return errToolResult("long_press requires integer `(x, y)` coordinates")
		}
		dur, _ := intArg(args, "durationMs")
		if dur <= 0 {
			dur = 1000
		}
		res, err := s.backend.ExecuteAction(ctx, protocol.AutomationActionPayload{
			Serial:     serial,
			Action:     protocol.AutomationActionLongPress,
			X:          x,
			Y:          y,
			DurationMs: dur,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"ok": true, "message": res.Message})

	case "swipe":
		sx, ok1 := intArg(args, "startX")
		sy, ok2 := intArg(args, "startY")
		ex, ok3 := intArg(args, "endX")
		ey, ok4 := intArg(args, "endY")
		if !ok1 || !ok2 || !ok3 || !ok4 {
			return errToolResult("swipe requires integer startX, startY, endX, endY")
		}
		dur, _ := intArg(args, "durationMs")
		res, err := s.backend.ExecuteAction(ctx, protocol.AutomationActionPayload{
			Serial:     serial,
			Action:     protocol.AutomationActionSwipe,
			X:          sx,
			Y:          sy,
			EndX:       ex,
			EndY:       ey,
			DurationMs: dur,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"ok": true, "message": res.Message})

	case "input_text":
		text, _ := args["text"].(string)
		if text == "" {
			return errToolResult("input_text requires non-empty `text`")
		}
		ref := strArg(args, "ref")
		expectedSnap := strArg(args, "expectedSnapshotId")
		if err := s.backend.InputRef(ctx, serial, ref, expectedSnap, text); err != nil {
			if errors.Is(err, protocol.ErrStaleSnapshot) {
				return errToolResult("STALE_SNAPSHOT: " + err.Error())
			}
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"ok": true})

	case "press_key":
		key := strArg(args, "key")
		if key == "" {
			return errToolResult("press_key requires `key`")
		}
		if err := s.backend.PressNamedKey(ctx, serial, key); err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"ok": true, "key": key})

	case "list_apps":
		includeSys, _ := args["includeSystem"].(bool)
		apps, err := s.backend.ListApps(ctx, serial, includeSys)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"apps": apps, "count": len(apps)})

	case "install_app":
		fp := strArg(args, "filePath")
		if fp == "" {
			return errToolResult("install_app requires `filePath` (.hap, .hsp, .app, or dir)")
		}
		if err := s.backend.InstallApp(ctx, serial, fp); err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"ok": true, "filePath": fp})

	case "launch_app":
		bundle := strArg(args, "bundleId")
		if bundle == "" {
			bundle = strArg(args, "bundleName")
		}
		if bundle == "" {
			return errToolResult("launch_app requires `bundleId`")
		}
		if err := s.backend.LaunchApp(ctx, serial, bundle); err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"ok": true, "bundleId": bundle})

	case "terminate_app":
		bundle := strArg(args, "bundleId")
		if bundle == "" {
			bundle = strArg(args, "bundleName")
		}
		if bundle == "" {
			return errToolResult("terminate_app requires `bundleId`")
		}
		if err := s.backend.StopApp(ctx, serial, bundle); err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"ok": true, "bundleId": bundle})

	case "uninstall_app":
		bundle := strArg(args, "bundleId")
		if bundle == "" {
			bundle = strArg(args, "bundleName")
		}
		if bundle == "" {
			return errToolResult("uninstall_app requires `bundleId`")
		}
		if err := s.backend.UninstallApp(ctx, serial, bundle); err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"ok": true, "bundleId": bundle})

	case "clear_app_data":
		bundle := strArg(args, "bundleId")
		if bundle == "" {
			bundle = strArg(args, "bundleName")
		}
		if bundle == "" {
			return errToolResult("clear_app_data requires `bundleId`")
		}
		if err := s.backend.ClearAppData(ctx, serial, bundle); err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"ok": true, "bundleId": bundle})

	case "read_device_logs":
		maxLines, _ := intArg(args, "maxLines")
		if maxLines <= 0 {
			maxLines = 150
		}
		filter := strArg(args, "filter")
		lines, err := s.backend.DumpLogs(ctx, serial, maxLines, filter)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"lines": lines, "count": len(lines)})

	case "list_files":
		remoteDir := strArg(args, "path")
		entries, err := s.backend.ListFiles(ctx, serial, remoteDir)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"entries": entries, "count": len(entries)})

	case "push_file":
		localPath := strArg(args, "localPath")
		targetDir := strArg(args, "targetDir")
		if localPath == "" {
			return errToolResult("push_file requires `localPath`")
		}
		res, err := s.backend.PushFile(ctx, serial, localPath, targetDir)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(res)

	case "pull_file":
		remotePath := strArg(args, "remotePath")
		if remotePath == "" {
			return errToolResult("pull_file requires `remotePath`")
		}
		raw, err := s.backend.PullFile(ctx, serial, remotePath)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{
			"remotePath": remotePath,
			"sizeBytes":  len(raw),
			"base64":     base64.StdEncoding.EncodeToString(raw),
		})

	case "enable_wireless_hdc":
		port, _ := intArg(args, "port")
		if port <= 0 {
			port = 5555
		}
		ep, err := s.backend.EnableWirelessHDC(ctx, serial, port)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"ok": true, "endpoint": ep})

	case "list_webviews":
		list, err := s.backend.ListWebViews(ctx, serial)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"webviews": list, "count": len(list)})

	case "eval_webview_js":
		expr := strArg(args, "expression")
		if expr == "" {
			return errToolResult("eval_webview_js requires `expression`")
		}
		sock := strArg(args, "socketName")
		tgt := strArg(args, "targetId")
		res, err := s.backend.EvalWebView(ctx, serial, sock, tgt, expr)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(res)

	default:
		return errToolResult(fmt.Sprintf("unknown tool %q", name))
	}
}

func buildToolCatalog() []ToolDefinition {
	serialProp := map[string]any{"type": "string", "description": "HarmonyOS UDID or wireless IP:port (optional when exactly 1 device is online)"}
	return []ToolDefinition{
		{
			Name:        "list_devices",
			Description: "List all attached HarmonyOS NEXT / OpenHarmony USB & wireless devices.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			Name:        "doctor",
			Description: "Diagnose local hdc binary, DevEco Studio SDK paths, USB trust state, and uitest start-daemon RPC readiness.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			Name:        "get_device_status",
			Description: "Inspect active HarmonyOS control channel (uitest daemon RPC vs CLI fallback), OS version, resolution, battery & temperature.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"serial": serialProp}},
		},
		{
			Name:        "dump_ui_hierarchy",
			Description: "Dump compact interactive ArkUI hierarchy with `#E1..#En` refs and `snapshotId` stale-page guard. Prefer this over blind screenshots.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"serial": serialProp}},
		},
		{
			Name:        "capture_screenshot",
			Description: "Capture a visual JPEG screenshot from HarmonyOS NEXT.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"serial": serialProp}},
		},
		{
			Name:        "tap",
			Description: "Tap an ArkUI element by compact `ref` (e.g. `#E1`) with optional `expectedSnapshotId` anti-popup guard, or by pixel `(x, y)`.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":             serialProp,
					"ref":                map[string]any{"type": "string", "description": "Compact element ref from dump_ui_hierarchy, e.g. #E1"},
					"expectedSnapshotId": map[string]any{"type": "string", "description": "Snapshot ID guard; aborts with STALE_SNAPSHOT if screen changed"},
					"x":                  map[string]any{"type": "integer"},
					"y":                  map[string]any{"type": "integer"},
				},
			},
		},
		{
			Name:        "long_press",
			Description: "Long press at pixel `(x, y)` for `durationMs` milliseconds.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":     serialProp,
					"x":          map[string]any{"type": "integer"},
					"y":          map[string]any{"type": "integer"},
					"durationMs": map[string]any{"type": "integer"},
				},
				"required": []string{"x", "y"},
			},
		},
		{
			Name:        "swipe",
			Description: "Swipe from `(startX, startY)` to `(endX, endY)` over `durationMs` milliseconds.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":     serialProp,
					"startX":     map[string]any{"type": "integer"},
					"startY":     map[string]any{"type": "integer"},
					"endX":       map[string]any{"type": "integer"},
					"endY":       map[string]any{"type": "integer"},
					"durationMs": map[string]any{"type": "integer"},
				},
				"required": []string{"startX", "startY", "endX", "endY"},
			},
		},
		{
			Name:        "input_text",
			Description: "Type UTF-8 / Chinese text into the focused ArkUI field (optionally tapping compact `ref` first).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":             serialProp,
					"text":               map[string]any{"type": "string"},
					"ref":                map[string]any{"type": "string"},
					"expectedSnapshotId": map[string]any{"type": "string"},
				},
				"required": []string{"text"},
			},
		},
		{
			Name:        "press_key",
			Description: "Press HarmonyOS system key: `home`, `back`, `recents`, `enter`, `delete`, `power`, `volume_up`, `volume_down`, `mute`.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial": serialProp,
					"key":    map[string]any{"type": "string"},
				},
				"required": []string{"key"},
			},
		},
		{
			Name:        "list_apps",
			Description: "List installed HarmonyOS bundle names via `bm dump -a`.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":        serialProp,
					"includeSystem": map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "install_app",
			Description: "Install a local `.hap`, `.hsp`, multi-module `.app` archive, or module directory onto HarmonyOS NEXT.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":   serialProp,
					"filePath": map[string]any{"type": "string"},
				},
				"required": []string{"filePath"},
			},
		},
		{
			Name:        "launch_app",
			Description: "Launch a HarmonyOS bundle by bundleId (auto-resolving its mainAbility via `bm dump -n`).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":   serialProp,
					"bundleId": map[string]any{"type": "string"},
				},
				"required": []string{"bundleId"},
			},
		},
		{
			Name:        "terminate_app",
			Description: "Force-stop a running HarmonyOS bundle via `aa force-stop`.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":   serialProp,
					"bundleId": map[string]any{"type": "string"},
				},
				"required": []string{"bundleId"},
			},
		},
		{
			Name:        "uninstall_app",
			Description: "Uninstall a HarmonyOS bundle via `bm uninstall -n`.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":   serialProp,
					"bundleId": map[string]any{"type": "string"},
				},
				"required": []string{"bundleId"},
			},
		},
		{
			Name:        "clear_app_data",
			Description: "Clear a HarmonyOS bundle's local app data via `bm clean -n <bundle> -d`.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":   serialProp,
					"bundleId": map[string]any{"type": "string"},
				},
				"required": []string{"bundleId"},
			},
		},
		{
			Name:        "read_device_logs",
			Description: "Read recent HarmonyOS `hilog` lines (optionally filtered by substring/tag).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":   serialProp,
					"maxLines": map[string]any{"type": "integer"},
					"filter":   map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:        "list_files",
			Description: "List files in a HarmonyOS device directory (defaults to `/data/local/tmp/Download`).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial": serialProp,
					"path":   map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:        "push_file",
			Description: "Upload a local file to a safe HarmonyOS directory (`/data/local/tmp` or `/sdcard`).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":    serialProp,
					"localPath": map[string]any{"type": "string"},
					"targetDir": map[string]any{"type": "string"},
				},
				"required": []string{"localPath"},
			},
		},
		{
			Name:        "pull_file",
			Description: "Download a file from the HarmonyOS device as base64 (capped at 20 MiB).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":     serialProp,
					"remotePath": map[string]any{"type": "string"},
				},
				"required": []string{"remotePath"},
			},
		},
		{
			Name:        "enable_wireless_hdc",
			Description: "Switch a USB-connected HarmonyOS device into Wi-Fi TCP/IP HDC mode (`tmode port` + `tconn`).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial": serialProp,
					"port":   map[string]any{"type": "integer"},
				},
			},
		},
		{
			Name:        "list_webviews",
			Description: "Discover inspectable HarmonyOS NEXT ArkWeb H5 pages via `/proc/net/unix` and CDP.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial": serialProp,
				},
			},
		},
		{
			Name:        "eval_webview_js",
			Description: "Evaluate JavaScript inside an inspectable HarmonyOS ArkWeb page via CDP.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"serial":     serialProp,
					"socketName": map[string]any{"type": "string"},
					"targetId":   map[string]any{"type": "string"},
					"expression": map[string]any{"type": "string"},
				},
				"required": []string{"expression"},
			},
		},
	}
}

func jsonToolResult(v any) ToolCallResult {
	raw, _ := json.Marshal(v)
	return ToolCallResult{Content: []ToolContent{{Type: "text", Text: string(raw)}}}
}

func errToolResult(msg string) ToolCallResult {
	return ToolCallResult{IsError: true, Content: []ToolContent{{Type: "text", Text: msg}}}
}

func normalizeID(raw json.RawMessage) json.RawMessage {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 {
		return json.RawMessage("null")
	}
	return t
}

func strArg(args map[string]any, key string) string {
	v, ok := args[key]
	if !ok || v == nil {
		return ""
	}
	switch s := v.(type) {
	case string:
		return strings.TrimSpace(s)
	default:
		return strings.TrimSpace(fmt.Sprint(v))
	}
}

func intArg(args map[string]any, key string) (int, bool) {
	v, ok := args[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		iv, err := n.Int64()
		return int(iv), err == nil
	case string:
		iv, err := strconv.Atoi(strings.TrimSpace(n))
		return iv, err == nil
	default:
		return 0, false
	}
}

func readLineBounded(br *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf bytes.Buffer
	for {
		frag, err := br.ReadSlice('\n')
		if buf.Len()+len(frag) > maxBytes {
			return nil, fmt.Errorf("JSON-RPC line exceeds %d bytes", maxBytes)
		}
		buf.Write(frag)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return buf.Bytes(), err
		}
	}
}

func writeSingleLineJSON(w *bufio.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := w.Write(raw); err != nil {
		return err
	}
	if err := w.WriteByte('\n'); err != nil {
		return err
	}
	return w.Flush()
}
