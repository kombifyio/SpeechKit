// Package pcmresample holds the PCM16 rate conversion shared by the
// realtime Voice Agent providers and the realtime STT adapters, so an STT
// adapter does not link the Voice Agent package for it.
package pcmresample

import (
	"encoding/base64"
	"encoding/json"
)

// Microphone capture runs at 16 kHz; the realtime providers that need PCM
// input want 24 kHz. Both rates are protocol facts, not tuning knobs.
const (
	MicSampleRate      = 16000
	UpsampledInputRate = 24000
)

// UpsampleMicPCM16Mono linearly interpolates a 16-bit signed little-endian PCM
// mono buffer from SpeechKit's mic rate to OpenAI's input rate. For the 16 kHz
// to 24 kHz path
// (ratio 2:3) the cost is negligible compared to the WS round-trip; CPU
// profiling at scale should still consider replacing this with a polyphase
// FIR resampler if it shows up as a hot path.
func UpsampleMicPCM16Mono(src []byte) []byte {
	if MicSampleRate == UpsampledInputRate || len(src) < 2 {
		return src
	}
	srcSampleCount := len(src) / 2
	dstSampleCount := upsampledSampleCount(srcSampleCount)
	if dstSampleCount == 0 {
		return nil
	}
	dst := make([]byte, dstSampleCount*2)
	upsampleInto(dst, src, srcSampleCount, 0)
	return dst
}

func upsampledSampleCount(srcSampleCount int) int {
	return srcSampleCount * UpsampledInputRate / MicSampleRate
}

// upsampleInto writes output samples first, first+1, ... of the upsampled
// stream into dst (len(dst)/2 samples). Samples are decoded straight from src,
// so no intermediate sample buffer is allocated; the interpolation arithmetic
// is the same expression sequence as before, so the output is bit-identical.
func upsampleInto(dst, src []byte, srcSampleCount, first int) {
	const step = float64(MicSampleRate) / float64(UpsampledInputRate)
	last := srcSampleCount - 1
	n := len(dst) / 2
	dst = dst[:2*n]
	for k := 0; k < n; k++ {
		pos := float64(first+k) * step
		lo := int(pos)
		hi := min(lo+1, last)
		frac := pos - float64(lo)
		s0 := int16(uint16(src[2*lo]) | uint16(src[2*lo+1])<<8)          // #nosec G115 -- PCM16 little-endian stores signed samples as two's-complement bytes.
		s1 := int16(uint16(src[2*hi]) | uint16(src[2*hi+1])<<8)          // #nosec G115 -- PCM16 little-endian stores signed samples as two's-complement bytes.
		sample := uint16(int16(float64(s0)*(1-frac) + float64(s1)*frac)) // #nosec G115 -- PCM16 little-endian stores signed samples as two's-complement bytes.
		dst[2*k] = byte(sample)
		dst[2*k+1] = byte(sample >> 8)
	}
}

// audioEventScratchBytes is the upsampled PCM converted per base64 block. It
// is a multiple of both 2 (whole samples) and 3 (whole base64 quanta), so the
// blocks encode without inner padding and concatenate to the one-shot
// encoding.
const audioEventScratchBytes = 6 * 256

// AudioAppendEvent returns the realtime "append input audio" text frame
//
//	{"audio":"<base64 PCM>","type":"<eventType>"}
//
// byte-for-byte equal to
//
//	json.Marshal(map[string]any{"type": eventType, "audio": base64.StdEncoding.EncodeToString(p)})
//
// where p is UpsampleMicPCM16Mono(pcm) when upsample is set and pcm otherwise.
// The frame is built in one allocation: no upsampled copy, no base64 string,
// no map and no JSON escape scan (the standard base64 alphabet needs no JSON
// escaping). An eventType that json.Marshal would escape takes that exact
// json.Marshal path instead, so the output never differs.
func AudioAppendEvent(eventType string, pcm []byte, upsample bool) ([]byte, error) {
	if !plainJSONString(eventType) {
		p := pcm
		if upsample {
			p = UpsampleMicPCM16Mono(pcm)
		}
		return json.Marshal(map[string]any{"type": eventType, "audio": base64.StdEncoding.EncodeToString(p)})
	}
	const head = `{"audio":"`
	const mid = `","type":"`
	const tail = `"}`

	srcSampleCount := len(pcm) / 2
	upsampling := upsample && MicSampleRate != UpsampledInputRate && len(pcm) >= 2
	payloadBytes := len(pcm)
	if upsampling {
		payloadBytes = upsampledSampleCount(srcSampleCount) * 2
	}
	encLen := base64.StdEncoding.EncodedLen(payloadBytes)
	out := make([]byte, 0, len(head)+encLen+len(mid)+len(eventType)+len(tail))
	out = append(out, head...)
	if upsampling {
		var scratch [audioEventScratchBytes]byte
		for done := 0; done < payloadBytes; {
			n := min(payloadBytes-done, len(scratch))
			upsampleInto(scratch[:n], pcm, srcSampleCount, done/2)
			out = base64.StdEncoding.AppendEncode(out, scratch[:n])
			done += n
		}
	} else {
		out = base64.StdEncoding.AppendEncode(out, pcm)
	}
	out = append(out, mid...)
	out = append(out, eventType...)
	out = append(out, tail...)
	return out, nil
}

// plainJSONString reports whether json.Marshal writes s verbatim between its
// quotes: printable ASCII without the characters it escapes (", \, and the
// HTML-sensitive <, >, &).
func plainJSONString(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x7f || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			return false
		}
	}
	return true
}
