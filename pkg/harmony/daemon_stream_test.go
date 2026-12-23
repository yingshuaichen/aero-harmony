package harmony

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yingshuaichen/aero-harmony/pkg/protocol"
)

func makeTinyTestJPEG(t *testing.T, r, g, b uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 70}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func TestStreamDaemonScreen_DeliversRawJPEGFramesAndStopsCleanly(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	frame1 := makeTinyTestJPEG(t, 255, 0, 0)
	frame2 := makeTinyTestJPEG(t, 0, 255, 0)

	go func() {
		conn, aErr := ln.Accept()
		if aErr != nil {
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		_, payload, rErr := DecodeUITestRPCFrame(br)
		if rErr != nil {
			return
		}
		var req UITestRPCRequest
		_ = json.Unmarshal(payload, &req)
		if req.Method != "Captures" {
			return
		}
		// First send JSON ack, then two raw JPEG frames
		ack, _ := EncodeUITestRPCFrame(2, []byte(`{"result":"started"}`))
		_, _ = conn.Write(ack)
		f1, _ := EncodeUITestRPCFrame(2, frame1)
		_, _ = conn.Write(f1)
		f2, _ := EncodeUITestRPCFrame(2, frame2)
		_, _ = conn.Write(f2)
		time.Sleep(300 * time.Millisecond)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	var count atomic.Int32
	err = StreamDaemonScreen(ctx, ln.Addr().String(), DaemonStreamOptions{Scale: 0.75}, func(jpegBytes []byte) error {
		if len(jpegBytes) < 10 || jpegBytes[0] != 0xff || jpegBytes[1] != 0xd8 {
			t.Errorf("invalid JPEG header: %x", jpegBytes[:2])
		}
		if count.Add(1) >= 2 {
			cancel()
		}
		return nil
	})
	if count.Load() != 2 {
		t.Fatalf("expected 2 streamed JPEG frames, got %d (err=%v)", count.Load(), err)
	}
}

func TestPumpLengthPrefixedH264_ClassifiesSPSIDRAndPFrame(t *testing.T) {
	var stream bytes.Buffer
	writeUnit := func(nalu []byte) {
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], uint32(len(nalu)))
		stream.Write(hdr[:])
		stream.Write(nalu)
	}
	writeUnit([]byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0xe0, 0x1f}) // SPS
	writeUnit([]byte{0x00, 0x00, 0x00, 0x01, 0x65, 0x88, 0x84})       // IDR
	writeUnit([]byte{0x00, 0x00, 0x00, 0x01, 0x41, 0x9a, 0x22})       // P-frame

	var types []protocol.FrameType
	_ = PumpLengthPrefixedH264(context.Background(), &stream, func(frame []byte) error {
		hdr, _, err := protocol.DecodeFrame(frame)
		if err != nil {
			t.Fatalf("DecodeFrame: %v", err)
		}
		types = append(types, hdr.Type)
		return nil
	})
	if len(types) != 3 || types[0] != protocol.FrameVideoConfig || types[1] != protocol.FrameVideoKeyframe || types[2] != protocol.FrameVideoPFrame {
		t.Fatalf("unexpected H.264 frame classification: %+v", types)
	}
}

func TestPumpLengthPrefixedH264_SplitsCombinedSPSPPSIDRAccessUnit(t *testing.T) {
	var stream bytes.Buffer
	writeUnit := func(nalu []byte) {
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], uint32(len(nalu)))
		stream.Write(hdr[:])
		stream.Write(nalu)
	}
	// Combined SPS(7) + PPS(8) + IDR(5) in a single Access Unit (typical hardware encoder output)
	combined := []byte{
		0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0xe0, 0x1f,
		0x00, 0x00, 0x00, 0x01, 0x68, 0xce, 0x38, 0x80,
		0x00, 0x00, 0x00, 0x01, 0x65, 0x88, 0x84,
	}
	writeUnit(combined)
	writeUnit([]byte{0x00, 0x00, 0x00, 0x01, 0x41, 0x9a, 0x22})

	var types []protocol.FrameType
	_ = PumpLengthPrefixedH264(context.Background(), &stream, func(frame []byte) error {
		hdr, _, err := protocol.DecodeFrame(frame)
		if err != nil {
			t.Fatalf("DecodeFrame: %v", err)
		}
		types = append(types, hdr.Type)
		return nil
	})
	if len(types) != 3 || types[0] != protocol.FrameVideoConfig || types[1] != protocol.FrameVideoKeyframe || types[2] != protocol.FrameVideoPFrame {
		t.Fatalf("expected [VideoConfig, Keyframe, PFrame] from combined AU, got %+v", types)
	}
}
