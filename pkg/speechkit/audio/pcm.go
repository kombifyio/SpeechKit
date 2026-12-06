// Package audio provides the shared PCM audio primitives for the SpeechKit
// capture format: 16kHz S16 mono constants, WAV framing, duration math, and
// RMS level estimation.
//
// Stability: Stable — no breaking change without a minor version bump and a changelog callout.
package audio

import (
	"encoding/binary"
	"math"
)

// PCM format of every SpeechKit capture buffer: 16 kHz sample rate, one
// channel, signed 16-bit little-endian samples, so a second of audio is
// SampleRate*BytesPerSample (32000) bytes.
const (
	SampleRate     = 16000
	Channels       = 1
	BitsPerSample  = 16
	BytesPerSample = BitsPerSample / 8
)

// PCMToWAV wraps raw 16kHz S16 Mono PCM data in a WAV header.
func PCMToWAV(pcm []byte) []byte {
	dataSize := uint32(len(pcm)) // #nosec G115 -- capture buffers are bounded by recorder duration and WAV RIFF size limits.
	out := make([]byte, 44+len(pcm))

	copy(out[0:], "RIFF")
	binary.LittleEndian.PutUint32(out[4:], 36+dataSize)
	copy(out[8:], "WAVE")

	copy(out[12:], "fmt ")
	binary.LittleEndian.PutUint32(out[16:], 16)
	binary.LittleEndian.PutUint16(out[20:], 1)
	binary.LittleEndian.PutUint16(out[22:], Channels)
	binary.LittleEndian.PutUint32(out[24:], SampleRate)
	binary.LittleEndian.PutUint32(out[28:], SampleRate*Channels*BytesPerSample)
	binary.LittleEndian.PutUint16(out[32:], Channels*BytesPerSample)
	binary.LittleEndian.PutUint16(out[34:], BitsPerSample)

	copy(out[36:], "data")
	binary.LittleEndian.PutUint32(out[40:], dataSize)
	copy(out[44:], pcm)

	return out
}

// PCMDurationSecs returns the duration of PCM audio in seconds.
func PCMDurationSecs(pcm []byte) float64 {
	samples := len(pcm) / BytesPerSample
	return float64(samples) / float64(SampleRate)
}

// PCMLevel estimates a normalized RMS level from 16-bit PCM samples.
func PCMLevel(pcm []byte) float64 {
	if len(pcm) < BytesPerSample {
		return 0
	}

	sampleCount := len(pcm) / BytesPerSample
	if sampleCount == 0 {
		return 0
	}

	// Every normalized square is s²/2³⁰ with s² <= 2³⁰, so the float64 running
	// sum stays exact while the integer sum of s² stays within 2⁵³, which
	// exactSquareSumSamples samples cannot exceed. Summing those samples as
	// integers therefore gives the bit-identical sum without a serial float
	// dependency per sample; any later samples continue in float64 exactly as
	// before, from that same exact value.
	exact := min(sampleCount, exactSquareSumSamples)
	sumSquares := float64(sumSquaresS16LE(pcm[:exact*BytesPerSample])) / (1 << 30)
	for i := exact * BytesPerSample; i+1 < len(pcm); i += BytesPerSample {
		sample := int16(binary.LittleEndian.Uint16(pcm[i : i+2])) // #nosec G115 -- PCM S16LE decoding reinterprets identical-width sample bits.
		normalized := float64(sample) / 32768.0
		sumSquares += normalized * normalized
	}

	level := math.Sqrt(sumSquares / float64(sampleCount))
	if level < 0 {
		return 0
	}
	if level > 1 {
		return 1
	}
	return level
}

// exactSquareSumSamples is the most S16 samples whose squares (each at most
// 2³⁰) sum to at most 2⁵³, the range where float64 holds every integer.
const exactSquareSumSamples = 1 << 23

// sumSquaresS16LE returns the exact sum of the squared S16LE samples in pcm
// (len(pcm) even, at most exactSquareSumSamples samples). Four independent
// accumulators keep the loop free of a single carried dependency.
func sumSquaresS16LE(pcm []byte) int64 {
	var a, b, c, d int64
	for len(pcm) >= 8 {
		s0 := int64(int16(binary.LittleEndian.Uint16(pcm[0:2]))) // #nosec G115 -- PCM S16LE decoding reinterprets identical-width sample bits.
		s1 := int64(int16(binary.LittleEndian.Uint16(pcm[2:4]))) // #nosec G115 -- PCM S16LE decoding reinterprets identical-width sample bits.
		s2 := int64(int16(binary.LittleEndian.Uint16(pcm[4:6]))) // #nosec G115 -- PCM S16LE decoding reinterprets identical-width sample bits.
		s3 := int64(int16(binary.LittleEndian.Uint16(pcm[6:8]))) // #nosec G115 -- PCM S16LE decoding reinterprets identical-width sample bits.
		a += s0 * s0
		b += s1 * s1
		c += s2 * s2
		d += s3 * s3
		pcm = pcm[8:]
	}
	for len(pcm) >= 2 {
		s0 := int64(int16(binary.LittleEndian.Uint16(pcm[0:2]))) // #nosec G115 -- PCM S16LE decoding reinterprets identical-width sample bits.
		a += s0 * s0
		pcm = pcm[2:]
	}
	return a + b + c + d
}
