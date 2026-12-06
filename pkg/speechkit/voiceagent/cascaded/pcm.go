package cascaded

import "github.com/kombifyio/SpeechKit/pkg/speechkit/audio"

// ChunkRMS computes the RMS level (0.0-1.0) of an S16LE PCM buffer. It is
// [audio.PCMLevel]: one implementation of the formula for every caller.
func ChunkRMS(pcm []byte) float64 {
	return audio.PCMLevel(pcm)
}

// PCMDurationMs returns the duration of a 16 kHz S16 mono PCM buffer in
// milliseconds.
func PCMDurationMs(pcm []byte) int64 {
	return int64(len(pcm)) * 1000 / 32000
}

// ChunkAudio splits data into chunks of at most size bytes. Returns a
// single-element slice when data fits in one chunk.
func ChunkAudio(data []byte, size int) [][]byte {
	if size <= 0 || len(data) <= size {
		return [][]byte{data}
	}
	out := make([][]byte, 0, (len(data)+size-1)/size)
	for i := 0; i < len(data); i += size {
		end := i + size
		if end > len(data) {
			end = len(data)
		}
		out = append(out, data[i:end])
	}
	return out
}
