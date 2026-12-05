// Package legacy implements the observed V2 settings frame contract only.
// It has no sockets, serial access, reset commands, or audio operations.
package legacy

import (
	"encoding/binary"
	"errors"
	"fmt"
)

type Field struct {
	Command, Getter, Setter byte
	Kind                    string
}

var fields = map[string]Field{
	"treble": {0x09, 1, 2, "eq"}, "mid": {0x09, 3, 4, "eq"}, "bass": {0x09, 5, 6, "eq"},
	"preset_index": {0x0a, 1, 2, "preset"}, "loudness": {0x0b, 1, 2, "bool"},
	"night_mode": {0x0c, 1, 2, "bool"}, "balance": {0x0e, 1, 2, "eq"},
	"output": {0x0f, 1, 2, "output"}, "bluetooth_available": {0x20, 1, 2, "bool"},
	"aux_available": {0x21, 1, 2, "bool"},
}

func Fields() map[string]Field {
	out := make(map[string]Field, len(fields))
	for k, v := range fields {
		out[k] = v
	}
	return out
}

func Encode(name string, value int) (byte, error) {
	f, ok := fields[name]
	if !ok {
		return 0, errors.New("unsupported field")
	}
	switch f.Kind {
	case "eq":
		if value >= -6 && value <= 6 {
			if value < 0 {
				return 0xf0 | byte(-value), nil
			}
			return byte(value), nil
		}
	case "bool":
		if value == 0 || value == 1 {
			return byte(value), nil
		}
	case "preset":
		if value >= 0 && value <= 4 {
			return byte(value), nil
		}
	case "output":
		if value >= 0 && value <= 3 {
			return byte(value), nil
		}
	}
	return 0, errors.New("value outside supported range")
}

func Decode(name string, raw byte) (int, error) {
	f, ok := fields[name]
	if !ok {
		return 0, errors.New("unsupported field")
	}
	if f.Kind == "eq" {
		n := int(raw & 15)
		if n > 6 {
			return 0, errors.New("invalid EQ magnitude")
		}
		if raw>>4 != 0 {
			n = -n
		}
		return n, nil
	}
	// Unknown preset indices can be observed without being offered as setters.
	if f.Kind == "preset" && raw <= 8 {
		return int(raw), nil
	}
	if _, err := Encode(name, int(raw)); err != nil {
		return 0, err
	}
	return int(raw), nil
}

func Getter(name string) ([]byte, error) {
	f, ok := fields[name]
	if !ok {
		return nil, errors.New("unsupported field")
	}
	return []byte{0, 3, f.Command + f.Getter, f.Command, f.Getter}, nil
}

func Setter(name string, value int) ([]byte, error) {
	raw, err := Encode(name, value)
	if err != nil {
		return nil, err
	}
	f := fields[name]
	return []byte{0, 4, f.Command + f.Setter + raw, f.Command, f.Setter, raw}, nil
}

// ParseReadback matches the requested field and rejects request echoes. The
// observed response checksum byte is zero on native MCU replies; it is not an
// authentication signal. Outer UART framing/CRC is a separate future adapter.
func ParseReadback(name string, frame []byte) (int, error) {
	f, ok := fields[name]
	if !ok {
		return 0, errors.New("unsupported field")
	}
	if len(frame) != 6 || frame[0] != 0 || frame[1] != 4 || frame[3] != f.Command || frame[4] != f.Getter {
		return 0, errors.New("not the requested setting readback")
	}
	return Decode(name, frame[5])
}

// Decoder never retains an unbounded read. It rejects malformed frames rather
// than scanning past corruption and falsely correlating a later response.
type Decoder struct{ buffer []byte }

func (d *Decoder) Reset() { d.buffer = nil }
func (d *Decoder) Feed(data []byte) ([][]byte, error) {
	if len(data) > 4096 || len(d.buffer)+len(data) > 4096 {
		d.Reset()
		return nil, errors.New("response budget exceeded")
	}
	d.buffer = append(d.buffer, data...)
	var frames [][]byte
	for len(d.buffer) >= 2 {
		n := int(binary.BigEndian.Uint16(d.buffer[:2])) + 2
		if n < 5 || n > 512 {
			d.Reset()
			return nil, fmt.Errorf("invalid frame length %d", n)
		}
		if len(d.buffer) < n {
			break
		}
		frames = append(frames, append([]byte(nil), d.buffer[:n]...))
		d.buffer = d.buffer[n:]
	}
	return frames, nil
}
