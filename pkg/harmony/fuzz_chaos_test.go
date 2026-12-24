package harmony

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- Go Native Fuzz Targets ---

func FuzzDecodeUITestRPCFrame(f *testing.F) {
	frame1, _ := EncodeUITestRPCFrame(1, []byte(`{"request_id":"ah_1","result":"Driver#1"}`))
	frame2, _ := EncodeUITestRPCFrame(2, []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 0xff, 0xd9})
	frame3, _ := EncodeUITestRPCFrame(3, []byte(`{"exception":{"code":17000001,"message":"denied"}}`))

	f.Add(frame1)
	f.Add(frame2)
	f.Add(frame3)
	f.Add([]byte(uitestFrameHead))
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 256*1024 {
			return
		}
		sid, payload, err := DecodeUITestRPCFrame(bufio.NewReader(bytes.NewReader(data)))
		if err == nil {
			reencoded, encErr := EncodeUITestRPCFrame(sid, payload)
			if encErr != nil {
				t.Fatalf("EncodeUITestRPCFrame round-trip error: %v", encErr)
			}
			sid2, payload2, decErr := DecodeUITestRPCFrame(bufio.NewReader(bytes.NewReader(reencoded)))
			if decErr != nil || sid2 != sid || !bytes.Equal(payload2, payload) {
				t.Fatalf("UITestRPCFrame round-trip mismatch")
			}
			_, _, _ = extractDaemonStreamJPEG(payload)
		}
		_, _, _ = extractDaemonStreamJPEG(data)
	})
}

func FuzzPumpLengthPrefixedH264(f *testing.F) {
	var wire bytes.Buffer
	appendNALU := func(nalu []byte) {
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(nalu)))
		wire.Write(lenBuf[:])
		wire.Write(nalu)
	}
	sps := []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0x00, 0x1e, 0xab, 0x40}
	pps := []byte{0x00, 0x00, 0x00, 0x01, 0x68, 0xce, 0x3c, 0x80}
	idr := []byte{0x00, 0x00, 0x00, 0x01, 0x65, 0x88, 0x84, 0x01, 0x02}
	pf := []byte{0x00, 0x00, 0x01, 0x41, 0x9a, 0x02, 0x03}

	appendNALU(sps)
	appendNALU(pps)
	appendNALU(idr)
	appendNALU(pf)
	appendNALU(append(append(bytes.Clone(sps), pps...), idr...))

	f.Add(wire.Bytes())
	f.Add(append(bytes.Clone(sps), idr...))
	f.Add([]byte{0x00, 0x00, 0x00, 0x04, 0x00, 0x00, 0x01, 0x65})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 256*1024 {
			return
		}
		frames := 0
		_ = PumpLengthPrefixedH264(context.Background(), bytes.NewReader(data), func(_ []byte) error {
			frames++
			if frames >= 64 {
				return io.EOF
			}
			return nil
		})
		nalus := splitAnnexBNALUs(data)
		for _, n := range nalus {
			_ = annexBNALType(n)
		}
		_ = classifyAnnexBFrameType(data)
	})
}

func FuzzParseHarmonyUITestJSON(f *testing.F) {
	seedJSON := []byte(`{"attributes":{"bundleName":"com.example.shop","abilityName":"EntryAbility","type":"root","bounds":"[0,0][1260,2720]"},"children":[{"attributes":{"type":"Button","id":"btn_buy","text":"立即购买","description":"Buy Now","clickable":"true","enabled":"true","bounds":"[60,2100][1200,2240]"}}]}`)
	f.Add(seedJSON)
	f.Add([]byte(`prefix noise {"attributes":{"type":"Column","bounds":"[0,0][100,100]"}} trailing`))
	f.Add([]byte(`{}`))
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 256*1024 {
			return
		}
		_, _ = ParseHarmonyUITestJSON("HM-FUZZ", data, 1260, 2720)
	})
}

func FuzzParseHarmonyCLIOutputs(f *testing.F) {
	f.Add("1234567890ABCDEF\tUSB\tConnected\tlocalhost\thdc\n192.168.1.50:5555\tTCP\tConnected\n[Empty]\n")
	f.Add("const.product.brand = HUAWEI\nconst.product.model = Mate 70 Pro\nconst.ohos.apiversion = 14\nconst.ohos.fullname = OpenHarmony-5.0.1\n")
	f.Add("ActiveMode: 1260x2720, refreshRate=120Hz\nCapacity: 88\nTemperature: 325\n")
	f.Add("inet 192.168.10.22/24 brd 192.168.10.255 scope global wlan0\n")
	f.Add("com.example.demo\ncom.ohos.systemui\n\"mainAbility\": \"EntryAbility\"\n")
	f.Add("/data/local/tmp/Download/test.hap")
	f.Add("../etc/passwd")
	f.Add("")

	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 128*1024 {
			return
		}
		_ = ParseListTargets(raw)
		props := ParseHarmonyParams(raw)
		_ = FormatHarmonyOSVersion(props, "HUAWEI")
		_, _, _ = ParseHarmonyResolution(raw)
		_, _, _ = ParseHarmonyBatteryInfo(raw)
		_, _ = ParseHarmonyWLANIP(raw)
		_ = ParseBundleDumpList(raw, true)
		_ = extractMainAbility(raw)
		_, _ = SanitizeRemoteFileName(raw)
		_, _ = ValidateRemoteTargetDir(raw, DefaultRemoteDownloadDir)
		_ = ValidateUDID(raw)
		_, _ = normalizeToJPEGBytes([]byte(raw))
	})
}

// --- Chaos / Concurrency / Disconnect Resilience Tests ---

func TestChaos_DaemonController_TruncatedRPCAndConcurrentClose(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	var connCount int
	var mu sync.Mutex
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			n := connCount
			connCount++
			mu.Unlock()
			go func(conn net.Conn, idx int) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				// Complete Driver.create handshake cleanly first.
				sid, _, err := DecodeUITestRPCFrame(br)
				if err != nil {
					return
				}
				hsReply, _ := EncodeUITestRPCFrame(sid, []byte(`{"request_id":"ah_1","result":"Driver#1"}`))
				_, _ = conn.Write(hsReply)

				// On next RPC, inject chaos: truncated frame / corrupt tail / oversized len / abrupt EOF.
				_, _, err = DecodeUITestRPCFrame(br)
				if err != nil {
					return
				}
				switch idx % 4 {
				case 0:
					// Abrupt EOF
					return
				case 1:
					// Truncated header
					_, _ = conn.Write([]byte("_uitest_rpc_mess"))
				case 2:
					// Oversized payload length (> 16 MiB)
					var buf bytes.Buffer
					buf.WriteString(uitestFrameHead)
					_ = binary.Write(&buf, binary.BigEndian, uint32(1))
					_ = binary.Write(&buf, binary.BigEndian, uint32(maxUITestRPCFrameSize+99))
					_, _ = conn.Write(buf.Bytes())
				case 3:
					// Valid JSON body with corrupted tail marker
					body := []byte(`{"result":"ok"}`)
					var buf bytes.Buffer
					buf.WriteString(uitestFrameHead)
					_ = binary.Write(&buf, binary.BigEndian, uint32(1))
					_ = binary.Write(&buf, binary.BigEndian, uint32(len(body)))
					buf.Write(body)
					buf.WriteString("_CORRUPTED_TAIL_MARKER___")
					_, _ = conn.Write(buf.Bytes())
				}
			}(c, n)
		}
	}()

	for round := 0; round < 6; round++ {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		dc, err := DialDaemonController(ctx, ln.Addr().String(), 500*time.Millisecond)
		if err != nil {
			cancel()
			t.Fatalf("round %d: DialDaemonController: %v", round, err)
		}

		// Fire concurrent RPC calls + concurrent Close() to verify race freedom and fast unblocking.
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				callCtx, cCancel := context.WithTimeout(ctx, 250*time.Millisecond)
				defer cCancel()
				switch idx % 3 {
				case 0:
					_ = dc.Tap(callCtx, 100, 200)
				case 1:
					_ = dc.Swipe(callCtx, 100, 500, 100, 100, 1200)
				case 2:
					_, _ = dc.DumpLayoutJSON(callCtx)
				}
			}(i)
		}
		time.Sleep(15 * time.Millisecond)
		_ = dc.Close()
		_ = dc.Close() // idempotent concurrent/double close
		wg.Wait()
		cancel()
	}
}

func TestChaos_StreamDaemonScreen_TruncatedAndCancel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				_, _, err := DecodeUITestRPCFrame(br)
				if err != nil {
					return
				}
				// Send ACK frame, one valid tiny JPEG frame, then truncated garbage and disconnect.
				ack, _ := EncodeUITestRPCFrame(2, []byte(`{"result":"ok"}`))
				_, _ = conn.Write(ack)
				jpg, _ := EncodeUITestRPCFrame(2, []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x04, 0xff, 0xd9})
				_, _ = conn.Write(jpg)
				_, _ = conn.Write([]byte("_uitest_rpc_message_head_\x00\x00\x00\x02\x00\x00\x04\x00trunc"))
			}(c)
		}
	}()

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			var got int
			_ = StreamDaemonScreen(ctx, ln.Addr().String(), DaemonStreamOptions{
				Scale:       0.7,
				DialTimeout: 300 * time.Millisecond,
				ReadTimeout: 300 * time.Millisecond,
			}, func(_ []byte) error {
				got++
				if idx%2 == 0 {
					cancel()
				}
				return nil
			})
		}(i)
	}
	wg.Wait()
}

func TestChaos_BoundedFrameQueue_RapidConcurrentPushPopClose(t *testing.T) {
	q := NewBoundedFrameQueue(2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	// 6 producers blasting frames concurrently
	for p := 0; p < 6; p++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				q.Push([]byte{byte(id), byte(i)})
			}
		}(p)
	}
	// 3 consumers popping concurrently
	for c := 0; c < 3; c++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if _, ok := q.Pop(ctx); !ok {
					return
				}
			}
		}()
	}
	time.Sleep(25 * time.Millisecond)
	q.Close()
	q.Close()
	cancel()
	wg.Wait()
}

type noopCLIRunner struct{}

func (noopCLIRunner) Run(_ context.Context, _ ...string) ([]byte, error) {
	return []byte("ok"), nil
}
func (noopCLIRunner) StartStream(_ context.Context, _ ...string) (io.ReadWriteCloser, error) {
	return nil, io.EOF
}

func TestChaos_HybridController_DaemonFailureFallbackConcurrent(t *testing.T) {
	// Start a daemon server that immediately dies on first RPC after handshake.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		if sid, _, err := DecodeUITestRPCFrame(br); err == nil {
			hs, _ := EncodeUITestRPCFrame(sid, []byte(`{"result":"Driver#1"}`))
			_, _ = c.Write(hs)
		}
		// Wait briefly then drop socket so in-flight calls fail over to CLIController.
		buf := make([]byte, 64)
		_, _ = c.Read(buf)
	}()

	dc, err := DialDaemonController(context.Background(), ln.Addr().String(), 500*time.Millisecond)
	if err != nil {
		t.Fatalf("DialDaemonController: %v", err)
	}
	cli := NewCLIController(NewClientWithRunner(noopCLIRunner{}), "HM-CHAOS-1")
	hc := NewHybridController(cli, dc)
	defer hc.Close()

	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := hc.Tap(ctx, 100+idx, 200+idx); err != nil {
				t.Errorf("HybridController.Tap failed instead of falling back to CLI: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if hc.Mode() != "cli" {
		t.Fatalf("expected HybridController to degrade to cli mode after daemon death, got %q", hc.Mode())
	}
}

// --- Benchmarks ---

func BenchmarkDecodeUITestRPCFrame(b *testing.B) {
	body, _ := json.Marshal(UITestRPCResponse{
		RequestID: "ah_42",
		Result:    json.RawMessage(`{"ok":true,"driver":"Driver#1","width":1260,"height":2720}`),
	})
	wire, err := EncodeUITestRPCFrame(1, body)
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(wire)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := DecodeUITestRPCFrame(bufio.NewReader(bytes.NewReader(wire))); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPumpLengthPrefixedH264(b *testing.B) {
	var stream bytes.Buffer
	appendNALU := func(nalu []byte) {
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(nalu)))
		stream.Write(lenBuf[:])
		stream.Write(nalu)
	}
	sps := []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0x00, 0x1e, 0xab, 0x40}
	pps := []byte{0x00, 0x00, 0x00, 0x01, 0x68, 0xce, 0x3c, 0x80}
	idr := append([]byte{0x00, 0x00, 0x00, 0x01, 0x65}, make([]byte, 2048)...)
	pf := append([]byte{0x00, 0x00, 0x00, 0x01, 0x41}, make([]byte, 512)...)
	appendNALU(sps)
	appendNALU(pps)
	appendNALU(idr)
	for i := 0; i < 10; i++ {
		appendNALU(pf)
	}
	wire := stream.Bytes()

	b.SetBytes(int64(len(wire)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := PumpLengthPrefixedH264(context.Background(), bytes.NewReader(wire), func(_ []byte) error { return nil }); err != nil && err != io.EOF {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseHarmonyUITestJSON(b *testing.B) {
	var children strings.Builder
	for i := 0; i < 80; i++ {
		if i > 0 {
			children.WriteByte(',')
		}
		fmt.Fprintf(&children, `{"attributes":{"type":"Button","id":"btn_%d","text":"按钮 %d","description":"Action %d","clickable":"true","enabled":"true","bounds":"[%d,%d][%d,%d]"}}`,
			i, i, i, (i%2)*600+30, (i/2)*100+120, (i%2)*600+580, (i/2)*100+200)
	}
	raw := []byte(fmt.Sprintf(`{"attributes":{"bundleName":"com.example.shop","abilityName":"EntryAbility","type":"root","bounds":"[0,0][1260,2720]"},"children":[%s]}`, children.String()))

	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ParseHarmonyUITestJSON("HM-BENCH", raw, 1260, 2720); err != nil {
			b.Fatal(err)
		}
	}
}
