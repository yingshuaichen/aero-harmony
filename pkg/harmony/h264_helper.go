package harmony

import (
	"bufio"
	"bytes"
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
// Handles both separated SPS/PPS packets and combined SPS+PPS+IDR Access Units seamlessly so
// WebCodecs decoders always receive a complete merged SPS+PPS config frame prior to keyframes.
func PumpLengthPrefixedH264(ctx context.Context, r io.Reader, sendFrame func(frame []byte) error) error {
	br := bufio.NewReaderSize(r, 256*1024)
	var lenBuf [4]byte
	var cachedSPS, cachedPPS, lastEmittedConfig []byte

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

		tsUs := uint64(time.Now().UnixMicro())
		nalus := splitAnnexBNALUs(payload)
		if len(nalus) == 0 {
			ft := classifyAnnexBFrameType(payload)
			if err := sendFrame(protocol.EncodeVideoFrame(ft, 0, tsUs, payload)); err != nil {
				return err
			}
			continue
		}

		var videoBuf bytes.Buffer
		hasIDR := false
		hasNonConfig := false
		configUpdated := false

		for _, nalu := range nalus {
			nt := annexBNALType(nalu)
			switch nt {
			case 7: // SPS
				if !bytes.Equal(cachedSPS, nalu) {
					cachedSPS = bytes.Clone(nalu)
					configUpdated = true
				}
			case 8: // PPS
				if !bytes.Equal(cachedPPS, nalu) {
					cachedPPS = bytes.Clone(nalu)
					configUpdated = true
				}
			case 5: // IDR slice
				hasIDR = true
				hasNonConfig = true
				videoBuf.Write(nalu)
			default:
				hasNonConfig = true
				videoBuf.Write(nalu)
			}
		}

		if len(cachedSPS) > 0 && len(cachedPPS) > 0 {
			mergedCfg := make([]byte, 0, len(cachedSPS)+len(cachedPPS))
			mergedCfg = append(mergedCfg, cachedSPS...)
			mergedCfg = append(mergedCfg, cachedPPS...)
			if configUpdated || !bytes.Equal(lastEmittedConfig, mergedCfg) {
				lastEmittedConfig = mergedCfg
				if err := sendFrame(protocol.EncodeVideoFrame(protocol.FrameVideoConfig, 0, tsUs, mergedCfg)); err != nil {
					return err
				}
			}
		} else if len(cachedSPS) > 0 && hasIDR && !bytes.Equal(lastEmittedConfig, cachedSPS) {
			// Fallback when stream omits PPS before first IDR: emit SPS so downstream isn't starved.
			lastEmittedConfig = bytes.Clone(cachedSPS)
			if err := sendFrame(protocol.EncodeVideoFrame(protocol.FrameVideoConfig, 0, tsUs, cachedSPS)); err != nil {
				return err
			}
		} else if !hasNonConfig {
			// Wait for PPS to pair with SPS before emitting merged VideoConfig.
			continue
		}

		if hasNonConfig && videoBuf.Len() > 0 {
			ft := protocol.FrameVideoPFrame
			if hasIDR {
				ft = protocol.FrameVideoKeyframe
			}
			if err := sendFrame(protocol.EncodeVideoFrame(ft, 0, tsUs, videoBuf.Bytes())); err != nil {
				return err
			}
		}
	}
}

func splitAnnexBNALUs(annexB []byte) [][]byte {
	var starts []int
	for i := 0; i < len(annexB)-3; i++ {
		if annexB[i] == 0 && annexB[i+1] == 0 {
			if annexB[i+2] == 1 {
				starts = append(starts, i)
				i += 2
			} else if i+3 < len(annexB) && annexB[i+2] == 0 && annexB[i+3] == 1 {
				starts = append(starts, i)
				i += 3
			}
		}
	}
	if len(starts) == 0 {
		return nil
	}
	out := make([][]byte, 0, len(starts))
	for i, st := range starts {
		end := len(annexB)
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		if end > st {
			out = append(out, annexB[st:end])
		}
	}
	return out
}

func annexBNALType(nalu []byte) byte {
	if len(nalu) >= 4 && nalu[0] == 0 && nalu[1] == 0 && nalu[2] == 1 {
		return nalu[3] & 0x1f
	}
	if len(nalu) >= 5 && nalu[0] == 0 && nalu[1] == 0 && nalu[2] == 0 && nalu[3] == 1 {
		return nalu[4] & 0x1f
	}
	return 0
}

func classifyAnnexBFrameType(annexB []byte) protocol.FrameType {
	hasConfig := false
	hasIDR := false
	for _, nalu := range splitAnnexBNALUs(annexB) {
		switch annexBNALType(nalu) {
		case 7, 8:
			hasConfig = true
		case 5:
			hasIDR = true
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
