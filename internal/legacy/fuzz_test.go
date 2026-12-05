package legacy

import "testing"

func FuzzDecoder(f *testing.F) {
	f.Add([]byte{0, 4, 0, 9, 1, 2}, byte(3))
	f.Add([]byte{255, 255, 0, 0}, byte(1))
	f.Fuzz(func(t *testing.T, data []byte, width byte) {
		if len(data) > 8192 {
			return
		}
		var d Decoder
		step := int(width) + 1
		for start := 0; start < len(data); start += step {
			end := start + step
			if end > len(data) {
				end = len(data)
			}
			frames, _ := d.Feed(data[start:end])
			if len(d.buffer) > 4096 {
				t.Fatal("unbounded retained data")
			}
			for _, frame := range frames {
				if len(frame) < 5 || len(frame) > 512 {
					t.Fatal("invalid emitted frame")
				}
			}
		}
	})
}
