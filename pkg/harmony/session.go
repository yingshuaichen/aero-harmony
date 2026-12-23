package harmony

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"image/jpeg"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yingshuaichen/aero-harmony/pkg/protocol"
)

const (
	harmonyTapMaxDispPx            = 12.0
	harmonyLongPressMinDur         = 450 * time.Millisecond
	harmonySwipeSpeedPxSec         = 1200
	defaultHarmonyFPS              = 12
	maxHarmonyBurstFPS             = 20
	harmonyCooldownFPS             = 6
	harmonyIdleFPS                 = 2
	harmonyBurstWindow             = 2500 * time.Millisecond
	harmonyCooldownWindow          = 6000 * time.Millisecond
	harmonyMoveCoalesceInterval    = 16 * time.Millisecond
	defaultHarmonyFrameQueueCap    = 2
	defaultHDCRecoveryInitialDelay = 1 * time.Second
	defaultHDCRecoveryMaxDelay     = 30 * time.Second
)

// BoundedFrameQueue implements a drop-oldest bounded frame buffer (default capacity 2)
// to guarantee low latency and prevent multi-second frame backlog/artifacts under load or jitter.
type BoundedFrameQueue struct {
	cap     int
	mu      sync.Mutex
	items   [][]byte
	dropped int64
	closed  bool
	notify  chan struct{}
}

// NewBoundedFrameQueue constructs a drop-oldest frame queue with capacity (defaults to 2 when <= 0).
func NewBoundedFrameQueue(capacity int) *BoundedFrameQueue {
	if capacity <= 0 {
		capacity = defaultHarmonyFrameQueueCap
	}
	return &BoundedFrameQueue{
		cap:    capacity,
		items:  make([][]byte, 0, capacity),
		notify: make(chan struct{}, 1),
	}
}

// Push enqueues a copy of frame. When full, it drops the oldest queued frame and returns true.
func (q *BoundedFrameQueue) Push(frame []byte) bool {
	cp := bytes.Clone(frame)
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false
	}
	droppedOldest := false
	if len(q.items) >= q.cap {
		copy(q.items, q.items[1:])
		q.items[len(q.items)-1] = cp
		q.dropped++
		droppedOldest = true
	} else {
		q.items = append(q.items, cp)
	}

	select {
	case q.notify <- struct{}{}:
	default:
	}
	return droppedOldest
}

// Pop blocks until a frame is available, the queue is closed, or ctx is canceled.
func (q *BoundedFrameQueue) Pop(ctx context.Context) ([]byte, bool) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			frame := q.items[0]
			copy(q.items, q.items[1:])
			q.items[len(q.items)-1] = nil
			q.items = q.items[:len(q.items)-1]
			q.mu.Unlock()
			return frame, true
		}
		if q.closed {
			q.mu.Unlock()
			return nil, false
		}
		q.mu.Unlock()

		select {
		case <-ctx.Done():
			return nil, false
		case <-q.notify:
		}
	}
}

// Len returns the current number of buffered frames.
func (q *BoundedFrameQueue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// Dropped returns the cumulative count of old frames discarded to prevent backlog.
func (q *BoundedFrameQueue) Dropped() int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropped
}

// Close wakes any blocked Pop callers and prevents further enqueues.
func (q *BoundedFrameQueue) Close() {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		close(q.notify)
	}
	q.mu.Unlock()
}

// HDCReconnectConfig configures exponential-backoff reconnection after transient `hdc` disconnects.
type HDCReconnectConfig struct {
	Now            func() time.Time
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	Probe          func(ctx context.Context) error
}

// HDCReconnectPolicy tracks transient `hdc` flash-disconnects with exponential backoff (1s..30s).
type HDCReconnectPolicy struct {
	initialBackoff time.Duration
	maxBackoff     time.Duration
	probe          func(ctx context.Context) error

	mu       sync.Mutex
	attempts int
}

// NewHDCReconnectPolicy creates a deterministic `hdc` reconnect policy.
func NewHDCReconnectPolicy(cfg HDCReconnectConfig) *HDCReconnectPolicy {
	initBackoff := cfg.InitialBackoff
	if initBackoff <= 0 {
		initBackoff = defaultHDCRecoveryInitialDelay
	}
	maxBackoff := cfg.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = defaultHDCRecoveryMaxDelay
	}
	return &HDCReconnectPolicy{
		initialBackoff: initBackoff,
		maxBackoff:     maxBackoff,
		probe:          cfg.Probe,
	}
}

// AttemptReconnect invokes Probe; on success it resets the backoff counter and returns (0, true).
// On failure it increments attempts and returns (nextDelay, false).
func (p *HDCReconnectPolicy) AttemptReconnect(ctx context.Context) (time.Duration, bool) {
	if p.probe != nil {
		if err := p.probe(ctx); err == nil {
			p.mu.Lock()
			p.attempts = 0
			p.mu.Unlock()
			return 0, true
		}
	}

	p.mu.Lock()
	p.attempts++
	attempt := p.attempts
	p.mu.Unlock()

	delay := p.initialBackoff
	for i := 1; i < attempt; i++ {
		if delay >= p.maxBackoff {
			delay = p.maxBackoff
			break
		}
		delay *= 2
		if delay > p.maxBackoff {
			delay = p.maxBackoff
			break
		}
	}
	return delay, false
}

// Attempts returns the current consecutive reconnect attempt count.
func (p *HDCReconnectPolicy) Attempts() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.attempts
}

// Reset clears consecutive failure state after healthy streaming resumes.
func (p *HDCReconnectPolicy) Reset() {
	p.mu.Lock()
	p.attempts = 0
	p.mu.Unlock()
}

// SessionConfig configures a HarmonyOS NEXT streaming and remote control session over `hdc`.
type SessionConfig struct {
	SessionID         string
	Serial            string
	PhysicalWidth     uint16
	PhysicalHeight    uint16
	Quality           protocol.QualityConfig
	Client            *Client
	Pipe              protocol.StreamPipe
	OnExit            func(err error)
	OnClosed          func()
	CaptureInterval   time.Duration
	// Daemon optionally supplies an already-connected `uitest start-daemon` controller.
	Daemon *DaemonController
	// EnableDaemonProbe attempts to connect to `uitest start-daemon` automatically during StartSession,
	// falling back transparently to stateless `uitest uiInput` CLI when unsupported.
	EnableDaemonProbe bool
	// DisableSmartFPS disables adaptive idle throttling & duplicate-frame skipping when deterministic polling is desired.
	DisableSmartFPS bool
}

// Session implements a live HarmonyOS NEXT streaming & remote control session.
type Session struct {
	id              string
	serial          string
	physWidth       uint16
	physHeight      uint16
	client          *Client
	controller      *HybridController
	pipe            protocol.StreamPipe
	onExit          func(err error)
	onClosed        func()
	captureInterval time.Duration
	disableSmartFPS bool
	capSlot         string

	ctx             context.Context
	cancel          context.CancelFunc
	stoppedByCaller atomic.Bool
	closeOnce       sync.Once
	wg              sync.WaitGroup

	lastInteractionNs atomic.Int64
	activeEngine      atomic.Value // "external_h264" | "uitest_daemon_stream" | "snapshot_display"
	lastFrameHash     atomic.Uint64
	sameFrameStreak   atomic.Int32

	pipeWriteMu   sync.Mutex
	mu            sync.RWMutex
	quality       protocol.QualityConfig
	lastMeta      protocol.ScreenMeta
	lastJPEGBytes []byte
	lastFocusX    int
	lastFocusY    int

	frameQueue *BoundedFrameQueue
	reconnect  *HDCReconnectPolicy
	actionCh   chan func(context.Context)
}

type harmonyTouchTracker struct {
	active     bool
	daemonDrag bool
	downX      int
	downY      int
	downAt     time.Time
	lastMoveAt time.Time
}

// StartSession validates the target UDID, captures an initial screen frame to confirm readiness,
// and launches upstream JPEG capture and downstream `uitest uiInput` control loops.
func StartSession(ctx context.Context, cfg SessionConfig) (*Session, error) {
	if cfg.Client == nil {
		return nil, errors.New("harmony session: Client must not be nil")
	}
	if cfg.Pipe == nil {
		return nil, errors.New("harmony session: StreamPipe must not be nil")
	}
	if err := ValidateUDID(cfg.Serial); err != nil {
		return nil, err
	}

	physW := cfg.PhysicalWidth
	physH := cfg.PhysicalHeight
	if physW == 0 {
		physW = DefaultScreenWidth
	}
	if physH == 0 {
		physH = DefaultScreenHeight
	}

	slot := sanitizeFileToken(cfg.SessionID)
	if slot == "" {
		slot = sanitizeFileToken(cfg.Serial)
	}

	firstOpts := captureOptsForQuality(cfg.Quality)
	firstJPEG, err := cfg.Client.CaptureScreenJPEGWithOptions(ctx, cfg.Serial, slot, firstOpts)
	if err != nil {
		return nil, fmt.Errorf("harmony initial screen capture failed for %s: %w", cfg.Serial, err)
	}

	daemonCtrl := cfg.Daemon
	if daemonCtrl == nil && cfg.EnableDaemonProbe {
		probeCtx, probeCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		if dc, dErr := StartDaemonController(probeCtx, cfg.Client, strings.TrimSpace(cfg.Serial), DaemonConfig{}); dErr == nil {
			daemonCtrl = dc
		}
		probeCancel()
	}
	controller := NewHybridController(NewCLIController(cfg.Client, strings.TrimSpace(cfg.Serial)), daemonCtrl)

	sCtx, sCancel := context.WithCancel(context.Background())
	s := &Session{
		id:              strings.TrimSpace(cfg.SessionID),
		serial:          strings.TrimSpace(cfg.Serial),
		physWidth:       physW,
		physHeight:      physH,
		client:          cfg.Client,
		controller:      controller,
		pipe:            cfg.Pipe,
		onExit:          cfg.OnExit,
		onClosed:        cfg.OnClosed,
		captureInterval: cfg.CaptureInterval,
		disableSmartFPS: cfg.DisableSmartFPS || cfg.CaptureInterval > 0,
		capSlot:         slot,
		ctx:             sCtx,
		cancel:          sCancel,
		quality:         cfg.Quality,
		lastFocusX:      100,
		lastFocusY:      100,
		frameQueue:      NewBoundedFrameQueue(defaultHarmonyFrameQueueCap),
		reconnect: NewHDCReconnectPolicy(HDCReconnectConfig{
			Probe: func(probeCtx context.Context) error {
				_, err := cfg.Client.runTimeout(probeCtx, 2*time.Second, "-t", strings.TrimSpace(cfg.Serial), "shell", "echo ok")
				return err
			},
		}),
		actionCh: make(chan func(context.Context), 64),
	}
	s.markInteraction()
	s.activeEngine.Store("snapshot_display")

	if err := s.emitJPEGFrame(firstJPEG); err != nil {
		sCancel()
		_ = controller.Close()
		s.frameQueue.Close()
		cleanCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _ = cfg.Client.runTimeout(cleanCtx, 2*time.Second, "-t", s.serial, "shell", fmt.Sprintf("rm -f /data/local/tmp/aerotest_cap_%s.jpeg", slot))
		cancel()
		return nil, err
	}

	s.wg.Add(4)
	go s.runActionWorker()
	go s.runFrameEmitLoop()
	go s.runCaptureLoop()
	go s.runControlLoop()

	return s, nil
}

func (s *Session) ID() string     { return s.id }
func (s *Session) Serial() string { return s.serial }

// ControlMode reports the active input channel ("daemon" when `uitest start-daemon` RPC is active, otherwise "cli").
func (s *Session) ControlMode() string {
	if s.controller != nil {
		return s.controller.Mode()
	}
	return "cli"
}

// ScreenEngine reports the currently active HarmonyOS screen capture engine
// ("external_h264", "uitest_daemon_stream", or "snapshot_display").
func (s *Session) ScreenEngine() string {
	if v, ok := s.activeEngine.Load().(string); ok && v != "" {
		return v
	}
	return "snapshot_display"
}

// SetClipboard pushes UTF-8/Chinese text to the active HarmonyOS controller
// (preferring persistent daemon RPC when attached).
func (s *Session) SetClipboard(ctx context.Context, text string) error {
	s.markInteraction()
	if s.controller != nil {
		return s.controller.SetClipboard(ctx, text)
	}
	return nil
}

// DumpUIHierarchy captures the current ArkUI layout JSON via the active HybridController (fast daemon RPC when attached,
// falling back automatically to `uitest dumpLayout` CLI) and parses it into a unified UIHierarchyResult.
func (s *Session) DumpUIHierarchy(ctx context.Context) (protocol.UIHierarchyResult, error) {
	s.mu.RLock()
	w := int(s.physWidth)
	h := int(s.physHeight)
	s.mu.RUnlock()
	if s.controller != nil {
		viaDaemon := s.controller.Mode() == "daemon"
		raw, err := s.controller.DumpLayoutJSON(ctx)
		if err == nil && len(raw) > 0 {
			res, pErr := ParseHarmonyUITestJSON(s.serial, raw, w, h)
			if pErr == nil {
				if viaDaemon {
					res.DumpSource = protocol.UIDumpSourceHarmonyUITestDaemon
				}
				return res, nil
			}
		}
	}
	return s.client.DumpUIHierarchy(ctx, s.serial, w, h)
}

func (s *Session) markInteraction() {
	s.lastInteractionNs.Store(time.Now().UnixNano())
	s.sameFrameStreak.Store(0)
}

func captureOptsForQuality(q protocol.QualityConfig) CaptureOptions {
	if q.MaxSize == 0 {
		return CaptureOptions{}
	}
	return CaptureOptions{
		MaxSize: int(q.MaxSize),
	}
}

// UpdateQuality updates resolution and capture rate preferences dynamically.
func (s *Session) UpdateQuality(_ context.Context, q protocol.QualityConfig) error {
	s.mu.Lock()
	s.quality = q
	s.mu.Unlock()
	s.lastFrameHash.Store(0)
	s.markInteraction()
	return nil
}

// RequestKeyframe immediately replays the most recent ScreenMeta + self-contained 0x07 JPEG frame.
func (s *Session) RequestKeyframe(ctx context.Context) error {
	s.mu.RLock()
	meta := s.lastMeta
	jpegBytes := s.lastJPEGBytes
	s.mu.RUnlock()

	if len(jpegBytes) == 0 {
		return nil
	}
	nowUs := uint64(time.Now().UnixMicro())
	if meta.CodedWidth > 0 && meta.CodedHeight > 0 {
		if err := s.sendFrame(ctx, protocol.EncodeScreenMetaFrame(nowUs, meta)); err != nil {
			return err
		}
	}
	return s.sendFrame(ctx, protocol.EncodeJPEGFrame(nowUs, jpegBytes))
}

// Stop terminates the capture and control workers cleanly and removes the device-side temp snapshot file.
func (s *Session) Stop() error {
	s.stoppedByCaller.Store(true)
	s.shutdown(nil)
	s.wg.Wait()

	cleanCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_, _ = s.client.runTimeout(cleanCtx, 2*time.Second, "-t", s.serial, "shell", fmt.Sprintf("rm -f /data/local/tmp/aerotest_cap_%s.jpeg", s.capSlot))
	cancel()
	return nil
}

func (s *Session) shutdown(unexpectedErr error) {
	s.closeOnce.Do(func() {
		s.cancel()
		if s.controller != nil {
			_ = s.controller.Close()
		}
		if s.frameQueue != nil {
			s.frameQueue.Close()
		}
		_ = s.pipe.Close()
		if s.onClosed != nil {
			s.onClosed()
		}
		if !s.stoppedByCaller.Load() && unexpectedErr != nil && s.onExit != nil {
			go s.onExit(unexpectedErr)
		}
	})
}

func (s *Session) sendFrame(ctx context.Context, frame []byte) error {
	s.pipeWriteMu.Lock()
	defer s.pipeWriteMu.Unlock()
	return s.pipe.SendBinaryFrame(ctx, frame)
}

func (s *Session) emitJPEGFrame(jpegBytes []byte) error {
	if len(jpegBytes) < 4 {
		return nil
	}
	var decodedW, decodedH uint16
	if cfg, err := jpeg.DecodeConfig(bytes.NewReader(jpegBytes)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
		decodedW = uint16(cfg.Width)
		decodedH = uint16(cfg.Height)
	}

	s.mu.Lock()
	codedW := decodedW
	codedH := decodedH
	if codedW == 0 {
		codedW = s.physWidth
	}
	if codedH == 0 {
		codedH = s.physHeight
	}
	// Update physical resolution dynamically when starting with unknown dimensions
	// OR when a foldable / tri-fold device switches form factor (aspect ratio changes fundamentally,
	// distinct from a 90° rotation where aspect ratio simply inverts).
	physW := s.physWidth
	physH := s.physHeight
	if physW == 0 || physH == 0 {
		physW, physH = codedW, codedH
		s.physWidth, s.physHeight = physW, physH
	}
	rot := uint16(0)
	if codedW > 0 && codedH > 0 && physW > 0 && physH > 0 {
		codedRatio := float64(codedW) / float64(codedH)
		physRatio := float64(physW) / float64(physH)
		rotRatio := float64(physH) / float64(physW)
		matchesNatural := math.Abs(codedRatio-physRatio)/physRatio <= 0.12
		matchesRotated := math.Abs(codedRatio-rotRatio)/rotRatio <= 0.12
		switch {
		case matchesNatural:
			rot = 0
		case matchesRotated:
			rot = 90
		default:
			// Foldable unfold/fold transition (e.g. 1080x2504 -> 2224x2496):
			// Avoid overwriting physical dimensions with a quality-downscaled JPEG; preserve
			// scaled physical estimate if downscaled, or adopt coded dimensions when unscaled.
			maxCoded := int(codedW)
			if int(codedH) > maxCoded {
				maxCoded = int(codedH)
			}
			maxPhys := int(physW)
			if int(physH) > maxPhys {
				maxPhys = int(physH)
			}
			if s.quality.MaxSize > 0 && maxCoded <= int(s.quality.MaxSize)+2 && maxPhys > maxCoded {
				scaleUp := float64(maxPhys) / float64(maxCoded)
				physW = uint16(math.Round(float64(codedW) * scaleUp))
				physH = uint16(math.Round(float64(codedH) * scaleUp))
			} else {
				physW, physH = codedW, codedH
			}
			s.physWidth, s.physHeight = physW, physH
			rot = 0
		}
	}
	meta := protocol.ScreenMeta{
		Rotation:       rot,
		CodedWidth:     codedW,
		CodedHeight:    codedH,
		PhysicalWidth:  physW,
		PhysicalHeight: physH,
	}
	metaChanged := s.lastMeta != meta
	s.lastMeta = meta
	s.lastJPEGBytes = bytes.Clone(jpegBytes)
	s.mu.Unlock()

	nowUs := uint64(time.Now().UnixMicro())
	if metaChanged {
		if err := s.sendFrame(s.ctx, protocol.EncodeScreenMetaFrame(nowUs, meta)); err != nil {
			return err
		}
	}
	return s.sendFrame(s.ctx, protocol.EncodeJPEGFrame(nowUs, jpegBytes))
}

func (s *Session) runFrameEmitLoop() {
	defer s.wg.Done()
	for {
		jpegBytes, ok := s.frameQueue.Pop(s.ctx)
		if !ok {
			return
		}
		if emitErr := s.emitJPEGFrame(jpegBytes); emitErr != nil {
			if s.ctx.Err() == nil {
				s.shutdown(emitErr)
			}
			return
		}
	}
}

func (s *Session) runCaptureLoop() {
	defer s.wg.Done()

	// Priority 0: Optional external AVScreenCapture H.264 Annex-B helper (30–60fps WebCodecs GPU).
	if s.captureInterval == 0 {
		if h264Bin := ResolveH264HelperBinary(); h264Bin != "" {
			s.mu.RLock()
			q := s.quality
			physW, physH := s.physWidth, s.physHeight
			s.mu.RUnlock()
			s.activeEngine.Store("external_h264")
			if physW > 0 && physH > 0 {
				meta := protocol.ScreenMeta{
					CodedWidth:     physW,
					CodedHeight:    physH,
					PhysicalWidth:  physW,
					PhysicalHeight: physH,
				}
				s.mu.Lock()
				s.lastMeta = meta
				s.mu.Unlock()
				_ = s.sendFrame(s.ctx, protocol.EncodeScreenMetaFrame(uint64(time.Now().UnixMicro()), meta))
			}
			var pipeFailed atomic.Bool
			_ = StreamExternalH264Helper(s.ctx, h264Bin, s.serial, q, func(frame []byte) error {
				if err := s.sendFrame(s.ctx, frame); err != nil {
					pipeFailed.Store(true)
					return err
				}
				return nil
			})
			if s.ctx.Err() != nil || pipeFailed.Load() {
				if pipeFailed.Load() && s.ctx.Err() == nil {
					s.shutdown(errors.New("harmony h264 stream pipe closed"))
				}
				return
			}
		}
	}

	// Priority 1: Zero-install `uitest start-daemon` push-mode JPEG stream (`startCaptureScreen`),
	// bypassing per-frame `hdc` process spawning and `/data/local/tmp` disk I/O.
	if s.captureInterval == 0 && s.controller != nil {
		if daemonAddr := s.controller.DaemonLocalAddr(); daemonAddr != "" {
			s.mu.RLock()
			q := s.quality
			s.mu.RUnlock()
			scale := daemonScaleForQuality(q)
			s.activeEngine.Store("uitest_daemon_stream")
			_ = StreamDaemonScreen(s.ctx, daemonAddr, DaemonStreamOptions{
				Scale:       scale,
				ReadTimeout: 30 * time.Second,
			}, func(jpegBytes []byte) error {
				if !s.disableSmartFPS && s.shouldSkipDuplicateFrame(jpegBytes) {
					return nil
				}
				s.mu.RLock()
				opts := captureOptsForQuality(s.quality)
				s.mu.RUnlock()
				if opts.MaxSize > 0 || opts.JPEGQuality > 0 {
					if resized, rErr := OptimizeJPEGFrame(jpegBytes, opts); rErr == nil && len(resized) > 0 {
						jpegBytes = resized
					}
				}
				s.frameQueue.Push(jpegBytes)
				return nil
			})
			if s.ctx.Err() != nil {
				return
			}
		}
	}

	// Priority 2 (universal fallback): Smart-FPS `snapshot_display` / `uitest screenCap` capture loop.
	s.activeEngine.Store("snapshot_display")
	consecutiveFailures := 0
	for {
		if s.ctx.Err() != nil {
			return
		}
		interval := s.effectiveCaptureInterval()
		timer := time.NewTimer(interval)
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		s.mu.RLock()
		opts := captureOptsForQuality(s.quality)
		s.mu.RUnlock()

		jpegBytes, err := s.client.CaptureScreenJPEGWithOptions(s.ctx, s.serial, s.capSlot, opts)
		if err != nil {
			if s.ctx.Err() != nil {
				return
			}
			consecutiveFailures++
			if consecutiveFailures >= 5 {
				s.shutdown(fmt.Errorf("harmony screen capture stream lost on %s: %w", s.serial, err))
				return
			}
			if s.reconnect != nil {
				if delay, recovered := s.reconnect.AttemptReconnect(s.ctx); !recovered && delay > 0 {
					// Cap in-session retry wait to avoid delaying fast failure detection in short intervals.
					waitDur := delay
					if waitDur > 2*time.Second {
						waitDur = 2 * time.Second
					}
					backoffTimer := time.NewTimer(waitDur)
					select {
					case <-s.ctx.Done():
						backoffTimer.Stop()
						return
					case <-backoffTimer.C:
					}
				}
			}
			continue
		}
		consecutiveFailures = 0
		if s.reconnect != nil {
			s.reconnect.Reset()
		}
		if !s.disableSmartFPS && s.shouldSkipDuplicateFrame(jpegBytes) {
			continue
		}
		s.frameQueue.Push(jpegBytes)
	}
}

func frameDigestFNV64(b []byte) uint64 {
	h := fnv.New64a()
	_, _ = h.Write(b)
	return h.Sum64()
}

func (s *Session) shouldSkipDuplicateFrame(jpegBytes []byte) bool {
	digest := frameDigestFNV64(jpegBytes)
	prev := s.lastFrameHash.Swap(digest)
	if prev == digest && digest != 0 {
		streak := s.sameFrameStreak.Add(1)
		// Allow initial duplicate frames during burst window, then suppress redundant identical pushes while static.
		if streak >= 3 {
			return true
		}
	} else {
		s.sameFrameStreak.Store(0)
	}
	return false
}

func (s *Session) effectiveCaptureInterval() time.Duration {
	if s.captureInterval > 0 {
		return s.captureInterval
	}
	s.mu.RLock()
	maxFPS := int(s.quality.MaxFPS)
	s.mu.RUnlock()
	if maxFPS <= 0 {
		maxFPS = defaultHarmonyFPS
	}
	if maxFPS > maxHarmonyBurstFPS {
		maxFPS = maxHarmonyBurstFPS
	}
	if s.disableSmartFPS {
		return time.Second / time.Duration(maxFPS)
	}

	sinceInteract := time.Duration(time.Now().UnixNano() - s.lastInteractionNs.Load())
	switch {
	case sinceInteract <= harmonyBurstWindow:
		return time.Second / time.Duration(maxFPS)
	case sinceInteract <= harmonyCooldownWindow:
		fps := harmonyCooldownFPS
		if fps > maxFPS {
			fps = maxFPS
		}
		return time.Second / time.Duration(fps)
	default:
		if s.sameFrameStreak.Load() >= 3 {
			return time.Second / time.Duration(harmonyIdleFPS)
		}
		fps := harmonyCooldownFPS
		if fps > maxFPS {
			fps = maxFPS
		}
		return time.Second / time.Duration(fps)
	}
}

func (s *Session) runActionWorker() {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case fn := <-s.actionCh:
			if fn != nil {
				aCtx, cancel := context.WithTimeout(s.ctx, DefaultCommandTimeout)
				fn(aCtx)
				cancel()
			}
		}
	}
}

func (s *Session) enqueueAction(fn func(context.Context)) {
	select {
	case <-s.ctx.Done():
	case s.actionCh <- fn:
	default:
	}
}

func daemonScaleForQuality(q protocol.QualityConfig) float64 {
	switch {
	case q.MaxSize == 0 || q.MaxSize >= 1080:
		return 1.0
	case q.MaxSize <= 544:
		return 0.5
	default:
		return 0.7
	}
}

// targetDeviceDimensions returns the physical device screen dimensions oriented
// to match the current rotation (swapped for 90°/270° landscape), so `uitest`
// receives exact device coordinates regardless of stream quality downscaling.
func (s *Session) targetDeviceDimensions() (int, int) {
	s.mu.RLock()
	physW := int(s.lastMeta.PhysicalWidth)
	physH := int(s.lastMeta.PhysicalHeight)
	rot := s.lastMeta.Rotation
	if physW <= 0 || physH <= 0 {
		physW = int(s.physWidth)
		physH = int(s.physHeight)
	}
	if physW <= 0 || physH <= 0 {
		physW = int(s.lastMeta.CodedWidth)
		physH = int(s.lastMeta.CodedHeight)
	}
	s.mu.RUnlock()

	if rot == 90 || rot == 270 {
		physW, physH = physH, physW
	}
	return physW, physH
}

func (s *Session) scalePoint(x, y, screenW, screenH uint16) (int, int) {
	targetW, targetH := s.targetDeviceDimensions()
	if screenW == 0 || screenH == 0 || targetW <= 0 || targetH <= 0 {
		return int(x), int(y)
	}
	px := int(math.Round(float64(x) * float64(targetW) / float64(screenW)))
	py := int(math.Round(float64(y) * float64(targetH) / float64(screenH)))
	if px < 0 {
		px = 0
	} else if px > targetW {
		px = targetW
	}
	if py < 0 {
		py = 0
	} else if py > targetH {
		py = targetH
	}
	return px, py
}

func (s *Session) runControlLoop() {
	defer s.wg.Done()

	var touch harmonyTouchTracker

	for {
		raw, err := s.pipe.RecvBinaryFrame(s.ctx)
		if err != nil {
			if s.ctx.Err() == nil && !s.stoppedByCaller.Load() {
				s.shutdown(err)
			}
			return
		}
		hdr, payload, decErr := protocol.DecodeFrame(raw)
		if decErr != nil {
			continue
		}

		switch hdr.Type {
		case protocol.FramePing:
			_ = s.sendFrame(s.ctx, protocol.EncodePongFrame(hdr.TimestampUs))

		case protocol.FrameSetQuality:
			if q, err := protocol.DecodeSetQuality(hdr, payload); err == nil {
				_ = s.UpdateQuality(s.ctx, q)
			}

		case protocol.FrameTouchEvent:
			if ev, err := protocol.DecodeTouchEvent(hdr, payload); err == nil {
				s.handleTouchEvent(&touch, ev)
			}

		case protocol.FrameScrollEvent:
			if ev, err := protocol.DecodeScrollEvent(hdr, payload); err == nil {
				s.handleScrollEvent(ev)
			}

		case protocol.FrameKeyEvent:
			if ev, err := protocol.DecodeKeyEvent(hdr, payload); err == nil {
				s.handleKeyEvent(ev)
			}

		case protocol.FrameTextInject:
			if text, err := protocol.DecodeTextInject(hdr, payload); err == nil && text != "" {
				s.handleTextInput(text)
			}

		case protocol.FrameSetClipboard:
			if paste, text, err := protocol.DecodeSetClipboard(hdr, payload); err == nil && text != "" {
				s.handleClipboardSet(text, paste)
			}

		case protocol.FrameDeviceCommand:
			if cmd, err := protocol.DecodeDeviceCommand(hdr, payload); err == nil {
				s.handleDeviceCommand(cmd)
			}
		}
	}
}

func (s *Session) handleTouchEvent(tr *harmonyTouchTracker, ev protocol.TouchEvent) {
	s.markInteraction()
	px, py := s.scalePoint(ev.X, ev.Y, ev.ScreenWidth, ev.ScreenHeight)
	pointerID := int(ev.PointerID)

	switch ev.Action {
	case protocol.TouchActionDown:
		tr.active = true
		tr.downX = px
		tr.downY = py
		tr.downAt = time.Now()
		tr.lastMoveAt = time.Time{}
		tr.daemonDrag = s.controller != nil && s.controller.SupportsRealtimeDrag()
		if tr.daemonDrag {
			s.mu.Lock()
			s.lastFocusX = px
			s.lastFocusY = py
			s.mu.Unlock()
			s.enqueueAction(func(aCtx context.Context) {
				_ = s.controller.TouchDown(aCtx, pointerID, px, py)
			})
		}

	case protocol.TouchActionMove:
		if tr.active && tr.daemonDrag {
			now := time.Now()
			if tr.lastMoveAt.IsZero() || now.Sub(tr.lastMoveAt) >= harmonyMoveCoalesceInterval {
				tr.lastMoveAt = now
				s.enqueueAction(func(aCtx context.Context) {
					_ = s.controller.TouchMove(aCtx, pointerID, px, py)
				})
			}
		}

	case protocol.TouchActionCancel:
		if tr.active && tr.daemonDrag {
			s.enqueueAction(func(aCtx context.Context) {
				_ = s.controller.TouchUp(aCtx, pointerID, px, py)
			})
		}
		tr.active = false
		tr.daemonDrag = false

	case protocol.TouchActionUp:
		if tr.active && tr.daemonDrag {
			tr.active = false
			tr.daemonDrag = false
			s.enqueueAction(func(aCtx context.Context) {
				_ = s.controller.TouchUp(aCtx, pointerID, px, py)
			})
			return
		}

		startX, startY := px, py
		dur := time.Duration(0)
		if tr.active {
			startX = tr.downX
			startY = tr.downY
			dur = time.Since(tr.downAt)
			tr.active = false
		}

		dist := math.Hypot(float64(px-startX), float64(py-startY))
		if dist <= harmonyTapMaxDispPx {
			s.mu.Lock()
			s.lastFocusX = px
			s.lastFocusY = py
			s.mu.Unlock()

			if dur >= harmonyLongPressMinDur {
				s.enqueueAction(func(aCtx context.Context) {
					_ = s.controller.LongPress(aCtx, startX, startY, int(dur.Milliseconds()))
				})
			} else {
				s.enqueueAction(func(aCtx context.Context) {
					_ = s.controller.Tap(aCtx, px, py)
				})
			}
			return
		}

		s.enqueueAction(func(aCtx context.Context) {
			_ = s.controller.Swipe(aCtx, startX, startY, px, py, harmonySwipeSpeedPxSec)
		})
	}
}

func (s *Session) handleScrollEvent(ev protocol.ScrollEvent) {
	s.markInteraction()
	px, py := s.scalePoint(ev.X, ev.Y, ev.ScreenWidth, ev.ScreenHeight)
	dx := int(ev.HScroll) * 8
	dy := int(ev.VScroll) * 8
	if dx == 0 && dy == 0 {
		return
	}
	if dx > 480 {
		dx = 480
	} else if dx < -480 {
		dx = -480
	}
	if dy > 640 {
		dy = 640
	} else if dy < -640 {
		dy = -640
	}

	maxW, maxH := s.targetDeviceDimensions()

	toX := clampInt(px+dx, 10, max(10, maxW-10))
	toY := clampInt(py+dy, 10, max(10, maxH-10))
	if toX == px && toY == py {
		return
	}

	s.enqueueAction(func(aCtx context.Context) {
		_ = s.controller.Swipe(aCtx, px, py, toX, toY, harmonySwipeSpeedPxSec)
	})
}

func (s *Session) handleKeyEvent(ev protocol.KeyEvent) {
	if ev.Action == protocol.KeyActionUp {
		return
	}
	s.markInteraction()
	mapped := MapAndroidKeyToHarmony(int(ev.KeyCode))
	s.enqueueAction(func(aCtx context.Context) {
		_ = s.controller.KeyEvent(aCtx, mapped)
	})
}

func (s *Session) handleClipboardSet(text string, paste bool) {
	s.markInteraction()
	if sanitizeHarmonyInputText(text) == "" {
		return
	}
	s.mu.RLock()
	fx := s.lastFocusX
	fy := s.lastFocusY
	s.mu.RUnlock()
	s.enqueueAction(func(aCtx context.Context) {
		if err := s.controller.SetClipboard(aCtx, text); err != nil && paste {
			_ = s.controller.InputText(aCtx, fx, fy, text)
			return
		}
		if paste && s.controller.Mode() == "daemon" {
			// Ctrl+V paste on HarmonyOS (2072 = Ctrl, 2038 = V)
			_ = s.controller.CombineKeys(aCtx, "2072", "2038")
		}
	})
}

func (s *Session) handleTextInput(text string) {
	s.markInteraction()
	s.mu.RLock()
	fx := s.lastFocusX
	fy := s.lastFocusY
	s.mu.RUnlock()

	if sanitizeHarmonyInputText(text) == "" {
		return
	}
	s.enqueueAction(func(aCtx context.Context) {
		_ = s.controller.InputText(aCtx, fx, fy, text)
	})
}

func (s *Session) handleDeviceCommand(cmd protocol.DeviceCommandType) {
	s.markInteraction()
	var key string
	switch cmd {
	case protocol.DeviceCmdScreenPowerOff, protocol.DeviceCmdScreenPowerOn:
		key = "Power"
	case protocol.DeviceCmdVolumeUp:
		key = "16"
	case protocol.DeviceCmdVolumeDown:
		key = "17"
	case protocol.DeviceCmdVolumeMute:
		key = "22"
	default:
		return
	}
	s.enqueueAction(func(aCtx context.Context) {
		_ = s.controller.KeyEvent(aCtx, key)
	})
}

// MapAndroidKeyToHarmony translates standard Android keycodes into HarmonyOS `uitest uiInput keyEvent` arguments.
func MapAndroidKeyToHarmony(androidKeyCode int) string {
	switch androidKeyCode {
	case 3:
		return "Home"
	case 4:
		return "Back"
	case 19:
		return "2012" // KEYCODE_DPAD_UP
	case 20:
		return "2013" // KEYCODE_DPAD_DOWN
	case 21:
		return "2014" // KEYCODE_DPAD_LEFT
	case 22:
		return "2015" // KEYCODE_DPAD_RIGHT
	case 26, 224:
		return "Power"
	case 24:
		return "16" // KEYCODE_VOLUME_UP
	case 25:
		return "17" // KEYCODE_VOLUME_DOWN
	case 61:
		return "2049" // KEYCODE_TAB
	case 62:
		return "2050" // KEYCODE_SPACE
	case 66:
		return "2054" // KEYCODE_ENTER
	case 67:
		return "2055" // KEYCODE_DEL
	case 111:
		return "2070" // KEYCODE_ESCAPE
	case 112:
		return "2071" // KEYCODE_FORWARD_DEL
	case 122:
		return "2081" // KEYCODE_MOVE_HOME
	case 123:
		return "2073" // KEYCODE_MOVE_END
	case 164:
		return "22" // KEYCODE_VOLUME_MUTE
	case 187:
		return "2078" // KEYCODE_APP_SWITCH / Recents
	default:
		if androidKeyCode < 0 {
			androidKeyCode = 0
		}
		return strconv.Itoa(androidKeyCode)
	}
}

// BuildSafeInputTextCmd builds a shell-injection-safe `uitest uiInput inputText <x> <y> '<escaped>'` command.
func BuildSafeInputTextCmd(x, y int, text string) string {
	clean := strings.Map(func(r rune) rune {
		if r == 0 || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, strings.ToValidUTF8(text, ""))
	if clean == "" {
		return ""
	}
	if x <= 0 {
		x = 100
	}
	if y <= 0 {
		y = 100
	}
	return fmt.Sprintf("uitest uiInput inputText %d %d %s", x, y, shellSingleQuote(clean))
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
