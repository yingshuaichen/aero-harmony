package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/yingshuaichen/aero-harmony/pkg/harmony"
	"github.com/yingshuaichen/aero-harmony/pkg/mcp"
	"github.com/yingshuaichen/aero-harmony/pkg/protocol"
	"github.com/yingshuaichen/aero-harmony/pkg/server"
)

// version can be overridden at build time via -ldflags "-X main.version=0.3.0".
var version = "0.3.1"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		printUsage()
		return 0
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cmd := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]

	switch cmd {
	case "up", "serve":
		return runServe(ctx, rest)
	case "mcp":
		return runMCP(ctx, rest)
	case "skill":
		return runSkill(rest)
	case "devices", "device", "ls":
		return runDevices(ctx, rest)
	case "doctor":
		return runDoctor(ctx, rest)
	case "status":
		return runStatus(ctx, rest)
	case "wireless":
		return runWireless(ctx, rest)
	case "screenshot", "shot":
		return runScreenshot(ctx, rest)
	case "ui-tree", "tree":
		return runUITree(ctx, rest)
	case "tap":
		return runTap(ctx, rest)
	case "swipe":
		return runSwipe(ctx, rest)
	case "input":
		return runInput(ctx, rest)
	case "key":
		return runKey(ctx, rest)
	case "app", "apps":
		return runApp(ctx, rest)
	case "logs":
		return runLogs(ctx, rest)
	case "file", "files":
		return runFile(ctx, rest)
	case "webview", "webviews":
		return runWebView(ctx, rest)
	case "version", "-v", "--version":
		fmt.Printf("aero-harmony %s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
		return 0
	case "help", "-h", "--help":
		printUsage()
		return 0
	default:
		fmt.Fprintf(os.Stderr, "aero-harmony: unknown command %q (run `aero-harmony help`)\n", cmd)
		return 2
	}
}

func newDefaultManager() *harmony.Manager {
	return harmony.NewManager(harmony.ManagerConfig{EnableDaemonProbe: true})
}

func runServe(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-harmony up", flag.ContinueOnError)
	listen := fs.String("listen", "127.0.0.1:8787", "HTTP/WebSocket listen address")
	noOpen := fs.Bool("no-open", false, "Do not auto-open browser")
	hdcBin := fs.String("hdc-bin", "", "Optional explicit path to hdc binary")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	mgr := harmony.NewManager(harmony.ManagerConfig{
		HDCBinary:         *hdcBin,
		EnableDaemonProbe: true,
	})
	srv, err := server.New(server.Config{
		Version: version,
		Manager: mgr,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-harmony up: %v\n", err)
		return 1
	}
	defer srv.Close()

	httpSrv := &http.Server{
		Addr:              *listen,
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
	}

	urlStr := "http://" + *listen
	if strings.HasPrefix(*listen, ":") {
		urlStr = "http://127.0.0.1" + *listen
	} else if strings.HasPrefix(*listen, "0.0.0.0:") {
		urlStr = "http://127.0.0.1:" + strings.TrimPrefix(*listen, "0.0.0.0:")
	} else if strings.HasPrefix(*listen, "[::]:") {
		urlStr = "http://127.0.0.1:" + strings.TrimPrefix(*listen, "[::]:")
	}
	fmt.Printf("aero-harmony %s listening on %s\n", version, urlStr)
	fmt.Printf("  Web Remote (Multi-Tab Pool + ArkUI + ArkWeb CDP): %s\n", urlStr)
	fmt.Printf("  Streamable HTTP MCP Endpoint:                     %s/api/v1/mcp\n", urlStr)

	if !*noOpen && !strings.EqualFold(os.Getenv("CI"), "true") {
		go func() {
			time.Sleep(350 * time.Millisecond)
			openBrowser(urlStr)
		}()
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		return 0
	case err := <-errCh:
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-harmony up: %v\n", err)
			return 1
		}
		return 0
	}
}

func runMCP(ctx context.Context, args []string) int {
	if len(args) > 0 && strings.EqualFold(args[0], "install") {
		fs := flag.NewFlagSet("aero-harmony mcp install", flag.ContinueOnError)
		client := fs.String("client", "print", "Target client: "+mcp.SupportedMCPClients)
		configPath := fs.String("config", "", "Explicit target MCP JSON config file path")
		name := fs.String("name", "aero-harmony", "Entry name under mcpServers")
		dryRun := fs.Bool("dry-run", false, "Preview without modifying files")
		useNPX := fs.Bool("npx", false, "Register portable 'npx -y aero-harmony mcp' command instead of absolute binary path")
		if err := fs.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		res, err := mcp.InstallClientConfig(mcp.InstallOptions{
			Client:     *client,
			ConfigPath: *configPath,
			Name:       *name,
			DryRun:     *dryRun,
			UseNPX:     *useNPX,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-harmony mcp install: %v\n", err)
			return 1
		}
		return printJSON(res)
	}

	fs := flag.NewFlagSet("aero-harmony mcp", flag.ContinueOnError)
	serverURL := fs.String("server", mcp.DefaultLocalServerURL, "Running aero-harmony up URL for shared daemon/stream pooling")
	directOnly := fs.Bool("direct", false, "Disable auto-attaching to a running local aero-harmony up server")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	mgr := newDefaultManager()
	srv := mcp.NewServer(version, mgr)
	if err := srv.ServeStdioSmart(ctx, *serverURL, *directOnly, os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "aero-harmony mcp: %v\n", err)
		return 1
	}
	return 0
}

func runSkill(args []string) int {
	if len(args) == 0 || !strings.EqualFold(args[0], "install") {
		fmt.Fprintln(os.Stderr, "usage: aero-harmony skill install --target <"+mcp.SupportedSkillTargets+"> [--dir <path>]")
		return 2
	}
	fs := flag.NewFlagSet("aero-harmony skill install", flag.ContinueOnError)
	target := fs.String("target", "", "Target AI tool: "+mcp.SupportedSkillTargets)
	dir := fs.String("dir", "", "Target directory when --target=dir")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	res, err := mcp.InstallSkill(mcp.SkillInstallOptions{Target: *target, Dir: *dir})
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-harmony skill install: %v\n", err)
		return 1
	}
	return printJSON(res)
}

func runDevices(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-harmony devices", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "Emit JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	mgr := newDefaultManager()
	list, err := mgr.DiscoverDevices(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-harmony devices: %v\n", err)
		return 1
	}
	if *jsonOut {
		return printJSON(map[string]any{"devices": list, "count": len(list)})
	}
	if len(list) == 0 {
		fmt.Println("No HarmonyOS NEXT devices detected.")
		return 0
	}
	for _, d := range list {
		fmt.Printf("%-36s  %-18s  %-20s  API %-2d  %-4s  %dx%d  %d%%\n",
			d.Serial, d.Model, d.EffectiveOSVersion(), d.SDKInt, d.EffectiveConnectionType(), d.Width, d.Height, d.Battery)
	}
	return 0
}

func runDoctor(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-harmony doctor", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "Emit JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	mgr := newDefaultManager()
	checks := mgr.Doctor(ctx)
	if *jsonOut {
		return printJSON(map[string]any{"version": version, "checks": checks})
	}
	for _, c := range checks {
		fmt.Printf("[%s] %-14s %s\n", strings.ToUpper(c.Status), c.ID, c.Summary)
		if c.Hint != "" {
			fmt.Printf("      hint: %s\n", c.Hint)
		}
	}
	return 0
}

func runStatus(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-harmony status", flag.ContinueOnError)
	serial := fs.String("serial", "", "HarmonyOS UDID")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	mgr := newDefaultManager()
	st, err := mgr.InspectStatus(ctx, *serial)
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-harmony status: %v\n", err)
		return 1
	}
	return printJSON(st)
}

func runWireless(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-harmony wireless", flag.ContinueOnError)
	serial := fs.String("serial", "", "USB HarmonyOS UDID")
	port := fs.Int("port", 5555, "Wireless HDC TCP port")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	mgr := newDefaultManager()
	ep, err := mgr.EnableWirelessHDC(ctx, *serial, *port)
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-harmony wireless: %v\n", err)
		return 1
	}
	return printJSON(map[string]any{"ok": true, "endpoint": ep})
}

func runScreenshot(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-harmony screenshot", flag.ContinueOnError)
	serial := fs.String("serial", "", "HarmonyOS UDID")
	outPath := fs.String("out", "screenshot.jpg", "Output image path")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	mgr := newDefaultManager()
	raw, mime, err := mgr.Screenshot(ctx, *serial)
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-harmony screenshot: %v\n", err)
		return 1
	}
	if err := os.WriteFile(*outPath, raw, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "aero-harmony screenshot: %v\n", err)
		return 1
	}
	fmt.Printf("saved %d bytes (%s) -> %s\n", len(raw), mime, *outPath)
	return 0
}

func runUITree(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-harmony ui-tree", flag.ContinueOnError)
	serial := fs.String("serial", "", "HarmonyOS UDID")
	jsonOut := fs.Bool("json", false, "Emit full JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	mgr := newDefaultManager()
	tree, err := mgr.DumpUI(ctx, *serial)
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-harmony ui-tree: %v\n", err)
		return 1
	}
	if *jsonOut {
		return printJSON(tree)
	}
	fmt.Printf("snapshot=%s source=%s size=%dx%d elements=%d\n",
		tree.SnapshotID, tree.DumpSource, tree.Width, tree.Height, len(tree.CompactElements))
	for _, el := range tree.CompactElements {
		label := el.Text
		if label == "" {
			label = el.ContentDesc
		}
		if label == "" {
			label = el.ResourceID
		}
		fmt.Printf("  %-5s  (%4d,%4d)  %-22s  %s\n", el.Ref, el.CenterX, el.CenterY, el.ClassName, label)
	}
	return 0
}

func runTap(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-harmony tap", flag.ContinueOnError)
	serial := fs.String("serial", "", "HarmonyOS UDID")
	snap := fs.String("snapshot", "", "Expected snapshotId guard (aborts with STALE_SNAPSHOT if screen changed)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	pos := fs.Args()
	mgr := newDefaultManager()
	if len(pos) == 1 && (strings.HasPrefix(pos[0], "#") || strings.HasPrefix(pos[0], "@") || strings.HasPrefix(strings.ToUpper(pos[0]), "E")) {
		el, err := mgr.TapRef(ctx, *serial, pos[0], *snap)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-harmony tap: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"ok": true, "tapped": el})
	}
	if len(pos) != 2 {
		fmt.Fprintln(os.Stderr, "usage: aero-harmony tap [--serial <id>] [--snapshot <snap>] <#E1 | x y>")
		return 2
	}
	x, err1 := strconv.Atoi(pos[0])
	y, err2 := strconv.Atoi(pos[1])
	if err1 != nil || err2 != nil {
		fmt.Fprintln(os.Stderr, "aero-harmony tap: x and y must be integers")
		return 2
	}
	res, err := mgr.ExecuteAction(ctx, protocol.AutomationActionPayload{
		Serial: *serial,
		Action: protocol.AutomationActionTap,
		X:      x,
		Y:      y,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-harmony tap: %v\n", err)
		return 1
	}
	return printJSON(map[string]any{"ok": true, "message": res.Message})
}

func runSwipe(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-harmony swipe", flag.ContinueOnError)
	serial := fs.String("serial", "", "HarmonyOS UDID")
	dur := fs.Int("duration", 350, "Swipe duration in ms")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	pos := fs.Args()
	if len(pos) != 4 {
		fmt.Fprintln(os.Stderr, "usage: aero-harmony swipe [--serial <id>] [--duration 350] <x1> <y1> <x2> <y2>")
		return 2
	}
	vals := make([]int, 4)
	for i, s := range pos {
		v, err := strconv.Atoi(s)
		if err != nil {
			fmt.Fprintln(os.Stderr, "aero-harmony swipe: coordinates must be integers")
			return 2
		}
		vals[i] = v
	}
	mgr := newDefaultManager()
	res, err := mgr.ExecuteAction(ctx, protocol.AutomationActionPayload{
		Serial:     *serial,
		Action:     protocol.AutomationActionSwipe,
		X:          vals[0],
		Y:          vals[1],
		EndX:       vals[2],
		EndY:       vals[3],
		DurationMs: *dur,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-harmony swipe: %v\n", err)
		return 1
	}
	return printJSON(map[string]any{"ok": true, "message": res.Message})
}

func runInput(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-harmony input", flag.ContinueOnError)
	serial := fs.String("serial", "", "HarmonyOS UDID")
	ref := fs.String("ref", "", "Optional compact element ref (#E1) to focus first")
	snap := fs.String("snapshot", "", "Optional snapshotId guard")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	text := strings.Join(fs.Args(), " ")
	if strings.TrimSpace(text) == "" {
		fmt.Fprintln(os.Stderr, "usage: aero-harmony input [--serial <id>] [--ref #E1] [--snapshot <snap>] <text>")
		return 2
	}
	mgr := newDefaultManager()
	if err := mgr.InputRef(ctx, *serial, *ref, *snap, text); err != nil {
		fmt.Fprintf(os.Stderr, "aero-harmony input: %v\n", err)
		return 1
	}
	return printJSON(map[string]any{"ok": true})
}

func runKey(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-harmony key", flag.ContinueOnError)
	serial := fs.String("serial", "", "HarmonyOS UDID")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: aero-harmony key [--serial <id>] <home|back|recents|enter|delete|power|volume_up|volume_down|mute>")
		return 2
	}
	mgr := newDefaultManager()
	if err := mgr.PressNamedKey(ctx, *serial, fs.Arg(0)); err != nil {
		fmt.Fprintf(os.Stderr, "aero-harmony key: %v\n", err)
		return 1
	}
	return printJSON(map[string]any{"ok": true, "key": fs.Arg(0)})
}

func runApp(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: aero-harmony app <ls|install|launch|stop|uninstall|clear> ...")
		return 2
	}
	sub := strings.ToLower(args[0])
	fs := flag.NewFlagSet("aero-harmony app "+sub, flag.ContinueOnError)
	serial := fs.String("serial", "", "HarmonyOS UDID")
	includeSys := fs.Bool("system", false, "Include com.ohos.* system bundles")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	mgr := newDefaultManager()
	switch sub {
	case "ls", "list":
		apps, err := mgr.ListApps(ctx, *serial, *includeSys)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-harmony app ls: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"apps": apps, "count": len(apps)})
	case "install":
		if fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: aero-harmony app install [--serial <id>] <file.hap|file.app|dir>")
			return 2
		}
		if err := mgr.InstallApp(ctx, *serial, fs.Arg(0)); err != nil {
			fmt.Fprintf(os.Stderr, "aero-harmony app install: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"ok": true})
	case "launch", "start":
		if fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: aero-harmony app launch [--serial <id>] <bundleName>")
			return 2
		}
		if err := mgr.LaunchApp(ctx, *serial, fs.Arg(0)); err != nil {
			fmt.Fprintf(os.Stderr, "aero-harmony app launch: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"ok": true})
	case "stop", "terminate":
		if fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: aero-harmony app stop [--serial <id>] <bundleName>")
			return 2
		}
		if err := mgr.StopApp(ctx, *serial, fs.Arg(0)); err != nil {
			fmt.Fprintf(os.Stderr, "aero-harmony app stop: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"ok": true})
	case "uninstall", "rm":
		if fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: aero-harmony app uninstall [--serial <id>] <bundleName>")
			return 2
		}
		if err := mgr.UninstallApp(ctx, *serial, fs.Arg(0)); err != nil {
			fmt.Fprintf(os.Stderr, "aero-harmony app uninstall: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"ok": true})
	case "clear":
		if fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: aero-harmony app clear [--serial <id>] <bundleName>")
			return 2
		}
		if err := mgr.ClearAppData(ctx, *serial, fs.Arg(0)); err != nil {
			fmt.Fprintf(os.Stderr, "aero-harmony app clear: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"ok": true})
	default:
		fmt.Fprintf(os.Stderr, "aero-harmony app: unknown subcommand %q\n", sub)
		return 2
	}
}

func runLogs(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("aero-harmony logs", flag.ContinueOnError)
	serial := fs.String("serial", "", "HarmonyOS UDID")
	lines := fs.Int("lines", 120, "Maximum hilog lines to return")
	filter := fs.String("filter", "", "Optional substring/tag filter")
	jsonOut := fs.Bool("json", false, "Emit JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	mgr := newDefaultManager()
	out, err := mgr.DumpLogs(ctx, *serial, *lines, *filter)
	if err != nil {
		fmt.Fprintf(os.Stderr, "aero-harmony logs: %v\n", err)
		return 1
	}
	if *jsonOut {
		return printJSON(map[string]any{"lines": out, "count": len(out)})
	}
	for _, l := range out {
		fmt.Println(l)
	}
	return 0
}

func runFile(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: aero-harmony file <ls|push|pull> ...")
		return 2
	}
	sub := strings.ToLower(args[0])
	fs := flag.NewFlagSet("aero-harmony file "+sub, flag.ContinueOnError)
	serial := fs.String("serial", "", "HarmonyOS UDID")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	mgr := newDefaultManager()
	switch sub {
	case "ls", "list":
		dir := harmony.DefaultRemoteDownloadDir
		if fs.NArg() >= 1 {
			dir = fs.Arg(0)
		}
		entries, err := mgr.ListFiles(ctx, *serial, dir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-harmony file ls: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"entries": entries, "count": len(entries)})
	case "push":
		if fs.NArg() < 1 {
			fmt.Fprintln(os.Stderr, "usage: aero-harmony file push [--serial <id>] <localPath> [remoteDir]")
			return 2
		}
		targetDir := harmony.DefaultRemoteDownloadDir
		if fs.NArg() >= 2 {
			targetDir = fs.Arg(1)
		}
		res, err := mgr.PushFile(ctx, *serial, fs.Arg(0), targetDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-harmony file push: %v\n", err)
			return 1
		}
		return printJSON(res)
	case "pull":
		if fs.NArg() != 2 {
			fmt.Fprintln(os.Stderr, "usage: aero-harmony file pull [--serial <id>] <remotePath> <localOutPath>")
			return 2
		}
		raw, err := mgr.PullFile(ctx, *serial, fs.Arg(0))
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-harmony file pull: %v\n", err)
			return 1
		}
		if err := os.WriteFile(fs.Arg(1), raw, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "aero-harmony file pull: %v\n", err)
			return 1
		}
		fmt.Printf("pulled %d bytes -> %s\n", len(raw), fs.Arg(1))
		return 0
	default:
		fmt.Fprintf(os.Stderr, "aero-harmony file: unknown subcommand %q\n", sub)
		return 2
	}
}

func runWebView(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: aero-harmony webview <ls|eval> ...")
		return 2
	}
	sub := strings.ToLower(args[0])
	fs := flag.NewFlagSet("aero-harmony webview "+sub, flag.ContinueOnError)
	serial := fs.String("serial", "", "HarmonyOS UDID")
	socket := fs.String("socket", "", "ArkWeb DevTools abstract socket name (optional)")
	target := fs.String("target", "", "CDP target page ID (optional)")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	mgr := newDefaultManager()
	switch sub {
	case "ls", "list":
		list, err := mgr.ListWebViews(ctx, *serial)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-harmony webview ls: %v\n", err)
			return 1
		}
		return printJSON(map[string]any{"webviews": list, "count": len(list)})
	case "eval":
		expr := strings.Join(fs.Args(), " ")
		if strings.TrimSpace(expr) == "" {
			fmt.Fprintln(os.Stderr, "usage: aero-harmony webview eval [--serial <id>] [--socket <sock>] [--target <id>] <jsExpression>")
			return 2
		}
		res, err := mgr.EvalWebView(ctx, *serial, *socket, *target, expr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aero-harmony webview eval: %v\n", err)
			return 1
		}
		return printJSON(res)
	default:
		fmt.Fprintf(os.Stderr, "aero-harmony webview: unknown subcommand %q\n", sub)
		return 2
	}
}

func printJSON(v any) int {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		fmt.Fprintf(os.Stderr, "encode json: %v\n", err)
		return 1
	}
	return 0
}

func openBrowser(urlStr string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", urlStr)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", urlStr)
	default:
		cmd = exec.Command("xdg-open", urlStr)
	}
	_ = cmd.Start()
}

func printUsage() {
	fmt.Printf(`aero-harmony %s — Pure-Go HarmonyOS NEXT (API 12+) Control Engine, Multi-Tab Remote & Built-in MCP Server

Usage:
  aero-harmony up [--listen 127.0.0.1:8787] [--no-open]   Start multi-tab Web Remote, ArkUI/ArkWeb Inspector & HTTP MCP
  aero-harmony mcp [--direct]                              Run stdio MCP Server (auto-shares running 'up' pool)
  aero-harmony mcp install --client <cursor|claude-code|codex|antigravity|trae|trae-cn|windsurf|vscode|cline|roo-code|kiro|gemini-cli|qwen-code|opencode|cherry-studio|print> [--npx]
  aero-harmony skill install --target <codex|claude-code|antigravity|cursor|trae|windsurf|gemini-cli|qwen-code|opencode|agents|dir>

Device & Automation CLI:
  aero-harmony doctor [--json]                             Diagnose hdc, DevEco SDK, USB trust & uitest daemon
  aero-harmony devices [--json]                            List connected HarmonyOS NEXT devices
  aero-harmony status [--serial <id>]                      Inspect active daemon/CLI engine & device telemetry
  aero-harmony wireless [--serial <id>] [--port 5555]      Switch USB HarmonyOS device to Wi-Fi TCP/IP HDC
  aero-harmony screenshot [--out screen.jpg]               Capture screen JPEG
  aero-harmony ui-tree [--json]                            Dump compact #E1 ArkUI tree with snapshotId guard
  aero-harmony tap [--snapshot <snap>] <#E1 | x y>         Tap #E1 ref (with popup guard) or coordinates
  aero-harmony swipe <x1> <y1> <x2> <y2>                   Perform touch swipe
  aero-harmony input [--ref #E1] <text>                    Inject UTF-8 / Chinese text
  aero-harmony key <home|back|recents|enter|power|...>     Press HarmonyOS system key
  aero-harmony app <ls|install|launch|stop|uninstall|clear> Manage .hap / .hsp / multi-module .app bundles
  aero-harmony logs [--lines 120] [--filter <text>]        Dump HarmonyOS hilog
  aero-harmony file <ls|push|pull>                         Browse & transfer files safely over hdc
  aero-harmony webview <ls|eval>                           Inspect & evaluate JS inside HarmonyOS ArkWeb (CDP)
`, version)
}
