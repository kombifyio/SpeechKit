// Package wyoming implements a lightweight, dependency-free Wyoming TCP
// protocol codec and bridge to a SpeechKit voiceagent.v1 WebSocket server.
//
// Standard Wyoming satellites (Home Assistant Voice PE, ESP32-S3-BOX-3,
// M5Stack Atom Echo, Raspberry Pi wyoming-satellite) speak newline-delimited
// JSON event headers followed by optional UTF-8 data JSON and binary PCM
// payload bytes over TCP. Bridging that wire framing to SpeechKit's
// voiceagent.v1 WebSocket unlocks any Wyoming-compatible hardware satellite
// without custom firmware.
package wyoming

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const (
	// DefaultMaxHeaderBytes bounds one JSON header line.
	DefaultMaxHeaderBytes = 64 * 1024
	// DefaultMaxDataBytes bounds the optional JSON data section.
	DefaultMaxDataBytes = 256 * 1024
	// DefaultMaxPayloadBytes bounds the optional binary audio payload.
	DefaultMaxPayloadBytes = 512 * 1024
)

// Event is one framed Wyoming message on a TCP stream.
type Event struct {
	Type    string         `json:"type"`
	Version string         `json:"version,omitempty"`
	Data    map[string]any `json:"data,omitempty"`
	Payload []byte         `json:"-"`
}

type wireHeader struct {
	Type          string         `json:"type"`
	Version       string         `json:"version,omitempty"`
	Data          map[string]any `json:"data,omitempty"`
	DataLength    int            `json:"data_length,omitempty"`
	PayloadLength int            `json:"payload_length,omitempty"`
}

// Limits controls maximum accepted sizes when decoding untrusted TCP streams.
type Limits struct {
	MaxHeaderBytes  int
	MaxDataBytes    int
	MaxPayloadBytes int
}

func (l Limits) normalized() Limits {
	if l.MaxHeaderBytes <= 0 {
		l.MaxHeaderBytes = DefaultMaxHeaderBytes
	}
	if l.MaxDataBytes <= 0 {
		l.MaxDataBytes = DefaultMaxDataBytes
	}
	if l.MaxPayloadBytes <= 0 {
		l.MaxPayloadBytes = DefaultMaxPayloadBytes
	}
	return l
}

// ReadEvent decodes one Wyoming event from r, enforcing bounded header, data,
// and binary payload sizes.
func ReadEvent(r *bufio.Reader, limits Limits) (Event, error) {
	lim := limits.normalized()
	line, err := readLineBounded(r, lim.MaxHeaderBytes)
	if err != nil {
		return Event{}, err
	}
	var hdr wireHeader
	if err := json.Unmarshal(line, &hdr); err != nil {
		return Event{}, fmt.Errorf("wyoming: decode header: %w", err)
	}
	if hdr.Type == "" {
		return Event{}, errors.New("wyoming: missing event type")
	}
	if hdr.DataLength < 0 || hdr.DataLength > lim.MaxDataBytes {
		return Event{}, fmt.Errorf("wyoming: invalid data_length %d", hdr.DataLength)
	}
	if hdr.PayloadLength < 0 || hdr.PayloadLength > lim.MaxPayloadBytes {
		return Event{}, fmt.Errorf("wyoming: invalid payload_length %d", hdr.PayloadLength)
	}
	data := hdr.Data
	if hdr.DataLength > 0 {
		raw := make([]byte, hdr.DataLength)
		if _, err := io.ReadFull(r, raw); err != nil {
			return Event{}, fmt.Errorf("wyoming: read data: %w", err)
		}
		var extra map[string]any
		if err := json.Unmarshal(raw, &extra); err != nil {
			return Event{}, fmt.Errorf("wyoming: decode data: %w", err)
		}
		if data == nil {
			data = extra
		} else {
			for k, v := range extra {
				data[k] = v
			}
		}
	}
	var payload []byte
	if hdr.PayloadLength > 0 {
		payload = make([]byte, hdr.PayloadLength)
		if _, err := io.ReadFull(r, payload); err != nil {
			return Event{}, fmt.Errorf("wyoming: read payload: %w", err)
		}
	}
	return Event{
		Type:    hdr.Type,
		Version: hdr.Version,
		Data:    data,
		Payload: payload,
	}, nil
}

// WriteEvent encodes one Wyoming event onto w. Small data objects are placed
// in the optional data section so older and newer Wyoming peers parse them
// uniformly.
func WriteEvent(w io.Writer, ev Event) error {
	if ev.Type == "" {
		return errors.New("wyoming: event type required")
	}
	var dataBytes []byte
	if len(ev.Data) > 0 {
		var err error
		dataBytes, err = json.Marshal(ev.Data)
		if err != nil {
			return fmt.Errorf("wyoming: encode data: %w", err)
		}
	}
	hdr := wireHeader{
		Type:          ev.Type,
		Version:       ev.Version,
		DataLength:    len(dataBytes),
		PayloadLength: len(ev.Payload),
	}
	hdrBytes, err := json.Marshal(hdr)
	if err != nil {
		return fmt.Errorf("wyoming: encode header: %w", err)
	}
	hdrBytes = append(hdrBytes, '\n')
	if _, err := w.Write(hdrBytes); err != nil {
		return err
	}
	if len(dataBytes) > 0 {
		if _, err := w.Write(dataBytes); err != nil {
			return err
		}
	}
	if len(ev.Payload) > 0 {
		if _, err := w.Write(ev.Payload); err != nil {
			return err
		}
	}
	return nil
}

func readLineBounded(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var out []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			return nil, err
		}
		if len(out)+len(chunk) > maxBytes {
			return nil, errors.New("wyoming: header exceeds limit")
		}
		out = append(out, chunk...)
		if !isPrefix {
			return out, nil
		}
	}
}

func stringField(data map[string]any, key string) string {
	if data == nil {
		return ""
	}
	v, _ := data[key].(string)
	return v
}

func intField(data map[string]any, key string, fallback int) int {
	if data == nil {
		return fallback
	}
	switch v := data[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	default:
		return fallback
	}
}
