package harmony

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/yingshuaichen/aero-harmony/pkg/protocol"
)

const maxH264NALUBytes = 8 << 20 // 8 MiB safety cap per Access Unit

// ResolveH264HelperBinary locates an optional external AVScreenCapture H.264 Annex-B helper
// configured via `AERO_HARMONY_H264_HELPER`. When unset, aero-harmony uses zero-install
// uitest daemon streaming / snapshot_display automatically.
func ResolveH264HelperBinary() string {
	cand := strings.TrimSpace(os.Getenv("AERO_HARMONY_H264_HELPER"))
	if cand != "" && isExecutableFile(cand) {
		return cand
	}
	return ""
}

// StreamExternalH264Helper launches an optional external H.264 Annex-B helper (`<helper> --serial <udid>`)
// that emits length-prefixed frames (`[uint32 BE byteLen][Annex-B NALU payload]`) on stdout,
// forwarding SPS/PPS (`0x01`), IDR keyframes (`0x02`), and P-frames (`0x03`) directly to `sendFrame`.
func StreamExternalH264Helper(
	ctx context.Context,
	helperPath string,
	serial string,
	quality protocol.QualityConfig,
	sendFrame func(frame []byte) error,
) error {
	if !isExecutableFile(helperPath) {
		return fmt.Errorf("harmony h264 helper not executable: %q", helperPath)
	}
	if err := ValidateUDID(serial); err != nil {
		return err
	}
	if sendFrame == nil {
		return errors.New("harmony h264 helper: sendFrame must not be nil")
	}

	args := []string{"--serial", serial}
	if quality.MaxSize > 0 {
		args = append(args, "--max-size", fmt.Sprintf("%d", quality.MaxSize))
	}
	if quality.MaxFPS > 0 {
		args = append(args, "--fps", fmt.Sprintf("%d", quality.MaxFPS))
	}
	if quality.BitRate > 0 {
		args = append(args, "--bitrate", fmt.Sprintf("%d", quality.BitRate))
	}

	cmd := exec.CommandContext(ctx, helperPath, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}()

	return PumpLengthPrefixedH264(ctx, stdout, sendFrame)
}

// PumpLengthPrefixedH264 reads `[uint32 BE len][Annex-B H.264 NALU]` units from r and encodes
// them into aero-harmony 12-byte wire frames (`FrameVideoConfig`, `FrameVideoKeyframe`, `FrameVideoPFrame`).
func PumpLengthPrefixedH264(ctx context.Context, r io.Reader, sendFrame func(frame []byte) error) error {
	br := bufio.NewReaderSize(r, 256*1024)
	var lenBuf [4]byte
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := io.ReadFull(br, lenBuf[:]); err != nil {
			return err
		}
		n := binary.BigEndian.Uint32(lenBuf[:])
		if n == 0 || n > maxH264NALUBytes {
			return fmt.Errorf("harmony h264 helper: invalid NALU length %d", n)
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(br, payload); err != nil {
			return err
		}

		frameType := classifyAnnexBFrameType(payload)
		tsUs := uint64(time.Now().UnixMicro())
		if err := sendFrame(protocol.EncodeVideoFrame(frameType, 0, tsUs, payload)); err != nil {
			return err
		}
	}
}

func classifyAnnexBFrameType(annexB []byte) protocol.FrameType {
	hasConfig := false
	hasIDR := false
	for i := 0; i < len(annexB)-3; i++ {
		if annexB[i] == 0 && annexB[i+1] == 0 {
			var naluIdx int
			if annexB[i+2] == 1 {
				naluIdx = i + 3
			} else if i+4 < len(annexB) && annexB[i+2] == 0 && annexB[i+3] == 1 {
				naluIdx = i + 4
			} else {
				continue
			}
			if naluIdx < len(annexB) {
				nalType := annexB[naluIdx] & 0x1f
				switch nalType {
				case 7, 8: // SPS / PPS
					hasConfig = true
				case 5: // IDR keyframe
					hasIDR = true
				}
			}
		}
	}
	if hasIDR {
		return protocol.FrameVideoKeyframe
	}
	if hasConfig {
		return protocol.FrameVideoConfig
	}
	return protocol.FrameVideoPFrame
}
