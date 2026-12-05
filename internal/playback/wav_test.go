package playback_test

import "encoding/binary"

// synthesizeWAV builds a short mono 16-bit PCM WAV so announcement tests hand
// the producer audio it will actually accept and play.
func synthesizeWAV() []byte {
	const sampleRate = 44100
	const frames = sampleRate / 10 // 100 ms
	data := make([]byte, frames*2)
	for i := 0; i < frames; i++ {
		v := int16(8000)
		if i%40 < 20 {
			v = -8000
		}
		binary.LittleEndian.PutUint16(data[i*2:], uint16(v))
	}
	buf := make([]byte, 44+len(data))
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+len(data)))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], 1)
	binary.LittleEndian.PutUint32(buf[24:28], sampleRate)
	binary.LittleEndian.PutUint32(buf[28:32], sampleRate*2)
	binary.LittleEndian.PutUint16(buf[32:34], 2)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(len(data)))
	copy(buf[44:], data)
	return buf
}
