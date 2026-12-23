package harmony

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

// DaemonStreamOptions configures `uitest start-daemon` push-mode screen capture (`startCaptureScreen`).
type DaemonStreamOptions struct {
	Scale       float64       // 0.25..1.0 scale hint sent to startCaptureScreen (defaults to 0.7)
	DialTimeout time.Duration // defaults to 800ms
	ReadTimeout time.Duration // per-frame idle deadline (defaults to 3s)
}

// StreamDaemonScreen opens a dedicated TCP connection to the forwarded `uitest start-daemon` port (`addr`),
// starts OpenHarmony push-mode screen capture (`Captures` / `startCaptureScreen`), and delivers validated
// JPEG frames to `onFrame` with zero per-frame `hdc` process spawning or `/data/local/tmp` disk I/O.
// Returns when `ctx` is canceled, `onFrame` returns an error, or the daemon stream terminates.
func StreamDaemonScreen(
	ctx context.Context,
	addr string,
	opts DaemonStreamOptions,
	onFrame func(jpegBytes []byte) error,
) error {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ErrDaemonUnavailable
	}
	if onFrame == nil {
		return errors.New("harmony daemon stream: onFrame callback must not be nil")
	}
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = 800 * time.Millisecond
	}
	readTimeout := opts.ReadTimeout
	if readTimeout <= 0 {
		readTimeout = 30 * time.Second
	}
	scale := opts.Scale
	if scale <= 0 || scale > 1.0 {
		scale = 0.7
	}

	dialer := &net.Dialer{Timeout: dialTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("%w: stream dial %s: %v", ErrDaemonUnavailable, addr, err)
	}
	defer func() {
		// Best-effort graceful stopCaptureScreen before closing socket.
		stopReq := UITestRPCRequest{
			Module:    "com.ohos.devicetest.hypiumApiHelper",
			Method:    "Captures",
			Params:    map[string]any{"api": "stopCaptureScreen"},
			RequestID: "ah_stream_stop",
		}
		if body, mErr := json.Marshal(stopReq); mErr == nil {
			if frame, fErr := EncodeUITestRPCFrame(2, body); fErr == nil {
				_ = conn.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
				_, _ = conn.Write(frame)
			}
		}
		_ = conn.Close()
	}()

	// Unblock any pending Read promptly when ctx cancels without closing conn prematurely,
	// allowing the defer above to transmit graceful stopCaptureScreen before closing.
	doneCancel := make(chan struct{})
	defer close(doneCancel)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.SetReadDeadline(time.Now())
		case <-doneCancel:
		}
	}()

	startReq := UITestRPCRequest{
		Module: "com.ohos.devicetest.hypiumApiHelper",
		Method: "Captures",
		Params: map[string]any{
			"api":   "startCaptureScreen",
			"scale": scale,
		},
		RequestID: "ah_stream_start",
	}
	body, err := json.Marshal(startReq)
	if err != nil {
		return err
	}
	frame, err := EncodeUITestRPCFrame(2, body)
	if err != nil {
		return err
	}
	_ = conn.SetWriteDeadline(time.Now().Add(1500 * time.Millisecond))
	if _, err := conn.Write(frame); err != nil {
		return fmt.Errorf("harmony daemon stream write startCaptureScreen: %w", err)
	}

	reader := bufio.NewReaderSize(conn, 256*1024)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
		_, payload, rErr := DecodeUITestRPCFrame(reader)
		if rErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("harmony daemon stream read: %w", rErr)
		}

		jpegBytes, ok, errMsg := extractDaemonStreamJPEG(payload)
		if errMsg != "" {
			return fmt.Errorf("harmony daemon stream rejected: %s", errMsg)
		}
		if !ok {
			// Skip initial ACK frame (e.g. `{"result":"ok"}`) without failing.
			continue
		}
		if err := onFrame(jpegBytes); err != nil {
			return err
		}
	}
}

func extractDaemonStreamJPEG(payload []byte) (jpegBytes []byte, ok bool, errMsg string) {
	if len(payload) < 4 {
		return nil, false, ""
	}
	// Fast path: raw binary JPEG payload (SOI FF D8 .. EOI FF D9) directly inside RPC frame.
	if soi := bytes.Index(payload, []byte{0xff, 0xd8}); soi >= 0 {
		if eoi := bytes.LastIndex(payload, []byte{0xff, 0xd9}); eoi > soi {
			return bytes.Clone(payload[soi : eoi+2]), true, ""
		}
	}

	// JSON envelope path: check for RPC error/exception or base64-encoded JPEG string.
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var resp UITestRPCResponse
		if json.Unmarshal(trimmed, &resp) == nil {
			if resp.Exception != nil && (resp.Exception.Code != 0 || resp.Exception.Message != "") {
				return nil, false, fmt.Sprintf("exception %d: %s", resp.Exception.Code, resp.Exception.Message)
			}
			if strings.TrimSpace(resp.Error) != "" {
				return nil, false, strings.TrimSpace(resp.Error)
			}
			resTrim := bytes.TrimSpace(resp.Result)
			if len(resTrim) > 16 && resTrim[0] == '"' {
				var b64 string
				if json.Unmarshal(resTrim, &b64) == nil {
					if raw, dErr := base64.StdEncoding.DecodeString(strings.TrimSpace(b64)); dErr == nil {
						if soi := bytes.Index(raw, []byte{0xff, 0xd8}); soi >= 0 {
							if eoi := bytes.LastIndex(raw, []byte{0xff, 0xd9}); eoi > soi {
								return raw[soi : eoi+2], true, ""
							}
						}
					}
				}
			}
		}
	}
	return nil, false, ""
}
