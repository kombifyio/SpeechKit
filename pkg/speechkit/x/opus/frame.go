// Package opus provides pure-Go RFC 6716 Opus packet validation, framing
// inspection, and capability negotiation for SpeechKit voiceagent.v1 binary
// WebSocket audio transport.
//
// Satellites that advertise `device_capabilities.audio_in.codec = "opus"` or
// `device_capabilities.audio_out.codec = "opus"` reduce Wi-Fi / cellular
// voice bandwidth from ~256-384 kbps (PCM16) down to ~16-24 kbps while
// remaining backwards-compatible with PCM16 clients.
package opus

import (
	"errors"
	"strings"
	"time"
)

const (
	// CodecPCM16 is the default uncompressed voiceagent.v1 wire format.
	CodecPCM16 = "pcm16"
	// CodecOpus is the low-bandwidth RFC 6716 Opus wire format.
	CodecOpus = "opus"
	// MaxFrameBytes is the RFC 6716 maximum encoded size of a single Opus frame.
	MaxFrameBytes = 1275
	// MaxPacketDuration is the RFC 6716 §3.2.5 maximum total packet duration (120 ms).
	MaxPacketDuration = 120 * time.Millisecond
	// MaxPacketBytes bounds a single Opus packet accepted on the voice WS.
	MaxPacketBytes = 4096
)

var (
	// ErrEmptyPacket indicates a zero-length binary audio frame.
	ErrEmptyPacket = errors.New("opus: empty packet")
	// ErrPacketTooLarge indicates an oversized Opus packet.
	ErrPacketTooLarge = errors.New("opus: packet exceeds max size")
	// ErrMalformedPacket indicates a truncated or invalid RFC 6716 framing header.
	ErrMalformedPacket = errors.New("opus: malformed packet")
)

// TOC describes the decoded RFC 6716 Table-of-Contents byte and validated
// frame structure of an Opus packet.
type TOC struct {
	Config        uint8
	Stereo        bool
	FrameCode     uint8
	VBR           bool
	HasPadding    bool
	FrameDuration time.Duration
	FrameCount    int
}

// ParseTOC validates the RFC 6716 §3.2 TOC byte, frame lengths, CBR/VBR
// framing, padding, per-frame 1,275-byte ceiling, and 120 ms duration ceiling.
func ParseTOC(pkt []byte) (TOC, error) {
	if len(pkt) == 0 {
		return TOC{}, ErrEmptyPacket
	}
	if len(pkt) > MaxPacketBytes {
		return TOC{}, ErrPacketTooLarge
	}
	b0 := pkt[0]
	cfg := b0 >> 3
	stereo := (b0 & 0x04) != 0
	code := b0 & 0x03
	dur := configFrameDuration(cfg)
	rest := pkt[1:]

	var (
		frames     int
		vbr        bool
		hasPadding bool
	)

	switch code {
	case 0:
		// RFC 6716 §3.2.2: 1 frame; 0..1275 bytes.
		if len(rest) > MaxFrameBytes {
			return TOC{}, ErrMalformedPacket
		}
		frames = 1

	case 1:
		// RFC 6716 §3.2.3: 2 equal-size frames; total remaining bytes must be even
		// and each frame <= 1275 bytes (zero-length DTX frames are valid).
		if len(rest)%2 != 0 || len(rest)/2 > MaxFrameBytes {
			return TOC{}, ErrMalformedPacket
		}
		frames = 2

	case 2:
		// RFC 6716 §3.2.4: 2 different-size frames; frame 1 length is 1-or-2 byte coded.
		f1Len, consumed, err := decodeFrameLength(rest)
		if err != nil {
			return TOC{}, err
		}
		rem := len(rest) - consumed
		if f1Len > rem {
			return TOC{}, ErrMalformedPacket
		}
		f2Len := rem - f1Len
		if f2Len > MaxFrameBytes {
			return TOC{}, ErrMalformedPacket
		}
		frames = 2
		vbr = true

	case 3:
		// RFC 6716 §3.2.5: arbitrary number of frames (1..48), max total 120 ms.
		if len(rest) < 1 {
			return TOC{}, ErrMalformedPacket
		}
		fb := rest[0]
		vbr = (fb & 0x80) != 0
		hasPadding = (fb & 0x40) != 0
		frames = int(fb & 0x3F)
		if frames <= 0 || frames > 48 {
			return TOC{}, ErrMalformedPacket
		}
		if dur*time.Duration(frames) > MaxPacketDuration {
			return TOC{}, ErrMalformedPacket
		}
		pos := 1
		padBytes := 0
		if hasPadding {
			for {
				if pos >= len(rest) {
					return TOC{}, ErrMalformedPacket
				}
				p := int(rest[pos])
				pos++
				if p == 255 {
					padBytes += 254
				} else {
					padBytes += p
					break
				}
			}
			if padBytes > len(rest)-pos {
				return TOC{}, ErrMalformedPacket
			}
		}
		payloadEnd := len(rest) - padBytes
		if !vbr {
			rem := payloadEnd - pos
			if rem < 0 || rem%frames != 0 || rem/frames > MaxFrameBytes {
				return TOC{}, ErrMalformedPacket
			}
		} else {
			// VBR encodes lengths for the first M-1 frames; the Mth frame consumes the remainder.
			frameSum := 0
			for i := 0; i < frames-1; i++ {
				fl, consumed, err := decodeFrameLength(rest[pos:payloadEnd])
				if err != nil {
					return TOC{}, err
				}
				pos += consumed
				frameSum += fl
			}
			lastLen := (payloadEnd - pos) - frameSum
			if lastLen < 0 || lastLen > MaxFrameBytes {
				return TOC{}, ErrMalformedPacket
			}
		}
	}

	return TOC{
		Config:        cfg,
		Stereo:        stereo,
		FrameCode:     code,
		VBR:           vbr,
		HasPadding:    hasPadding,
		FrameDuration: dur,
		FrameCount:    frames,
	}, nil
}

// decodeFrameLength parses an RFC 6716 §3.2.1 1-or-2 byte frame length coding.
func decodeFrameLength(b []byte) (length int, consumed int, err error) {
	if len(b) < 1 {
		return 0, 0, ErrMalformedPacket
	}
	b0 := int(b[0])
	if b0 < 252 {
		return b0, 1, nil
	}
	if len(b) < 2 {
		return 0, 0, ErrMalformedPacket
	}
	fl := 4*int(b[1]) + b0
	if fl > MaxFrameBytes {
		return 0, 0, ErrMalformedPacket
	}
	return fl, 2, nil
}

// PacketDuration returns the total audio duration represented by pkt.
func PacketDuration(pkt []byte) (time.Duration, error) {
	toc, err := ParseTOC(pkt)
	if err != nil {
		return 0, err
	}
	return toc.FrameDuration * time.Duration(toc.FrameCount), nil
}

// NegotiateCodec selects the wire codec given a client's requested codec and
// whether the server side has an active Opus transcoder bound. Always falls
// back safely to CodecPCM16 when Opus is unrequested or unsupported.
func NegotiateCodec(requested string, opusEnabled bool) string {
	if opusEnabled && strings.EqualFold(strings.TrimSpace(requested), CodecOpus) {
		return CodecOpus
	}
	return CodecPCM16
}

// configFrameDuration maps RFC 6716 Table 2 configuration numbers (0..31)
// to their per-frame duration.
func configFrameDuration(cfg uint8) time.Duration {
	switch {
	case cfg <= 11:
		switch cfg % 4 {
		case 0:
			return 10 * time.Millisecond
		case 1:
			return 20 * time.Millisecond
		case 2:
			return 40 * time.Millisecond
		default:
			return 60 * time.Millisecond
		}
	case cfg <= 15:
		if cfg%2 == 0 {
			return 10 * time.Millisecond
		}
		return 20 * time.Millisecond
	default:
		switch (cfg - 16) % 4 {
		case 0:
			return 2500 * time.Microsecond
		case 1:
			return 5 * time.Millisecond
		case 2:
			return 10 * time.Millisecond
		default:
			return 20 * time.Millisecond
		}
	}
}
