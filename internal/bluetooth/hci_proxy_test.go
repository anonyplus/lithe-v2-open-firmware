package bluetooth

import (
	"bytes"
	"io"
	"net"
	"os"
	"testing"
)

func TestHCIProxyFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	want1 := []byte{0x01, 0x03, 0x0C, 0x00}
	want2 := []byte{0x04, 0x0E, 0x04, 0x01, 0x03, 0x0C, 0x00}
	if err := WriteFramedPacket(&buf, want1); err != nil {
		t.Fatal(err)
	}
	if err := WriteFramedPacket(&buf, want2); err != nil {
		t.Fatal(err)
	}
	rx := make([]byte, 64)
	got1, err := ReadFramedPacket(&buf, rx)
	if err != nil || !bytes.Equal(got1, want1) {
		t.Fatalf("got1=%x err=%v want=%x", got1, err, want1)
	}
	got2, err := ReadFramedPacket(&buf, rx)
	if err != nil || !bytes.Equal(got2, want2) {
		t.Fatalf("got2=%x err=%v want=%x", got2, err, want2)
	}
	if err := WriteFramedPacket(&buf, nil); err == nil {
		t.Fatal("expected error for empty HCI packet")
	}
}

// timeoutReader yields one chunk per call, then a timeout error, then the next
// chunk. It reproduces a stream read deadline firing in the middle of a frame.
type timeoutReader struct {
	chunks [][]byte
	errs   []error
	i      int
}

func (r *timeoutReader) Read(p []byte) (int, error) {
	if r.i >= len(r.chunks) && r.i >= len(r.errs) {
		return 0, io.EOF
	}
	if r.i < len(r.errs) && r.errs[r.i] != nil {
		err := r.errs[r.i]
		r.i++
		return 0, err
	}
	if r.i >= len(r.chunks) {
		return 0, io.EOF
	}
	n := copy(p, r.chunks[r.i])
	r.i++
	return n, nil
}

func TestFramedReaderResumesAfterMidFrameTimeout(t *testing.T) {
	want := []byte{0x04, 0x0E, 0x04, 0x01, 0x03, 0x0C, 0x00}
	frame := []byte{0x00, byte(len(want))}
	frame = append(frame, want...)
	timeoutErr := &net.OpError{Op: "read", Net: "unix", Err: os.ErrDeadlineExceeded}

	r := &timeoutReader{
		chunks: [][]byte{
			frame[:1],            // half the length header
			nil,                  // timeout consumed no bytes
			frame[1:3],           // rest of header + first payload byte
			nil,                  // timeout again
			frame[3:],            // remaining payload
		},
		errs: []error{nil, timeoutErr, nil, timeoutErr, nil},
	}
	fr := newFramedReader(r)

	var got []byte
	for attempts := 0; attempts < 10 && got == nil; attempts++ {
		pkt, err := fr.next()
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			t.Fatalf("unexpected error: %v", err)
		}
		got = pkt
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got=%x want=%x", got, want)
	}
}
