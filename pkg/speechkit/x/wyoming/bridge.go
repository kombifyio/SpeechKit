package wyoming

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	// SpeechKitUplinkRate is the PCM16 mono rate expected by voiceagent.v1.
	SpeechKitUplinkRate = 16000
	// SpeechKitDownlinkRate is the PCM16 mono rate emitted by voiceagent.v1.
	SpeechKitDownlinkRate = 24000

	minSupportedRate   = 8000
	maxSupportedRate   = 48000
	maxSupportedChans  = 4
	maxResampledBytes  = 64 * 1024
	maxWSBinaryChunk   = 16000 // 500 ms @ 16 kHz S16 LE mono (well under 64 KiB WS frame cap)
	halfCloseDrainWait = 15 * time.Second
)

// UpstreamEvent is one server event received from a SpeechKit voiceagent.v1 session.
type UpstreamEvent struct {
	Type           string
	Text           string
	Done           bool
	TurnEnded      bool
	ExpectsReply   *bool
	Audio          []byte
	Interrupted    bool
	DeviceAction   string
	DevicePayload  map[string]any
	ErrorCode      string
	ErrorMessage   string
	SessionEnded   bool
	SessionEndCode string
}

// StartOptions describes the satellite opening a SpeechKit voice turn.
type StartOptions struct {
	DeviceID       string
	AreaID         string
	RoomName       string
	Locale         string
	WakePhrase     string
	WakeScore      float64
	PrerollMs      int
	RMSDB          *float64
	SNRDB          *float64
	SilentWake     bool
	Duplex         string
	Actions        []string
	MaxLocalTimers int
}

// UpstreamSession is the narrow SpeechKit voiceagent.v1 transport seam used by
// the Wyoming bridge and edge satellite daemon.
type UpstreamSession interface {
	SendAudio(ctx context.Context, pcm16k []byte) error
	SendAudioEnd(ctx context.Context) error
	SendCancel(ctx context.Context) error
	Events() <-chan UpstreamEvent
	Close() error
}

// SessionDialer opens one SpeechKit voiceagent.v1 session per satellite turn.
type SessionDialer interface {
	Dial(ctx context.Context, opts StartOptions) (UpstreamSession, error)
}

// ServerInfo customizes the Wyoming `info` advertisement returned to `describe`.
type ServerInfo struct {
	Name           string
	Description    string
	AttributionURL string
	Version        string
	AreaID         string
	RoomName       string
	Locale         string
}

// Bridge connects Wyoming satellites (either by dialing standard listening
// `wyoming-satellite` daemons via ConnectSatellite or accepting inbound
// trusted-LAN satellite connections via Serve) to a SpeechKit voiceagent.v1 server.
type Bridge struct {
	Dialer SessionDialer
	Info   ServerInfo
	Limits Limits
	Logger *slog.Logger
	// DownlinkRate overrides the PCM sample rate sent back to satellites
	// (defaults to 24000 Hz; set 16000 for satellites that only play 16 kHz).
	DownlinkRate int
	// MaxConnections caps concurrent inbound TCP satellites (default 64).
	MaxConnections int
	// IdleTimeout closes inactive inbound TCP connections (default 5m).
	IdleTimeout time.Duration
	// AllowedPeers restricts inbound TCP peers by CIDR prefix. When empty,
	// only loopback peers are accepted unless AllowAnyRemote is explicitly true.
	AllowedPeers   []netip.Prefix
	AllowAnyRemote bool
}

// ParseCIDRList parses a comma-separated list of CIDRs or bare IPs into netip prefixes.
func ParseCIDRList(raw string) ([]netip.Prefix, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []netip.Prefix
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		if strings.Contains(p, "/") {
			pfx, err := netip.ParsePrefix(p)
			if err != nil {
				return nil, fmt.Errorf("wyoming: invalid CIDR %q: %w", p, err)
			}
			out = append(out, pfx)
			continue
		}
		addr, err := netip.ParseAddr(p)
		if err != nil {
			return nil, fmt.Errorf("wyoming: invalid IP %q: %w", p, err)
		}
		out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return out, nil
}

// ConnectSatellite connects as a Wyoming controller to a standard listening
// `wyoming-satellite` TCP endpoint (e.g. "192.168.1.50:10700"), sends
// `run-satellite`, and bridges wake detections and audio turns until ctx ends
// or the connection fails.
func (b *Bridge) ConnectSatellite(ctx context.Context, addr string) error {
	if b.Dialer == nil {
		return errors.New("wyoming: SessionDialer is required")
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("wyoming: dial satellite %s: %w", addr, err)
	}
	defer func() { _ = conn.Close() }()

	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClose()

	// Standard wyoming-satellite waits for `run-satellite` from the controller.
	if err := WriteEvent(conn, Event{Type: "run-satellite"}); err != nil {
		return fmt.Errorf("wyoming: send run-satellite: %w", err)
	}
	if err := b.handleConn(ctx, conn, true); err != nil {
		return err
	}
	return ctx.Err()
}

// Serve accepts inbound Wyoming satellite connections on ln until ctx is
// cancelled or ln closes, enforcing AllowedPeers / loopback admission.
func (b *Bridge) Serve(ctx context.Context, ln net.Listener) error {
	if b.Dialer == nil {
		return errors.New("wyoming: SessionDialer is required")
	}
	maxConns := b.MaxConnections
	if maxConns <= 0 {
		maxConns = 64
	}
	sem := make(chan struct{}, maxConns)
	var wg sync.WaitGroup

	stopLn := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stopLn()

	for {
		conn, err := ln.Accept()
		if err != nil {
			wg.Wait()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if !b.peerAllowed(conn.RemoteAddr()) {
			b.logger().Warn("wyoming: rejected untrusted peer", "remote", conn.RemoteAddr().String())
			_ = conn.Close()
			continue
		}
		select {
		case sem <- struct{}{}:
		default:
			_ = conn.Close()
			continue
		}
		wg.Add(1)
		go func(c net.Conn) {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() { _ = c.Close() }()
			_ = b.handleConn(ctx, c, false)
		}(conn)
	}
}

func (b *Bridge) peerAllowed(addr net.Addr) bool {
	if b.AllowAnyRemote {
		return true
	}
	tcpAddr, ok := addr.(*net.TCPAddr)
	if !ok {
		return false
	}
	ip, ok := netip.AddrFromSlice(tcpAddr.IP)
	if !ok {
		return false
	}
	ip = ip.Unmap()
	if ip.IsLoopback() {
		return true
	}
	for _, pfx := range b.AllowedPeers {
		if pfx.Contains(ip) {
			return true
		}
	}
	return false
}

func (b *Bridge) logger() *slog.Logger {
	if b.Logger != nil {
		return b.Logger
	}
	return slog.Default()
}

func (b *Bridge) idleTimeout() time.Duration {
	if b.IdleTimeout > 0 {
		return b.IdleTimeout
	}
	return 5 * time.Minute
}

func (b *Bridge) downlinkRate() int {
	r := b.DownlinkRate
	if r < minSupportedRate || r > maxSupportedRate {
		return SpeechKitDownlinkRate
	}
	return r
}

func (b *Bridge) handleConn(parentCtx context.Context, conn net.Conn, controllerMode bool) error {
	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	// Unblock any pending ReadEvent immediately when parentCtx cancels.
	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClose()

	r := bufio.NewReaderSize(conn, 32*1024)
	var writeMu sync.Mutex
	writeEv := func(ev Event) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
		return WriteEvent(conn, ev)
	}

	var (
		sessionMu       sync.Mutex
		session         UpstreamSession
		sessionCancel   context.CancelFunc
		sessionDone     chan struct{}
		audioEndSent    bool
		wakeUnsupported bool
		sessionWG       sync.WaitGroup
		uplinkResamp    = &pcmResampler{targetRate: SpeechKitUplinkRate}
		inRate          = SpeechKitUplinkRate
		inWidth         = 2
		inChannels      = 1
		wakePhrase      string
		areaID          = strings.TrimSpace(b.Info.AreaID)
		roomName        = strings.TrimSpace(b.Info.RoomName)
		locale          = strings.TrimSpace(b.Info.Locale)
		deviceID        = conn.RemoteAddr().String()
	)

	getSession := func() UpstreamSession {
		sessionMu.Lock()
		defer sessionMu.Unlock()
		return session
	}

	closeSession := func() {
		sessionMu.Lock()
		sc := sessionCancel
		s := session
		sessionCancel = nil
		session = nil
		sessionDone = nil
		audioEndSent = false
		sessionMu.Unlock()
		if sc != nil {
			sc()
		}
		if s != nil {
			_ = s.Close()
		}
		sessionWG.Wait()
	}
	defer closeSession()

	startSession := func() error {
		sessionMu.Lock()
		if session != nil {
			sessionMu.Unlock()
			return nil
		}
		sessionMu.Unlock()

		sCtx, sCancel := context.WithCancel(ctx)
		s, err := b.Dialer.Dial(sCtx, StartOptions{
			DeviceID:       deviceID,
			AreaID:         areaID,
			RoomName:       roomName,
			Locale:         locale,
			WakePhrase:     wakePhrase,
			Duplex:         "half_duplex",
			Actions:        nil,
			MaxLocalTimers: 0,
		})
		if err != nil {
			sCancel()
			return err
		}
		doneCh := make(chan struct{})
		sessionMu.Lock()
		session = s
		sessionCancel = sCancel
		sessionDone = doneCh
		audioEndSent = false
		sessionMu.Unlock()

		uplinkResamp.reset()
		sessionWG.Add(1)
		go func(active UpstreamSession, activeCtx context.Context, done chan struct{}) {
			defer sessionWG.Done()
			defer close(done)
			b.relayDownlink(activeCtx, active, writeEv, func() {
				sessionMu.Lock()
				if session == active {
					audioEndSent = false
				}
				sessionMu.Unlock()
			})
			sessionMu.Lock()
			if session == active {
				session = nil
				sessionCancel = nil
				sessionDone = nil
				audioEndSent = false
			}
			sessionMu.Unlock()
			_ = active.Close()
		}(s, sCtx, doneCh)
		return nil
	}

	sendAudioEndOnce := func() {
		sessionMu.Lock()
		s := session
		already := audioEndSent
		if s != nil && !already {
			audioEndSent = true
		}
		sessionMu.Unlock()
		if s != nil && !already {
			_ = s.SendAudioEnd(ctx)
		}
	}

	waitHalfCloseDrain := func() {
		sessionMu.Lock()
		s := session
		done := sessionDone
		sessionMu.Unlock()
		if s == nil || done == nil {
			return
		}
		sendAudioEndOnce()
		timer := time.NewTimer(halfCloseDrainWait)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
		case <-ctx.Done():
		}
	}

	for {
		_ = conn.SetReadDeadline(time.Now().Add(b.idleTimeout()))
		ev, err := ReadEvent(r, b.Limits)
		if err != nil {
			if errors.Is(err, io.EOF) && ctx.Err() == nil {
				waitHalfCloseDrain()
				return nil
			}
			if ctx.Err() == nil {
				b.logger().Debug("wyoming: connection read ended", "remote", deviceID, "err", err)
				return err
			}
			return ctx.Err()
		}
		switch ev.Type {
		case "describe":
			if err := writeEv(b.infoEvent()); err != nil {
				return err
			}
		case "run-satellite":
			if name := strings.TrimSpace(stringField(ev.Data, "name")); name != "" {
				deviceID = name
			}
			if area := strings.TrimSpace(stringField(ev.Data, "area")); area != "" {
				areaID = area
				if roomName == "" {
					roomName = area
				}
			}
			if !controllerMode {
				if err := writeEv(Event{Type: "ping"}); err != nil {
					return err
				}
			}
		case "run-pipeline":
			// Satellites with on-device wake detection send `start_stage: "asr"`
			// (or `detection` + `audio-start`). Always-streaming `start_stage: "wake"`
			// expects server-side continuous wake detection, which this bridge does
			// not run; reject explicitly rather than silently dropping audio or
			// streaming ambient room audio to SpeechKit.
			startStage := strings.ToLower(strings.TrimSpace(stringField(ev.Data, "start_stage")))
			sessionMu.Lock()
			wakeUnsupported = startStage == "wake"
			sessionMu.Unlock()
			if startStage == "wake" {
				_ = writeEv(Event{Type: "error", Data: map[string]any{"code": "local_wake_required", "text": "enable on-device wake detection on the Wyoming satellite (start_stage=asr)"}})
			} else if startStage != "" && startStage != "asr" {
				_ = writeEv(Event{Type: "error", Data: map[string]any{"code": "unsupported_stage", "text": "only asr start stage is supported"}})
			}
		case "ping":
			if err := writeEv(Event{Type: "pong", Data: ev.Data}); err != nil {
				return err
			}
		case "detection":
			wakePhrase = strings.TrimSpace(stringField(ev.Data, "name"))
			sessionMu.Lock()
			wakeUnsupported = false
			sessionMu.Unlock()
			closeSession()
			if err := startSession(); err != nil {
				_ = writeEv(Event{Type: "error", Data: map[string]any{"code": "upstream_dial_failed", "text": "upstream voice session unavailable"}})
			}
		case "audio-start":
			rate, width, chans, ok := validateAudioFormat(
				intField(ev.Data, "rate", SpeechKitUplinkRate),
				intField(ev.Data, "width", 2),
				intField(ev.Data, "channels", 1),
			)
			if !ok {
				_ = writeEv(Event{Type: "error", Data: map[string]any{"code": "unsupported_audio_format", "text": "PCM16 mono/multi-channel 8-48 kHz required"}})
				continue
			}
			inRate, inWidth, inChannels = rate, width, chans
			uplinkResamp.reset()
			sessionMu.Lock()
			rejected := wakeUnsupported
			sessionMu.Unlock()
			if rejected {
				continue
			}
			if err := startSession(); err != nil {
				_ = writeEv(Event{Type: "error", Data: map[string]any{"code": "upstream_dial_failed", "text": "upstream voice session unavailable"}})
			}
		case "audio-chunk":
			rate, width, chans, ok := validateAudioFormat(
				intField(ev.Data, "rate", inRate),
				intField(ev.Data, "width", inWidth),
				intField(ev.Data, "channels", inChannels),
			)
			if !ok {
				_ = writeEv(Event{Type: "error", Data: map[string]any{"code": "unsupported_audio_format", "text": "PCM16 mono/multi-channel 8-48 kHz required"}})
				continue
			}
			sessionMu.Lock()
			rejected := wakeUnsupported
			sessionMu.Unlock()
			if rejected {
				continue
			}
			active := getSession()
			if active == nil {
				if err := startSession(); err != nil {
					_ = writeEv(Event{Type: "error", Data: map[string]any{"code": "upstream_dial_failed", "text": "upstream voice session unavailable"}})
					continue
				}
				active = getSession()
			}
			pcm, err := uplinkResamp.convert(ev.Payload, rate, width, chans)
			if err != nil {
				_ = writeEv(Event{Type: "error", Data: map[string]any{"code": "audio_chunk_too_large", "text": "audio chunk exceeds frame limit"}})
				continue
			}
			if len(pcm) > 0 && active != nil {
				if err := sendAudioChunked(ctx, active, pcm); err != nil {
					closeSession()
				}
			}
		case "audio-stop":
			sendAudioEndOnce()
		case "pause-satellite":
			if active := getSession(); active != nil {
				_ = active.SendCancel(ctx)
			}
			closeSession()
		case "played":
			// Satellite finished playing response audio.
		}
	}
}

func (b *Bridge) relayDownlink(ctx context.Context, s UpstreamSession, writeEv func(Event) error, onFollowUp func()) {
	outRate := b.downlinkRate()
	downResamp := &pcmResampler{targetRate: outRate}
	audioOpen := false
	closeAudio := func() {
		if !audioOpen {
			return
		}
		audioOpen = false
		_ = writeEv(Event{Type: "audio-stop"})
	}
	defer closeAudio()

	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-s.Events():
			if !ok {
				return
			}
			switch {
			case ev.Interrupted:
				downResamp.reset()
				closeAudio()
			case len(ev.Audio) > 0:
				pcm, err := downResamp.convert(ev.Audio, SpeechKitDownlinkRate, 2, 1)
				if err != nil || len(pcm) == 0 {
					continue
				}
				if !audioOpen {
					audioOpen = true
					if err := writeEv(Event{
						Type: "audio-start",
						Data: map[string]any{
							"rate":     outRate,
							"width":    2,
							"channels": 1,
						},
					}); err != nil {
						return
					}
				}
				if err := writeEv(Event{
					Type: "audio-chunk",
					Data: map[string]any{
						"rate":     outRate,
						"width":    2,
						"channels": 1,
					},
					Payload: pcm,
				}); err != nil {
					return
				}
			case ev.Type == "input_transcript" && ev.Done:
				// Wyoming `transcript` carries the user's ASR transcript, never assistant output.
				if strings.TrimSpace(ev.Text) != "" {
					_ = writeEv(Event{
						Type: "transcript",
						Data: map[string]any{"text": ev.Text},
					})
				}
			case ev.TurnEnded:
				closeAudio()
				// End the upstream session cleanly when the turn finishes without follow-up.
				if ev.ExpectsReply == nil || !*ev.ExpectsReply {
					return
				}
				if onFollowUp != nil {
					onFollowUp()
				}
			case ev.ErrorCode != "":
				closeAudio()
				_ = writeEv(Event{
					Type: "error",
					Data: map[string]any{
						"code": ev.ErrorCode,
						"text": ev.ErrorMessage,
					},
				})
				return
			case ev.SessionEnded:
				closeAudio()
				return
			}
		}
	}
}

func (b *Bridge) infoEvent() Event {
	name := strings.TrimSpace(b.Info.Name)
	if name == "" {
		name = "speechkit-wyoming"
	}
	desc := strings.TrimSpace(b.Info.Description)
	if desc == "" {
		desc = "SpeechKit Voice Agent Wyoming Satellite Bridge"
	}
	ver := strings.TrimSpace(b.Info.Version)
	if ver == "" {
		ver = "1.0.0"
	}
	attrURL := strings.TrimSpace(b.Info.AttributionURL)
	if attrURL == "" {
		attrURL = "https://github.com/kombifyio/SpeechKit"
	}
	attribution := map[string]any{
		"name": "SpeechKit",
		"url":  attrURL,
	}
	return Event{
		Type: "info",
		Data: map[string]any{
			"satellite": map[string]any{
				"name":        name,
				"description": desc,
				"attribution": attribution,
				"installed":   true,
				"version":     ver,
				"area":        b.Info.AreaID,
			},
		},
	}
}

func validateAudioFormat(rate, width, channels int) (int, int, int, bool) {
	if width != 2 {
		return 0, 0, 0, false
	}
	if rate < minSupportedRate || rate > maxSupportedRate {
		return 0, 0, 0, false
	}
	if channels < 1 || channels > maxSupportedChans {
		return 0, 0, 0, false
	}
	return rate, width, channels, true
}

func sendAudioChunked(ctx context.Context, s UpstreamSession, pcm []byte) error {
	n := len(pcm) - (len(pcm) % 2)
	for off := 0; off < n; off += maxWSBinaryChunk {
		end := off + maxWSBinaryChunk
		if end > n {
			end = n
		}
		if err := s.SendAudio(ctx, pcm[off:end]); err != nil {
			return err
		}
	}
	return nil
}

// pcmResampler converts PCM16 multi-channel audio at srcRate into mono S16 LE
// at targetRate while preserving continuous linear interpolation across chunk
// boundaries and enforcing bounded output allocations.
type pcmResampler struct {
	targetRate int
	lastSample int16
	hasLast    bool
	// phase is the fractional sample position in [0, step) relative to the start
	// of the next chunk (or the previous chunk's tail sample when hasLast is true).
	phase float64
}

func (r *pcmResampler) reset() {
	r.lastSample = 0
	r.hasLast = false
	r.phase = 0
}

func (r *pcmResampler) convert(in []byte, srcRate, width, channels int) ([]byte, error) {
	if len(in) == 0 {
		return nil, nil
	}
	rate, w, ch, ok := validateAudioFormat(srcRate, width, channels)
	if !ok {
		return nil, errors.New("wyoming: unsupported audio format")
	}
	frameBytes := w * ch
	frameCount := len(in) / frameBytes
	if frameCount == 0 {
		return nil, nil
	}
	estOutSamples := (int64(frameCount)*int64(r.targetRate))/int64(rate) + 4
	if estOutSamples <= 0 || estOutSamples*2 > maxResampledBytes {
		return nil, errors.New("wyoming: resampled audio chunk exceeds limit")
	}
	if ch == 1 && rate == r.targetRate {
		out := make([]byte, frameCount*2)
		copy(out, in[:frameCount*2])
		r.lastSample = int16(uint16(out[(frameCount-1)*2]) | uint16(out[(frameCount-1)*2+1])<<8)
		r.hasLast = true
		r.phase = 0
		return out, nil
	}

	mono := make([]int16, frameCount)
	for i := 0; i < frameCount; i++ {
		var sum int32
		base := i * frameBytes
		for c := 0; c < ch; c++ {
			off := base + c*2
			s := int16(uint16(in[off]) | uint16(in[off+1])<<8)
			sum += int32(s)
		}
		mono[i] = int16(sum / int32(ch))
	}
	if rate == r.targetRate {
		r.lastSample = mono[frameCount-1]
		r.hasLast = true
		r.phase = 0
		return encodeS16LE(mono), nil
	}

	step := float64(rate) / float64(r.targetRate)
	// When we have a trailing sample from the previous chunk, prepend it at
	// index 0 so positions in (0, 1) interpolate smoothly between lastSample
	// and mono[0]. Stop at limit = len(src)-1 so we never extrapolate past the
	// last known sample; the trailing interval [limit, limit+1) is interpolated
	// once the next chunk arrives.
	var src []int16
	pos := r.phase
	if r.hasLast {
		src = make([]int16, frameCount+1)
		src[0] = r.lastSample
		copy(src[1:], mono)
	} else {
		src = mono
	}

	limit := float64(len(src) - 1)
	out := make([]int16, 0, int(estOutSamples))
	if limit == 0 {
		// Single-sample first chunk: emit sample 0, hold phase for the boundary.
		if pos == 0 {
			out = append(out, src[0])
			pos += step
		}
		r.lastSample = mono[frameCount-1]
		r.hasLast = true
		r.phase = pos
		return encodeS16LE(out), nil
	}

	for pos < limit {
		idx := int(math.Floor(pos))
		frac := pos - float64(idx)
		a := float64(src[idx])
		b := float64(src[idx+1])
		out = append(out, int16(math.Round(a+(b-a)*frac)))
		if len(out)*2 > maxResampledBytes {
			return nil, errors.New("wyoming: resampled audio chunk exceeds limit")
		}
		pos += step
	}
	r.phase = pos - limit
	r.lastSample = mono[frameCount-1]
	r.hasLast = true
	return encodeS16LE(out), nil
}

func encodeS16LE(samples []int16) []byte {
	out := make([]byte, len(samples)*2)
	for i, s := range samples {
		u := uint16(s)
		out[i*2] = byte(u)
		out[i*2+1] = byte(u >> 8)
	}
	return out
}
