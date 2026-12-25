package cascaded

import (
	"math"
	"slices"
)

const (
	// roomBlockMs is the length of one level measurement of the room. Single 20 ms frames of steady noise scatter by
	// up to 8 dB, 100 ms do not.
	roomBlockMs = 100
	// roomWindowBlocks is how far back the room is measured (6 s): someone who talks fluently still pauses for the
	// 300 ms that count (measure), and a fan that starts is known soon enough.
	roomWindowBlocks = 60
	// roomKnownBlocks is the audio needed before the room is known (1 s). Until then Config.SilenceRMSThreshold decides
	// alone, so a session that opens in the middle of a sentence misses nothing.
	roomKnownBlocks = 10
	// voiceOverRoom is how far a voice stands above the room (7 dB). Measured in two rooms at -29 dBFS: the room itself
	// stays below it, a question spoken across the room does not.
	voiceOverRoom = 2.2
	// interruptOverRoom is how far a voice over a reply stands above the room (8 dB): more than a question needs,
	// because a passing sound must not cost an answer.
	interruptOverRoom = 2.5
	// maxRoomLevel is the loudest a room is taken for (-22 dBFS). Someone who talks without a pause close to the
	// microphone must never become the room they are speaking in.
	maxRoomLevel = 0.08
	// mutedLevel is below any real microphone (-80 dBFS): a device that sends this has its microphone off, as the Box
	// does for the 350 ms of a chime. That says nothing about the room unless it lasts mutedCountsMs, as it does
	// between the sentences of a microphone with a noise gate.
	mutedLevel    = 0.0001
	mutedCountsMs = 500
	// faintestVoice is the least a sound is taken for a voice (-60 dBFS), also while the room is unknown.
	faintestVoice = 0.001
)

// roomLevel learns how loud a session's room is while nobody speaks: the level of the quietest twentieth of the last
// seconds. Speech always leaves such gaps between words, steady noise (a fan, a server, traffic, a microphone's own
// gain) does not. A level taken too high corrects itself with the next pause, so the caller asks again (standsOut)
// before it calls anything it has buffered the room.
type roomLevel struct {
	blocks   [roomWindowBlocks]float64 // mean squares, oldest overwritten first; negative: the microphone was off
	filled   int
	next     int
	energy   float64 // sum of squares of the block being filled
	measured int     // samples of it with the microphone on
	samples  int
	muted    int // samples since the microphone went off
	level    float64
}

// hear adds a chunk of the microphone and reports whether it completed a block.
func (r *roomLevel) hear(chunk []byte) (measured bool) {
	const blockSamples = roomBlockMs * 16 // 16 kHz
	for len(chunk) >= 2 {
		n := min(len(chunk)/2, blockSamples-r.samples)
		rms := ChunkRMS(chunk[:2*n])
		if rms < mutedLevel {
			r.muted += n
		} else {
			r.muted = 0
		}
		if r.muted == 0 || r.muted > mutedCountsMs*16 {
			r.energy += rms * rms * float64(n)
			r.measured += n
		}
		r.samples += n
		chunk = chunk[2*n:]
		if r.samples < blockSamples {
			break
		}
		r.blocks[r.next] = -1
		if r.measured >= blockSamples/2 {
			r.blocks[r.next] = r.energy / float64(r.measured)
		}
		r.next = (r.next + 1) % roomWindowBlocks
		r.filled = min(r.filled+1, roomWindowBlocks)
		r.energy, r.measured, r.samples = 0, 0, 0
		measured = true
	}
	if measured && r.known() {
		sorted := r.blocks
		slices.Sort(sorted[:r.filled])
		heard := sorted[r.filled-r.heard() : r.filled]
		r.level = min(math.Sqrt(heard[len(heard)/20]), maxRoomLevel)
	}
	return measured
}

func (r *roomLevel) known() bool { return r.heard() >= roomKnownBlocks }

// heard is the number of blocks with the microphone on.
func (r *roomLevel) heard() (n int) {
	for _, block := range r.blocks[:r.filled] {
		if block >= 0 {
			n++
		}
	}
	return n
}

// standsOut looks at the last n blocks and returns how many blocks ago the first sound over the room was, 0 for none.
func (r *roomLevel) standsOut(n int) (blocksAgo int) {
	for ago := min(n, r.filled); ago > 0; ago-- {
		if math.Sqrt(r.blocks[(r.next-ago+roomWindowBlocks)%roomWindowBlocks]) > r.sound() {
			return ago
		}
	}
	return 0
}

// reference is the level a sound is measured against: the room, or while it is unknown the one silence stands for.
func (r *roomLevel) reference(silence float64) float64 {
	if !r.known() {
		return max(faintestVoice, silence/voiceOverRoom)
	}
	return max(faintestVoice, r.level)
}

// voice is the level above which a chunk is speech: over the configured silence and over the room.
func (r *roomLevel) voice(silence float64) float64 {
	return max(silence, r.level*voiceOverRoom)
}

// interruption is the room's part of the level above which a chunk counts against a reply.
func (r *roomLevel) interruption() float64 {
	return r.level * interruptOverRoom
}

// sound is the level above which a chunk is something in the room at all, also when it is too quiet for voice.
func (r *roomLevel) sound() float64 {
	return max(faintestVoice, r.level*voiceOverRoom)
}
