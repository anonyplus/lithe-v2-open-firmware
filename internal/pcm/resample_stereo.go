package pcm

import "encoding/binary"

// StereoResampler converts interleaved S16LE to the output clock. It keeps
// fractional position and one stereo frame across calls so small packets do
// not round independently or introduce a discontinuity at their boundaries.
type StereoResampler struct {
	inputRate, outputRate int
	phase                 int
	prev                  [2]int
	havePrev              bool
}

// Convert accepts complete stereo frames. A rate change starts a new stream.
func (r *StereoResampler) Convert(data []byte, inputRate, outputRate int) []byte {
	if inputRate <= 0 || outputRate <= 0 || len(data)%4 != 0 {
		return nil
	}
	if r.inputRate != inputRate || r.outputRate != outputRate {
		*r = StereoResampler{inputRate: inputRate, outputRate: outputRate}
	}
	if inputRate == outputRate {
		return data
	}
	out := make([]byte, 0, (len(data)/4*outputRate/inputRate+1)*4)
	for len(data) >= 4 {
		next := [2]int{
			int(int16(binary.LittleEndian.Uint16(data))),
			int(int16(binary.LittleEndian.Uint16(data[2:]))),
		}
		data = data[4:]
		if r.havePrev {
			for r.phase < outputRate {
				for channel, prev := range r.prev {
					value := prev + int(int64(next[channel]-prev)*int64(r.phase)/int64(outputRate))
					out = binary.LittleEndian.AppendUint16(out, uint16(int16(value)))
				}
				r.phase += inputRate
			}
			r.phase -= outputRate
		}
		r.prev = next
		r.havePrev = true
	}
	return out
}
