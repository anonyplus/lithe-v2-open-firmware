package bluetooth

import (
	"encoding/binary"
	"errors"
	"math"
)

const sbcSyncWord = 0x9C

// SBCFrameHeader holds parsed metadata from a 4-byte Bluetooth A2DP SBC frame header.
type SBCFrameHeader struct {
	SampleRate  int
	Blocks      int
	ChannelMode int // 0=Mono, 1=Dual, 2=Stereo, 3=JointStereo
	Channels    int
	Allocation  int // 0=Loudness, 1=SNR
	Subbands    int // 4 or 8
	Bitpool     int
	FrameLen    int
}

// ParseSBCHeader parses an SBC frame header and validates its frame length.
func ParseSBCHeader(data []byte) (SBCFrameHeader, error) {
	if len(data) < 4 {
		return SBCFrameHeader{}, errors.New("sbc: truncated header")
	}
	if data[0] != sbcSyncWord {
		return SBCFrameHeader{}, errors.New("sbc: bad syncword")
	}
	b1 := data[1]
	srIdx := int((b1 >> 6) & 0x03)
	blkIdx := int((b1 >> 4) & 0x03)
	chMode := int((b1 >> 2) & 0x03)
	alloc := int((b1 >> 1) & 0x01)
	sbIdx := int(b1 & 0x01)
	bitpool := int(data[2])

	rates := [4]int{16000, 32000, 44100, 48000}
	blocks := [4]int{4, 8, 12, 16}
	subbands := 4
	if sbIdx == 1 {
		subbands = 8
	}
	channels := 2
	if chMode == 0 {
		channels = 1
	}

	var frameLen int
	switch chMode {
	case 0, 1: // Mono or Dual Channel
		frameLen = 4 + (4*subbands*channels)/8 + (blocks[blkIdx]*channels*bitpool+7)/8
	case 2: // Stereo
		frameLen = 4 + (4*subbands*channels)/8 + (blocks[blkIdx]*bitpool+7)/8
	case 3: // Joint Stereo
		frameLen = 4 + (4*subbands*channels)/8 + (subbands+blocks[blkIdx]*bitpool+7)/8
	}

	return SBCFrameHeader{
		SampleRate:  rates[srIdx],
		Blocks:      blocks[blkIdx],
		ChannelMode: chMode,
		Channels:    channels,
		Allocation:  alloc,
		Subbands:    subbands,
		Bitpool:     bitpool,
		FrameLen:    frameLen,
	}, nil
}

// SBCDecoder is a stateful pure-Go A2DP SBC decoder producing S16LE stereo PCM.
type SBCDecoder struct {
	v [2][160]float64
}

var (
	sbcOffset4 = [4][4]int{
		{-1, 0, 0, 0},
		{-2, 0, 0, 1},
		{-2, 0, 0, 1},
		{-2, 0, 0, 1},
	}
	sbcOffset8 = [4][8]int{
		{-2, 0, 0, 0, 0, 0, 0, 1},
		{-3, 0, 0, 0, 0, 0, 1, 2},
		{-4, 0, 0, 0, 0, 0, 1, 2},
		{-4, 0, 0, 0, 0, 0, 1, 2},
	}
)

type bitReader struct {
	data []byte
	pos  int // bit offset
}

func (br *bitReader) read(n int) uint32 {
	var v uint32
	for i := 0; i < n; i++ {
		byteIdx := br.pos >> 3
		if byteIdx >= len(br.data) {
			return v << uint(n-i)
		}
		bitIdx := 7 - (br.pos & 7)
		v = (v << 1) | uint32((br.data[byteIdx]>>uint(bitIdx))&1)
		br.pos++
	}
	return v
}

// DecodeFrame decodes one complete SBC frame into stereo S16LE PCM bytes.
// Mono frames are duplicated to stereo so the output always matches 2-channel S16LE.
func (d *SBCDecoder) DecodeFrame(frame []byte) ([]byte, SBCFrameHeader, error) {
	hdr, err := ParseSBCHeader(frame)
	if err != nil {
		return nil, hdr, err
	}
	if len(frame) < hdr.FrameLen {
		return nil, hdr, errors.New("sbc: truncated frame")
	}

	br := bitReader{data: frame, pos: 32} // skip 4-byte header (incl. CRC)

	var join uint8
	if hdr.ChannelMode == 3 {
		for sb := 0; sb < hdr.Subbands-1; sb++ {
			if br.read(1) != 0 {
				join |= 1 << uint(sb)
			}
		}
		_ = br.read(1) // RFA bit
	}

	var scaleFactor [2][8]int
	for ch := 0; ch < hdr.Channels; ch++ {
		for sb := 0; sb < hdr.Subbands; sb++ {
			scaleFactor[ch][sb] = int(br.read(4))
		}
	}

	bits := computeSBCBits(hdr, scaleFactor)

	var sbSample [16][2][8]float64
	for blk := 0; blk < hdr.Blocks; blk++ {
		for ch := 0; ch < hdr.Channels; ch++ {
			for sb := 0; sb < hdr.Subbands; sb++ {
				b := bits[ch][sb]
				if b == 0 {
					sbSample[blk][ch][sb] = 0
					continue
				}
				raw := br.read(b)
				levels := float64((uint32(1) << uint(b)) - 1)
				sf := math.Ldexp(1.0, scaleFactor[ch][sb]+1)
				sbSample[blk][ch][sb] = sf * ((float64(raw)*2.0+1.0)/levels - 1.0)
			}
		}
	}

	// Joint stereo reconstruction.
	if hdr.ChannelMode == 3 {
		for blk := 0; blk < hdr.Blocks; blk++ {
			for sb := 0; sb < hdr.Subbands-1; sb++ {
				if (join & (1 << uint(sb))) != 0 {
					l := sbSample[blk][0][sb]
					r := sbSample[blk][1][sb]
					sbSample[blk][0][sb] = l + r
					sbSample[blk][1][sb] = l - r
				}
			}
		}
	}

	totalSamples := hdr.Blocks * hdr.Subbands
	pcm := make([]byte, totalSamples*4) // stereo S16LE
	outIdx := 0
	for blk := 0; blk < hdr.Blocks; blk++ {
		var left [8]float64
		var right [8]float64
		d.synthesize(0, hdr.Subbands, sbSample[blk][0][:], left[:])
		if hdr.Channels == 2 {
			d.synthesize(1, hdr.Subbands, sbSample[blk][1][:], right[:])
		} else {
			right = left
		}
		for s := 0; s < hdr.Subbands; s++ {
			l16 := clampInt16(left[s])
			r16 := clampInt16(right[s])
			binary.LittleEndian.PutUint16(pcm[outIdx:outIdx+2], uint16(l16))
			binary.LittleEndian.PutUint16(pcm[outIdx+2:outIdx+4], uint16(r16))
			outIdx += 4
		}
	}
	return pcm, hdr, nil
}

// The polyphase prototype values are the SBC synthesis window from A2DP,
// transposed from the numeric tables in FFmpeg's sbcdec_data.h. Each row
// contains the ten signed and scaled window taps for one output sample.
var sbcWindow4 = [...]float64{
	0.0000000000, -0.0436550456, -0.5423731208, 0.5423731208, 0.0436550456,
	-0.0153488072, -0.1035071240, -1.1772613528, -0.1035071240, -0.0153488072,
	-0.0021461920, -0.0817540360, -0.7799513936, 0.3105854096, 0.0122404920,
	-0.0155682040, -0.0245298072, -1.1273127792, -0.1287757160, -0.0109348296,
	-0.0059675280, -0.1155029536, -0.9865466360, 0.1152869088, -0.0074632616,
	-0.0074632616, 0.1152869088, -0.9865466360, -0.1155029536, -0.0059675280,
	-0.0109348296, -0.1287757160, -1.1273127792, -0.0245298072, -0.0155682040,
	0.0122404920, 0.3105854096, -0.7799513936, -0.0817540360, -0.0021461920,
}

var sbcWindow8 = [...]float64{
	0.0000000000, -0.0452759564, -0.5439915657, 0.5439915657, 0.0452759564,
	-0.0160946026, -0.1034974456, -1.1756405830, -0.1034974456, -0.0160946026,
	-0.0012526028, -0.0642352924, -0.6638780832, 0.4254984260, 0.0279773958,
	-0.0168297589, -0.0708606020, -1.1631187201, -0.1225472838, -0.0142697375,
	-0.0027460512, -0.0836675540, -0.7806031108, 0.3126011193, 0.0131978467,
	-0.0159563646, -0.0233926754, -1.1260280609, -0.1297667772, -0.0118112136,
	-0.0044369604, -0.1019778699, -0.8895735145, 0.2088790089, 0.0014304426,
	-0.0129325017, 0.0393262431, -1.0661153793, -0.1272364855, -0.0091194008,
	-0.0065913554, -0.1172202080, -0.9861164093, 0.1171232611, -0.0072172359,
	-0.0072172359, 0.1171232611, -0.9861164093, -0.1172202080, -0.0065913554,
	-0.0091194008, -0.1272364855, -1.0661153793, 0.0393262431, -0.0129325017,
	0.0014304426, 0.2088790089, -0.8895735145, -0.1019778699, -0.0044369604,
	-0.0118112136, -0.1297667772, -1.1260280609, -0.0233926754, -0.0159563646,
	0.0131978467, 0.3126011193, -0.7806031108, -0.0836675540, -0.0027460512,
	-0.0142697375, -0.1225472838, -1.1631187201, -0.0708606020, -0.0168297589,
	0.0279773958, 0.4254984260, -0.6638780832, -0.0642352924, -0.0012526028,
}

var sbcCosines4 = sbcCosines(4)
var sbcCosines8 = sbcCosines(8)

func sbcCosines(subbands int) [16][8]float64 {
	var out [16][8]float64
	for i := 0; i < 2*subbands; i++ {
		for k := 0; k < subbands; k++ {
			angle := (float64(i) + 0.5*float64(subbands)) * (float64(k) + 0.5) * math.Pi / float64(subbands)
			out[i][k] = math.Cos(angle)
		}
	}
	return out
}

func (d *SBCDecoder) synthesize(ch, subbands int, sb []float64, out []float64) {
	v := &d.v[ch]
	window, cosines := sbcWindow8[:], &sbcCosines8
	if subbands == 4 {
		window, cosines = sbcWindow4[:], &sbcCosines4
	}
	n2 := subbands * 2
	copy(v[n2:], v[:9*n2])
	for i := 0; i < n2; i++ {
		var sum float64
		for k := 0; k < subbands; k++ {
			sum += sb[k] * cosines[i][k]
		}
		v[i] = sum
	}
	for i := 0; i < subbands; i++ {
		out[i] = 0
		for tap := 0; tap < 5; tap++ {
			block := tap * 4 * subbands
			out[i] += v[block+i]*window[i*10+tap] +
				v[block+3*subbands+i]*window[i*10+5+tap]
		}
	}
}

func computeSBCBits(hdr SBCFrameHeader, sf [2][8]int) [2][8]int {
	var bits [2][8]int
	srIdx := 2
	switch hdr.SampleRate {
	case 16000:
		srIdx = 0
	case 32000:
		srIdx = 1
	case 44100:
		srIdx = 2
	case 48000:
		srIdx = 3
	}

	allocate := func(chStart, chCount, bitpool int) {
		var bitneed [2][8]int
		maxBN := 0
		for ch := chStart; ch < chStart+chCount; ch++ {
			for sb := 0; sb < hdr.Subbands; sb++ {
				var bn int
				if hdr.Allocation == 1 {
					bn = sf[ch][sb]
				} else if sf[ch][sb] == 0 {
					bn = -5
				} else {
					var off int
					if hdr.Subbands == 4 {
						off = sbcOffset4[srIdx][sb]
					} else {
						off = sbcOffset8[srIdx][sb]
					}
					loudness := sf[ch][sb] - off
					if loudness > 0 {
						bn = loudness / 2
					} else {
						bn = loudness
					}
				}
				bitneed[ch][sb] = bn
				if bn > maxBN {
					maxBN = bn
				}
			}
		}

		bitcount := 0
		slicecount := 0
		bitslice := maxBN + 1
		for {
			bitslice--
			bitcount += slicecount
			slicecount = 0
			for ch := chStart; ch < chStart+chCount; ch++ {
				for sb := 0; sb < hdr.Subbands; sb++ {
					if bitneed[ch][sb] > bitslice+1 && bitneed[ch][sb] < bitslice+16 {
						slicecount++
					} else if bitneed[ch][sb] == bitslice+1 {
						slicecount += 2
					}
				}
			}
			if bitcount+slicecount >= bitpool || bitslice < -16 {
				break
			}
		}
		if bitcount+slicecount == bitpool {
			bitcount += slicecount
			bitslice--
		}
		for ch := chStart; ch < chStart+chCount; ch++ {
			for sb := 0; sb < hdr.Subbands; sb++ {
				if bitneed[ch][sb] < bitslice+2 {
					bits[ch][sb] = 0
				} else {
					b := bitneed[ch][sb] - bitslice
					if b > 16 {
						b = 16
					}
					bits[ch][sb] = b
				}
			}
		}
		for sb := 0; sb < hdr.Subbands && bitcount < bitpool; sb++ {
			for ch := chStart; ch < chStart+chCount && bitcount < bitpool; ch++ {
				if bits[ch][sb] >= 2 && bits[ch][sb] < 16 {
					bits[ch][sb]++
					bitcount++
				} else if bitneed[ch][sb] == bitslice+1 && bitpool > bitcount+1 {
					bits[ch][sb] = 2
					bitcount += 2
				}
			}
		}
		for sb := 0; sb < hdr.Subbands && bitcount < bitpool; sb++ {
			for ch := chStart; ch < chStart+chCount && bitcount < bitpool; ch++ {
				if bits[ch][sb] < 16 {
					bits[ch][sb]++
					bitcount++
				}
			}
		}
	}

	if hdr.ChannelMode == 0 || hdr.ChannelMode == 1 {
		for ch := 0; ch < hdr.Channels; ch++ {
			allocate(ch, 1, hdr.Bitpool)
		}
	} else {
		allocate(0, 2, hdr.Bitpool)
	}
	return bits
}

func clampInt16(v float64) int16 {
	if v > 32767 {
		return 32767
	}
	if v < -32768 {
		return -32768
	}
	return int16(v)
}
