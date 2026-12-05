package bluetooth

import (
	"encoding/binary"
	"fmt"
	"io"
)

const maxFramedHCIPkt = 4096

// WriteFramedPacket writes one length-prefixed raw HCI packet ([uint16 BE len][payload])
// in a single Write call so Unix stream receivers never observe a split header/body.
func WriteFramedPacket(w io.Writer, pkt []byte) error {
	if len(pkt) == 0 || len(pkt) > maxFramedHCIPkt {
		return fmt.Errorf("hci proxy: packet length out of range (%d)", len(pkt))
	}
	frame := make([]byte, 2+len(pkt))
	binary.BigEndian.PutUint16(frame[0:2], uint16(len(pkt)))
	copy(frame[2:], pkt)
	_, err := w.Write(frame)
	return err
}

// ReadFramedPacket reads one length-prefixed raw HCI packet into buf (reallocating if needed).
// It is only safe on a stream that never applies a mid-frame read deadline. Use
// framedReader when reads can time out, or a partial frame would be discarded and
// every later frame would be misaligned.
func ReadFramedPacket(r io.Reader, buf []byte) ([]byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint16(hdr[:]))
	if n == 0 || n > maxFramedHCIPkt {
		return nil, fmt.Errorf("hci proxy: invalid frame length %d", n)
	}
	if len(buf) < n {
		buf = make([]byte, n)
	}
	if _, err := io.ReadFull(r, buf[:n]); err != nil {
		return nil, err
	}
	return buf[:n], nil
}

// framedReader reassembles length-prefixed HCI packets from a byte stream while
// retaining partial bytes across read errors. A stream read deadline that fires
// after the length header or half the payload therefore loses nothing and the
// next call resumes the same frame instead of desynchronising the stream.
type framedReader struct {
	r    io.Reader
	buf  []byte
	want int
}

func newFramedReader(r io.Reader) *framedReader {
	return &framedReader{r: r}
}

// next returns the next complete packet. A non-nil error means the stream is
// unusable (EOF, timeout, or framing corruption) until the caller can retry.
func (f *framedReader) next() ([]byte, error) {
	for {
		if f.want == 0 && len(f.buf) >= 2 {
			n := int(binary.BigEndian.Uint16(f.buf[:2]))
			if n == 0 || n > maxFramedHCIPkt {
				return nil, fmt.Errorf("hci proxy: invalid frame length %d", n)
			}
			f.want = 2 + n
		}
		if f.want > 0 && len(f.buf) >= f.want {
			pkt := make([]byte, f.want-2)
			copy(pkt, f.buf[2:f.want])
			f.buf = f.buf[f.want:]
			f.want = 0
			return pkt, nil
		}
		var chunk [512]byte
		n, err := f.r.Read(chunk[:])
		if n > 0 {
			if len(f.buf)+n > maxFramedHCIPkt*2 {
				return nil, fmt.Errorf("hci proxy: frame buffer overflow with %d bytes", len(f.buf)+n)
			}
			f.buf = append(f.buf, chunk[:n]...)
			continue
		}
		if err != nil {
			return nil, err
		}
		// A zero-byte, nil-error read makes no progress; report it as an
		// empty result so the caller's timeout path is used.
		return nil, nil
	}
}
