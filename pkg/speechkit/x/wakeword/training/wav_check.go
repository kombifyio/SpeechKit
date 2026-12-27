package training

import (
	"encoding/binary"
	"errors"
)

// ValidateWAV checks that b is a RIFF/WAVE file of 16 kHz, mono, 16-bit PCM
// whose data chunk holds at least 0.25 s of audio. Enrollment and
// calibration clips are checked with it before they are stored or sent.
func ValidateWAV(b []byte) error {
	if len(b) < 44 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return errors.New("audio must be a RIFF/WAVE file")
	}
	pos := 12
	sawFmt := false
	for pos+8 <= len(b) {
		id := string(b[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(b[pos+4 : pos+8]))
		body := pos + 8
		if size < 0 || (id != "data" && body+size > len(b)) {
			return errors.New("audio has a truncated chunk")
		}
		switch id {
		case "fmt ":
			if size < 16 {
				return errors.New("audio has a short fmt chunk")
			}
			format := binary.LittleEndian.Uint16(b[body:])
			channels := binary.LittleEndian.Uint16(b[body+2:])
			rate := binary.LittleEndian.Uint32(b[body+4:])
			bits := binary.LittleEndian.Uint16(b[body+14:])
			if format != 1 || channels != 1 || rate != 16000 || bits != 16 {
				return errors.New("audio must be 16 kHz mono 16-bit PCM")
			}
			sawFmt = true
		case "data":
			if !sawFmt {
				return errors.New("audio data precedes its format")
			}
			if min(size, len(b)-body) < 16000/2 {
				return errors.New("audio is shorter than 0.25 seconds")
			}
			return nil
		}
		pos = body + size + size%2
	}
	return errors.New("audio has no data chunk")
}
