// Package satellite implements a lightweight, pure-Go edge voice satellite
// runtime for Linux, Raspberry Pi, macOS, and Windows hosts.
//
// Capture runs continuously on its own goroutine and never stalls on dialing
// or WebSocket I/O: frames flow through a bounded pre-roll ring buffer and
// handoff queue so speech onset is preserved across connection startup.
package satellite

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/wyoming"
)

const (
	CaptureSampleRate  = 16000
	PlaybackSampleRate = 24000
	DefaultPrerollMs   = 1200
	MaxLocalTimers     = 8
	maxRecentRings     = 64
	frameBytes20ms     = 640  // 20 ms @ 16 kHz S16 LE mono
	captureQueueFrames = 1000 // 20 seconds of decoupled capture retention across dial/failover
	eofDrainTimeout    = 15 * time.Second
)

// Config configures one standalone SpeechKit edge satellite daemon.
type Config struct {
	// ServerURLs is an ordered failover list (e.g. local LAN URL, then remote URL).
	ServerURLs []string
	// BasePath defaults to "/v1".
	BasePath string
	// BearerToken authenticates session minting when required.
	BearerToken string
	// AllowInsecureTokenTransport allows bearer tokens over non-local http/ws (default false).
	AllowInsecureTokenTransport bool
	// Provider optionally selects a voiceagent backend.
	Provider string
	// Mode is "oneshot" (Assist) or "conversation" (Voice Agent).
	Mode string
	// Locale is the BCP-47 session language (e.g. "de-DE", "en-US").
	Locale string
	// DeviceID uniquely identifies this satellite for multi-device wake arbitration.
	DeviceID string
	// AreaID is the structured room/area slug (e.g. "kitchen").
	AreaID string
	// RoomName is the spoken room name (e.g. "Küche").
	RoomName string
	// WakePhrase optionally attaches a wake candidate phrase on start.
	WakePhrase string
	// Duplex is "half_duplex", "full_energy", or "full_aec". Defaults to "half_duplex".
	Duplex string
	// PrerollMs is how many milliseconds of pre-speech audio to retain (default 1200).
	PrerollMs int
	// ActivationSNRDB is the dB above the adaptive ambient floor required to open a turn (default 12).
	ActivationSNRDB float64
	// SilenceHoldMs is how long quiet frames continue before sending audio_end (default 900).
	SilenceHoldMs int
	// Logger overrides slog.Default().
	Logger *slog.Logger
}

// RingBuffer stores the most recent N bytes of 16 kHz PCM16 audio without
// allocating on the hot capture path.
type RingBuffer struct {
	mu   sync.Mutex
	buf  []byte
	head int
	full bool
}

// NewRingBuffer creates a pre-roll buffer sized for durationMs at 16 kHz S16 mono.
func NewRingBuffer(durationMs int) *RingBuffer {
	if durationMs <= 0 {
		durationMs = DefaultPrerollMs
	}
	size := (CaptureSampleRate * 2 * durationMs) / 1000
	if size%2 != 0 {
		size++
	}
	return &RingBuffer{buf: make([]byte, size)}
}

// Write appends pcm into the circular buffer.
func (r *RingBuffer) Write(pcm []byte) {
	if len(pcm) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(pcm) >= len(r.buf) {
		copy(r.buf, pcm[len(pcm)-len(r.buf):])
		r.head = 0
		r.full = true
		return
	}
	n := copy(r.buf[r.head:], pcm)
	if n < len(pcm) {
		copy(r.buf, pcm[n:])
		r.head = len(pcm) - n
		r.full = true
	} else {
		r.head += n
		if r.head >= len(r.buf) {
			r.head = 0
			r.full = true
		}
	}
}

// Snapshot returns a chronological copy of the buffered pre-roll PCM.
func (r *RingBuffer) Snapshot() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.full {
		out := make([]byte, r.head)
		copy(out, r.buf[:r.head])
		return out
	}
	out := make([]byte, len(r.buf))
	n := copy(out, r.buf[r.head:])
	copy(out[n:], r.buf[:r.head])
	return out
}

// NoiseFloor tracks ambient microphone energy in dBFS using bounded EWMA so
// loud or quiet rooms adapt cleanly without locking onto speech.
type NoiseFloor struct {
	mu          sync.Mutex
	floorDB     float64
	initialized bool
}

// Observe updates the ambient floor estimate and returns (rmsDB, snrDB).
func (n *NoiseFloor) Observe(pcm []byte, speechActive bool) (rmsDB, snrDB float64) {
	rmsDB = PCM16RMSDB(pcm)
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.initialized {
		n.floorDB = math.Max(-75, math.Min(-25, rmsDB))
		n.initialized = true
	} else if !speechActive {
		alpha := 0.04
		if rmsDB < n.floorDB {
			alpha = 0.12
		}
		n.floorDB = n.floorDB*(1-alpha) + rmsDB*alpha
		if n.floorDB < -78 {
			n.floorDB = -78
		}
		if n.floorDB > -22 {
			n.floorDB = -22
		}
	}
	return rmsDB, rmsDB - n.floorDB
}

// PCM16RMSDB computes the root-mean-square level in dBFS (-96..0) of S16 LE mono PCM.
func PCM16RMSDB(pcm []byte) float64 {
	count := len(pcm) / 2
	if count == 0 {
		return -96
	}
	var sum float64
	for i := 0; i < count; i++ {
		s := float64(int16(binary.LittleEndian.Uint16(pcm[i*2:]))) / 32768.0
		sum += s * s
	}
	rms := math.Sqrt(sum / float64(count))
	if rms <= 1e-5 {
		return -96
	}
	return 20 * math.Log10(rms)
}

// LocalDeviceState executes SpeechKit `device_action` events on the satellite
// (local timers with synthesized chime, volume_set, volume_delta, mute).
type LocalDeviceState struct {
	mu          sync.Mutex
	closed      bool
	nextGen     uint64
	volumePct   int
	muted       bool
	timers      map[string]*localTimer
	recentRings map[string]struct{}
	ringOrder   []string
	onChime     func(pcm24k []byte)
	logger      *slog.Logger
}

type localTimer struct {
	id    string
	label string
	gen   uint64
	timer *time.Timer
}

// NewLocalDeviceState creates a local edge action controller.
func NewLocalDeviceState(onChime func(pcm24k []byte), logger *slog.Logger) *LocalDeviceState {
	if logger == nil {
		logger = slog.Default()
	}
	return &LocalDeviceState{
		volumePct:   100,
		timers:      make(map[string]*localTimer),
		recentRings: make(map[string]struct{}),
		onChime:     onChime,
		logger:      logger,
	}
}

// Apply executes one SpeechKit device_action receipt.
func (d *LocalDeviceState) Apply(action string, payload map[string]any) {
	switch strings.TrimSpace(action) {
	case "timer_set":
		id := strArg(payload, "id")
		sec := intArg(payload, "duration_seconds")
		if id == "" || sec <= 0 || sec > 86400 {
			return
		}
		label := strArg(payload, "label")
		d.armTimer(id, label, time.Duration(sec)*time.Second)
	case "timer_cancel":
		cancelAll, _ := payload["all"].(bool)
		id := strArg(payload, "id")
		label := strArg(payload, "label")
		d.cancelTimer(id, label, cancelAll)
	case "timer_ring":
		id := strArg(payload, "id")
		if id == "" {
			return
		}
		d.fireServerRing(id, strArg(payload, "label"))
	case "volume_set":
		pct, ok := optIntArg(payload, "volume_pct")
		if !ok {
			return
		}
		d.mu.Lock()
		d.volumePct = clampInt(pct, 0, 100)
		if d.volumePct > 0 {
			d.muted = false
		}
		d.mu.Unlock()
	case "volume_delta":
		delta, ok := optIntArg(payload, "delta")
		if !ok || delta < -100 || delta > 100 {
			return
		}
		d.mu.Lock()
		d.volumePct = clampInt(d.volumePct+delta, 0, 100)
		if d.volumePct > 0 && delta > 0 {
			d.muted = false
		}
		d.mu.Unlock()
	case "mute":
		muted, ok := payload["muted"].(bool)
		if !ok {
			return
		}
		d.mu.Lock()
		d.muted = muted
		d.mu.Unlock()
	}
}

// ScalePCM16 scales playback PCM16 LE mono according to the current volume/mute state.
func (d *LocalDeviceState) ScalePCM16(pcm []byte) []byte {
	d.mu.Lock()
	vol := d.volumePct
	muted := d.muted
	d.mu.Unlock()
	if len(pcm) == 0 || (!muted && vol >= 100) {
		return pcm
	}
	if muted || vol <= 0 {
		return make([]byte, len(pcm))
	}
	gain := float64(vol) / 100.0
	out := make([]byte, len(pcm))
	count := len(pcm) / 2
	for i := 0; i < count; i++ {
		s := int16(binary.LittleEndian.Uint16(pcm[i*2:]))
		scaled := int(math.Round(float64(s) * gain))
		if scaled > 32767 {
			scaled = 32767
		}
		if scaled < -32768 {
			scaled = -32768
		}
		binary.LittleEndian.PutUint16(out[i*2:], uint16(int16(scaled)))
	}
	return out
}

// Close marks the device state closed and stops all pending local timers.
func (d *LocalDeviceState) Close() {
	d.mu.Lock()
	d.closed = true
	for id, t := range d.timers {
		t.timer.Stop()
		delete(d.timers, id)
	}
	d.mu.Unlock()
}

func (d *LocalDeviceState) armTimer(id, label string, dur time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	if existing, ok := d.timers[id]; ok {
		existing.timer.Stop()
		delete(d.timers, id)
	}
	if len(d.timers) >= MaxLocalTimers {
		return
	}
	// Re-arming an explicit ID clears any prior dedup entry so a reused ID can ring.
	delete(d.recentRings, id)
	d.nextGen++
	gen := d.nextGen
	lt := &localTimer{id: id, label: label, gen: gen}
	lt.timer = time.AfterFunc(dur, func() {
		d.fireLocalTimer(id, label, gen)
	})
	d.timers[id] = lt
}

func (d *LocalDeviceState) cancelTimer(id, label string, all bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if all {
		for k, t := range d.timers {
			t.timer.Stop()
			delete(d.timers, k)
		}
		return
	}
	if id != "" {
		if t, ok := d.timers[id]; ok {
			t.timer.Stop()
			delete(d.timers, id)
		}
		return
	}
	if label != "" {
		for k, t := range d.timers {
			if strings.EqualFold(strings.TrimSpace(t.label), label) {
				t.timer.Stop()
				delete(d.timers, k)
			}
		}
	}
}

func (d *LocalDeviceState) fireLocalTimer(id, label string, gen uint64) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	cur, ok := d.timers[id]
	if !ok || cur.gen != gen {
		// Stale callback from a cancelled or replaced timer: ignore.
		d.mu.Unlock()
		return
	}
	delete(d.timers, id)
	onChime := d.claimRingLocked(id)
	d.mu.Unlock()

	if onChime != nil {
		d.logger.Info("satellite: timer ringing", "timer_id", id, "label", label)
		onChime(d.ScalePCM16(SynthesizeChimePCM24k()))
	}
}

func (d *LocalDeviceState) fireServerRing(id, label string) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	if cur, ok := d.timers[id]; ok {
		cur.timer.Stop()
		delete(d.timers, id)
	}
	onChime := d.claimRingLocked(id)
	d.mu.Unlock()

	if onChime != nil {
		d.logger.Info("satellite: timer ringing", "timer_id", id, "label", label)
		onChime(d.ScalePCM16(SynthesizeChimePCM24k()))
	}
}

func (d *LocalDeviceState) claimRingLocked(id string) func([]byte) {
	if _, already := d.recentRings[id]; already {
		return nil
	}
	d.recentRings[id] = struct{}{}
	d.ringOrder = append(d.ringOrder, id)
	for len(d.ringOrder) > maxRecentRings {
		old := d.ringOrder[0]
		d.ringOrder = d.ringOrder[1:]
		delete(d.recentRings, old)
	}
	return d.onChime
}

// SynthesizeChimePCM24k builds a pleasant two-pulse 24 kHz S16 LE mono bell chime.
func SynthesizeChimePCM24k() []byte {
	const durationSec = 0.72
	total := int(PlaybackSampleRate * durationSec)
	out := make([]byte, total*2)
	pulses := []float64{0.0, 0.28}
	for i := 0; i < total; i++ {
		t := float64(i) / PlaybackSampleRate
		var acc float64
		for _, start := range pulses {
			local := t - start
			if local < 0 || local > 0.36 {
				continue
			}
			attack := math.Min(1.0, local/0.008)
			decay := math.Exp(-local * 9.5)
			env := attack * decay
			acc += env * (0.26*math.Sin(2*math.Pi*880*local) +
				0.14*math.Sin(2*math.Pi*1318.51*local) +
				0.06*math.Sin(2*math.Pi*1760*local))
		}
		if acc > 0.9 {
			acc = 0.9
		}
		if acc < -0.9 {
			acc = -0.9
		}
		s16 := int16(math.Round(acc * 32767.0))
		binary.LittleEndian.PutUint16(out[i*2:], uint16(s16))
	}
	return out
}

type capturedFrame struct {
	seq   uint64
	pcm   []byte
	rmsDB float64
	snrDB float64
	at    time.Time
}

// Runner drives a decoupled capture/playback satellite loop over raw 16 kHz
// S16 LE mono input and 24 kHz S16 LE mono output streams.
type Runner struct {
	Config Config
	Dialer wyoming.SessionDialer
	Input  io.Reader
	Output io.Writer
}

// Run spawns a continuous non-blocking capture goroutine and manages SpeechKit
// sessions, explicit turn lifecycles, and local device actions until ctx ends
// or Input closes.
func (r *Runner) Run(ctx context.Context) error {
	if r.Input == nil {
		return errors.New("satellite: Input reader is required")
	}
	dialer := r.Dialer
	if dialer == nil {
		dialer = &wyoming.WebSocketDialer{
			ServerURLs:                  r.Config.ServerURLs,
			BasePath:                    r.Config.BasePath,
			BearerToken:                 r.Config.BearerToken,
			AllowInsecureTokenTransport: r.Config.AllowInsecureTokenTransport,
			Provider:                    r.Config.Provider,
			Mode:                        r.Config.Mode,
		}
	}
	logger := r.Config.Logger
	if logger == nil {
		logger = slog.Default()
	}

	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()

	var (
		outMu     sync.Mutex
		outputErr error
	)
	writeOut := func(pcm []byte) {
		if r.Output == nil || len(pcm) == 0 {
			return
		}
		outMu.Lock()
		defer outMu.Unlock()
		if outputErr != nil {
			return
		}
		if _, err := r.Output.Write(pcm); err != nil {
			outputErr = err
			logger.Warn("satellite: playback write failed", "err", err)
			runCancel()
		}
	}

	deviceState := NewLocalDeviceState(writeOut, logger)
	defer deviceState.Close()

	prerollMs := r.Config.PrerollMs
	if prerollMs <= 0 {
		prerollMs = DefaultPrerollMs
	}
	preroll := NewRingBuffer(prerollMs)
	floor := &NoiseFloor{}
	snrThresh := r.Config.ActivationSNRDB
	if snrThresh <= 0 {
		snrThresh = 12.0
	}
	silenceHold := time.Duration(r.Config.SilenceHoldMs) * time.Millisecond
	if silenceHold <= 0 {
		silenceHold = 900 * time.Millisecond
	}
	oneshotMode := strings.EqualFold(strings.TrimSpace(r.Config.Mode), "oneshot") || strings.TrimSpace(r.Config.Mode) == ""

	frames := make(chan capturedFrame, captureQueueFrames)
	captureErrCh := make(chan error, 1)
	var speechActiveMu sync.Mutex
	speechActive := false
	setSpeechActive := func(v bool) {
		speechActiveMu.Lock()
		speechActive = v
		speechActiveMu.Unlock()
	}
	isSpeechActive := func() bool {
		speechActiveMu.Lock()
		defer speechActiveMu.Unlock()
		return speechActive
	}

	// Dedicated capture goroutine: microphone reads NEVER block on dialing or WS I/O.
	// Preroll is updated strictly by the consumer loop in frame order so pre-roll
	// snapshots and queued post-dial frames never duplicate or overlap.
	go func() {
		defer close(frames)
		buf := make([]byte, frameBytes20ms)
		var seq uint64
		for {
			if runCtx.Err() != nil {
				captureErrCh <- nil
				return
			}
			if _, err := io.ReadFull(r.Input, buf); err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					captureErrCh <- nil
					return
				}
				captureErrCh <- err
				return
			}
			seq++
			chunk := append([]byte(nil), buf...)
			rmsDB, snrDB := floor.Observe(chunk, isSpeechActive())
			cf := capturedFrame{seq: seq, pcm: chunk, rmsDB: rmsDB, snrDB: snrDB, at: time.Now()}
			select {
			case frames <- cf:
			default:
				// Drop oldest frame only if >20s of capture backed up.
				select {
				case <-frames:
				default:
				}
				select {
				case frames <- cf:
				default:
				}
			}
		}
	}()

	var (
		session          wyoming.UpstreamSession
		sessionCancel    context.CancelFunc
		sessionDone      chan struct{}
		turnDoneCh       chan bool // carries expectsReply
		sessionWG        sync.WaitGroup
		lastSpeechAt     time.Time
		voicedFrames     int
		turnHasSpeech    bool
		audioEndSent     bool
		pendingPCM       []byte
		pendingRMS       float64
		pendingSNR       float64
		pendingSince     time.Time
		pendingLastRetry time.Time
		pendingSpeechAt  time.Time
	)
	const (
		maxPendingPCMBytes   = CaptureSampleRate * 2 * 10
		maxPendingAge        = 8 * time.Second
		pendingRetryInterval = 250 * time.Millisecond
	)

	closeSession := func() {
		if sessionCancel != nil {
			sessionCancel()
			sessionCancel = nil
		}
		if session != nil {
			_ = session.Close()
			session = nil
		}
		sessionDone = nil
		turnDoneCh = nil
		turnHasSpeech = false
		audioEndSent = false
		setSpeechActive(false)
		sessionWG.Wait()
	}
	defer closeSession()

	openSession := func(snap []byte, rms, snr float64, speechAt time.Time) bool {
		sCtx, sCancel := context.WithCancel(runCtx)
		sess, err := dialer.Dial(sCtx, wyoming.StartOptions{
			DeviceID:       r.Config.DeviceID,
			AreaID:         r.Config.AreaID,
			RoomName:       r.Config.RoomName,
			Locale:         r.Config.Locale,
			WakePhrase:     r.Config.WakePhrase,
			PrerollMs:      prerollMs,
			RMSDB:          &rms,
			SNRDB:          &snr,
			Duplex:         r.Config.Duplex,
			Actions:        []string{"timer", "volume", "mute"},
			MaxLocalTimers: MaxLocalTimers,
		})
		if err != nil {
			sCancel()
			logger.Warn("satellite: failed to dial voice session", "err", err)
			return false
		}
		if len(snap) > 0 {
			if err := sess.SendAudio(sCtx, snap); err != nil {
				sCancel()
				_ = sess.Close()
				logger.Warn("satellite: failed to send captured speech", "err", err)
				return false
			}
		}
		session = sess
		sessionCancel = sCancel
		sessionDone = make(chan struct{})
		turnDoneCh = make(chan bool, 4)
		lastSpeechAt = speechAt
		turnHasSpeech = true
		audioEndSent = false
		setSpeechActive(true)

		sessionWG.Add(1)
		go func(s wyoming.UpstreamSession, c context.Context, done chan struct{}, turnDone chan bool) {
			defer sessionWG.Done()
			defer close(done)
			for {
				select {
				case <-c.Done():
					return
				case ev, ok := <-s.Events():
					if !ok {
						return
					}
					switch {
					case len(ev.Audio) > 0:
						writeOut(deviceState.ScalePCM16(ev.Audio))
					case ev.Type == "device_action":
						deviceState.Apply(ev.DeviceAction, ev.DevicePayload)
					case ev.TurnEnded:
						// Never end playback on output_transcript alone; wait for explicit turn_end
						// so providers that finalize text before finishing audio drain completely.
						expects := ev.ExpectsReply != nil && *ev.ExpectsReply
						if oneshotMode && !expects {
							return
						}
						select {
						case turnDone <- expects:
						default:
						}
					case ev.ErrorCode != "":
						logger.Warn("satellite: server voice error", "code", ev.ErrorCode)
						return
					case ev.SessionEnded:
						return
					}
				}
			}
		}(sess, sCtx, sessionDone, turnDoneCh)
		return true
	}

	queuePending := func(snap []byte, rms, snr float64, at time.Time) {
		pendingPCM = append([]byte(nil), snap...)
		if len(pendingPCM) > maxPendingPCMBytes {
			pendingPCM = pendingPCM[len(pendingPCM)-maxPendingPCMBytes:]
		}
		pendingRMS = rms
		pendingSNR = snr
		pendingSince = at
		pendingLastRetry = at
		pendingSpeechAt = at
		setSpeechActive(true)
	}

	for {
		var doneSig <-chan struct{}
		if sessionDone != nil {
			doneSig = sessionDone
		}
		var turnSig <-chan bool
		if turnDoneCh != nil {
			turnSig = turnDoneCh
		}

		select {
		case <-runCtx.Done():
			outMu.Lock()
			err := outputErr
			outMu.Unlock()
			if err != nil {
				return err
			}
			return ctx.Err()
		case <-doneSig:
			closeSession()
		case expectsReply := <-turnSig:
			// Server finished its turn: close in one-shot unless a follow-up reply is expected;
			// otherwise stay open and wait for the user to speak again before arming silence hold.
			if oneshotMode && !expectsReply {
				closeSession()
			} else {
				audioEndSent = false
				turnHasSpeech = false
			}
		case cf, ok := <-frames:
			if !ok {
				// Input EOF: if a speech utterance is still pending redial, make one final
				// attempt to deliver it; then flush any active turn and wait boundedly for reply drain.
				if session == nil && len(pendingPCM) > 0 {
					if openSession(pendingPCM, pendingRMS, pendingSNR, pendingSpeechAt) {
						pendingPCM = nil
					}
				}
				if session != nil && sessionDone != nil {
					if turnHasSpeech && !audioEndSent {
						audioEndSent = true
						_ = session.SendAudioEnd(runCtx)
					}
					timer := time.NewTimer(eofDrainTimeout)
					select {
					case <-sessionDone:
					case <-timer.C:
					case <-runCtx.Done():
					}
					timer.Stop()
				}
				closeSession()
				outMu.Lock()
				pErr := outputErr
				outMu.Unlock()
				if pErr != nil {
					return pErr
				}
				return <-captureErrCh
			}
			preroll.Write(cf.pcm)
			isSpeech := cf.snrDB >= snrThresh && cf.rmsDB > -52

			if session == nil {
				if len(pendingPCM) > 0 {
					// Keep capturing frames while retrying a failed dial/redial so a short
					// utterance followed by silence is never lost (Golden Rule 1).
					pendingPCM = append(pendingPCM, cf.pcm...)
					if len(pendingPCM) > maxPendingPCMBytes {
						pendingPCM = pendingPCM[len(pendingPCM)-maxPendingPCMBytes:]
					}
					if isSpeech {
						pendingSpeechAt = cf.at
					}
					if cf.at.Sub(pendingSince) > maxPendingAge {
						pendingPCM = nil
						setSpeechActive(false)
						continue
					}
					if cf.at.Sub(pendingLastRetry) >= pendingRetryInterval {
						pendingLastRetry = cf.at
						if openSession(pendingPCM, pendingRMS, pendingSNR, pendingSpeechAt) {
							if !isSpeech && cf.at.Sub(lastSpeechAt) >= silenceHold {
								if err := session.SendAudioEnd(runCtx); err != nil {
									closeSession()
									continue
								}
								audioEndSent = true
							}
							pendingPCM = nil
						}
					}
					continue
				}
				if isSpeech {
					voicedFrames++
					if voicedFrames >= 3 {
						voicedFrames = 0
						snap := preroll.Snapshot()
						if !openSession(snap, cf.rmsDB, cf.snrDB, cf.at) {
							queuePending(snap, cf.rmsDB, cf.snrDB, cf.at)
						}
					}
				} else {
					voicedFrames = 0
				}
				continue
			}

			// Active session lifecycle: once audio_end has been sent for a turn,
			// stop streaming quiet mic frames until the server finishes the turn.
			// If the user begins speaking over the reply (barge-in), preserve
			// speech immediately in BOTH conversation and one-shot modes (Golden Rule 1).
			if audioEndSent {
				if isSpeech {
					if oneshotMode {
						voicedFrames++
						if voicedFrames >= 3 {
							voicedFrames = 0
							_ = session.SendCancel(runCtx)
							closeSession()
							// Start a fresh turn immediately with the pre-roll containing this speech;
							// if redial fails, retain the captured audio for bounded retry.
							snap := preroll.Snapshot()
							if !openSession(snap, cf.rmsDB, cf.snrDB, cf.at) {
								queuePending(snap, cf.rmsDB, cf.snrDB, cf.at)
							}
						}
					} else {
						audioEndSent = false
						turnHasSpeech = true
						lastSpeechAt = cf.at
						if err := session.SendAudio(runCtx, cf.pcm); err != nil {
							closeSession()
						}
					}
				} else {
					voicedFrames = 0
				}
				continue
			}

			// Between turns in conversation/follow-up mode, wait for new speech
			// before arming silence-hold so quiet room frames do not spam audio_end.
			if !turnHasSpeech {
				if !isSpeech {
					continue
				}
				turnHasSpeech = true
				lastSpeechAt = cf.at
			}

			if err := session.SendAudio(runCtx, cf.pcm); err != nil {
				closeSession()
				continue
			}
			if isSpeech {
				lastSpeechAt = cf.at
			} else if cf.at.Sub(lastSpeechAt) >= silenceHold {
				audioEndSent = true
				if err := session.SendAudioEnd(runCtx); err != nil {
					closeSession()
				}
			}
		}
	}
}

func strArg(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, _ := m[key].(string)
	return strings.TrimSpace(v)
}

func intArg(m map[string]any, key string) int {
	v, _ := optIntArg(m, key)
	return v
}

func optIntArg(m map[string]any, key string) (int, bool) {
	if m == nil {
		return 0, false
	}
	switch v := m[key].(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		return int(math.Round(v)), true
	case int:
		return v, true
	case int64:
		return int(v), true
	default:
		return 0, false
	}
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
