package bluetooth

import (
	"encoding/binary"
	"errors"
	"sync"
)

// CodecType identifies an A2DP media codec negotiated over AVDTP.
type CodecType string

const (
	CodecSBC  CodecType = "sbc"
	CodecAAC  CodecType = "aac"
	CodecLDAC CodecType = "ldac"
)

// AVDTP signaling packet & message types (AVDTP 1.3 Spec).
const (
	avdtpMsgCommand        = 0x00
	avdtpMsgResponseAccept = 0x02
	avdtpMsgResponseReject = 0x03

	avdtpSigDiscover           = 0x01
	avdtpSigGetCapabilities    = 0x02
	avdtpSigSetConfiguration   = 0x03
	avdtpSigGetConfiguration   = 0x04
	avdtpSigReconfigure        = 0x05
	avdtpSigOpen               = 0x06
	avdtpSigStart              = 0x07
	avdtpSigClose              = 0x08
	avdtpSigSuspend            = 0x09
	avdtpSigAbort              = 0x0A
	avdtpSigGetAllCapabilities = 0x0C

	seidSBC  byte = 1
	seidAAC  byte = 2
	seidLDAC byte = 3

	avdtpCatMediaTransport = 0x01
	avdtpCatMediaCodec     = 0x07
)

// CodecDecoder decodes a single codec payload into stereo S16LE PCM bytes and sample rate.
type CodecDecoder func(payload []byte) (pcm []byte, sampleRate int, err error)

// A2DPCodecRegistry holds the active codec decoders advertised over AVDTP.
// SBC is always available via the built-in pure-Go SBCDecoder; AAC and LDAC
// are advertised whenever a decoder is registered (so peers never negotiate
// an unimplemented codec).
type A2DPCodecRegistry struct {
	AAC  CodecDecoder
	LDAC CodecDecoder
}

// AVDTPSession tracks one peer's AVDTP 1.3 signaling and media stream state.
type AVDTPSession struct {
	mu           sync.Mutex
	stateMu      sync.Mutex
	codecs       A2DPCodecRegistry
	sbc          *SBCDecoder
	selectedSEID byte
	remoteSEID   byte
	txLabel      byte
	configured   bool
	open         bool
	streaming    bool
	configCaps   []byte
	onPCM        func(pcm []byte, sampleRate int)
	onState      func(streaming bool, codec CodecType)
}

// NewAVDTPSession creates a new AVDTP Sink session with the given codec registry and callbacks.
func NewAVDTPSession(codecs A2DPCodecRegistry, onPCM func([]byte, int), onState func(bool, CodecType)) *AVDTPSession {
	return &AVDTPSession{
		codecs:  codecs,
		sbc:     &SBCDecoder{},
		onPCM:   onPCM,
		onState: onState,
	}
}

// ActiveCodec returns the currently selected A2DP codec.
func (s *AVDTPSession) ActiveCodec() CodecType {
	s.mu.Lock()
	defer s.mu.Unlock()
	return seidToCodec(s.selectedSEID)
}

// IsStreaming reports whether the AVDTP stream is currently in START state.
func (s *AVDTPSession) IsStreaming() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streaming
}

func (s *AVDTPSession) isOpen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.open
}

func (s *AVDTPSession) notifyState(active bool, codec CodecType) {
	s.mu.Lock()
	cb := s.onState
	s.mu.Unlock()
	if cb == nil {
		return
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	cb(active, codec)
}

// A peer can close an L2CAP channel without an AVDTP SUSPEND or CLOSE.
func (s *AVDTPSession) endStream() {
	s.mu.Lock()
	if !s.streaming {
		s.mu.Unlock()
		return
	}
	s.streaming = false
	codec := seidToCodec(s.selectedSEID)
	s.mu.Unlock()
	s.notifyState(false, codec)
}

// BuildSuspendCommand builds an AVDTP SUSPEND signaling command PDU to pause an
// actively streaming peer (e.g. when AirPlay takes over the audio output) and
// marks the local stream non-streaming so a future peer START restarts A2DP.
func (s *AVDTPSession) BuildSuspendCommand() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.streaming || s.selectedSEID == 0 {
		return nil
	}
	targetSEID := s.remoteSEID
	if targetSEID == 0 {
		targetSEID = s.selectedSEID
	}
	s.streaming = false
	s.txLabel = (s.txLabel + 1) & 0x0F
	return []byte{
		(s.txLabel << 4) | avdtpMsgCommand,
		avdtpSigSuspend,
		targetSEID << 2,
	}
}

func seidToCodec(seid byte) CodecType {
	switch seid {
	case seidAAC:
		return CodecAAC
	case seidLDAC:
		return CodecLDAC
	default:
		return CodecSBC
	}
}

// HandleSignaling processes an incoming AVDTP signaling PDU (L2CAP PSM 0x0019)
// and returns the response PDU.
func (s *AVDTPSession) HandleSignaling(pkt []byte) []byte {
	if len(pkt) < 2 {
		return nil
	}
	txLabel := (pkt[0] >> 4) & 0x0F
	msgType := pkt[0] & 0x03
	sigID := pkt[1] & 0x3F
	if msgType != avdtpMsgCommand {
		return nil
	}
	accept := func(payload ...byte) []byte {
		out := make([]byte, 2+len(payload))
		out[0] = (txLabel << 4) | avdtpMsgResponseAccept
		out[1] = sigID
		copy(out[2:], payload)
		return out
	}
	reject := func(errCode byte) []byte {
		return []byte{(txLabel << 4) | avdtpMsgResponseReject, sigID, errCode}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	switch sigID {
	case avdtpSigDiscover:
		var entries []byte
		addEntry := func(seid byte) {
			inUse := byte(0)
			if s.configured && s.selectedSEID == seid {
				inUse = 1
			}
			// Byte 0: SEID (6 bits) | InUse (1 bit) | RFA (1 bit)
			// Byte 1: MediaType=Audio(0x00)<<4 | TSEP=Sink(0x01)<<3
			entries = append(entries, (seid<<2)|(inUse<<1), 0x08)
		}
		if s.codecs.LDAC != nil {
			addEntry(seidLDAC)
		}
		if s.codecs.AAC != nil {
			addEntry(seidAAC)
		}
		addEntry(seidSBC)
		return accept(entries...)

	case avdtpSigGetCapabilities, avdtpSigGetAllCapabilities:
		if len(pkt) < 3 {
			return reject(0x11) // BAD_LENGTH
		}
		seid := pkt[2] >> 2
		caps, ok := s.capabilitiesFor(seid)
		if !ok {
			return reject(0x12) // BAD_ACP_SEID
		}
		return accept(caps...)

	case avdtpSigSetConfiguration:
		if len(pkt) < 4 {
			return reject(0x11)
		}
		acpSEID := pkt[2] >> 2
		if _, ok := s.capabilitiesFor(acpSEID); !ok {
			return reject(0x12)
		}
		s.selectedSEID = acpSEID
		s.remoteSEID = pkt[3] >> 2
		s.configured = true
		s.configCaps = append([]byte(nil), pkt[4:]...)
		return accept()

	case avdtpSigGetConfiguration:
		if !s.configured {
			return reject(0x31) // BAD_STATE
		}
		return accept(s.configCaps...)

	case avdtpSigReconfigure:
		if !s.open || s.streaming {
			return reject(0x31) // BAD_STATE
		}
		if len(pkt) < 3 {
			return reject(0x11)
		}
		s.configCaps = append([]byte(nil), pkt[3:]...)
		return accept()

	case avdtpSigOpen:
		if !s.configured {
			return reject(0x31)
		}
		s.open = true
		return accept()

	case avdtpSigStart:
		if s.streaming {
			return accept()
		}
		if !s.open {
			return reject(0x31)
		}
		s.streaming = true
		codec := seidToCodec(s.selectedSEID)
		s.mu.Unlock()
		s.notifyState(true, codec)
		s.mu.Lock()
		return accept()

	case avdtpSigSuspend:
		if s.streaming {
			s.streaming = false
			codec := seidToCodec(s.selectedSEID)
			s.mu.Unlock()
			s.notifyState(false, codec)
			s.mu.Lock()
		}
		return accept()

	case avdtpSigClose, avdtpSigAbort:
		wasStreaming := s.streaming
		codec := seidToCodec(s.selectedSEID)
		s.streaming = false
		s.open = false
		s.configured = false
		if wasStreaming {
			s.mu.Unlock()
			s.notifyState(false, codec)
			s.mu.Lock()
		}
		return accept()

	default:
		return reject(0x19) // NOT_SUPPORTED_COMMAND
	}
}

func (s *AVDTPSession) capabilitiesFor(seid byte) ([]byte, bool) {
	switch seid {
	case seidSBC:
		// Media Transport + SBC Codec (44.1/48 kHz, all channel modes, blocks 4..16, subbands 4/8, SNR/Loudness, bitpool 2..53)
		return []byte{
			avdtpCatMediaTransport, 0x00,
			avdtpCatMediaCodec, 0x06,
			0x00, // MediaType = Audio
			0x00, // CodecType = SBC
			0x3F, // 44.1 kHz (0x20) | 48 kHz (0x10) | Mono/Dual/Stereo/JointStereo (0x0F)
			0xFF, // Blocks 4/8/12/16 | Subbands 4/8 | SNR/Loudness
			0x02, // Min bitpool = 2
			0x35, // Max bitpool = 53 (High Quality ~328 kbps)
		}, true

	case seidAAC:
		if s.codecs.AAC == nil {
			return nil, false
		}
		// Media Transport + MPEG-2,4 AAC-LC (44.1/48 kHz, 1/2 ch, VBR=1, max 320 kbps = 0x04E200)
		return []byte{
			avdtpCatMediaTransport, 0x00,
			avdtpCatMediaCodec, 0x08,
			0x00, // MediaType = Audio
			0x02, // CodecType = MPEG-2,4 AAC
			0xC0, // MPEG-2 AAC LC (0x80) | MPEG-4 AAC LC (0x40)
			0x01, // 44.1 kHz (bit 0)
			0x8C, // 48 kHz (bit 7) | 1ch (0x08) | 2ch (0x04)
			0x84, // VBR=1 (0x80) | bitrate[22:16] = 0x04
			0xE2, // bitrate[15:8]  = 0xE2
			0x00, // bitrate[7:0]   = 0x00 (320,000 bps)
		}, true

	case seidLDAC:
		if s.codecs.LDAC == nil {
			return nil, false
		}
		// Media Transport + Sony LDAC Vendor-Specific (VendorID=0x0000012D, CodecID=0x00AA)
		return []byte{
			avdtpCatMediaTransport, 0x00,
			avdtpCatMediaCodec, 0x0A,
			0x00,                   // MediaType = Audio
			0xFF,                   // CodecType = Non-A2DP (Vendor-Specific)
			0x2D, 0x01, 0x00, 0x00, // Sony Vendor ID 0x0000012D (little-endian)
			0xAA, 0x00, // LDAC Codec ID 0x00AA (little-endian)
			0x3C, // Sample rates: 44.1 / 48 / 88.2 / 96 kHz
			0x07, // Channel modes: Mono | Dual | Stereo
		}, true

	default:
		return nil, false
	}
}

// HandleMediaPacket decodes an incoming AVDTP RTP media packet and delivers S16LE PCM to onPCM.
func (s *AVDTPSession) HandleMediaPacket(rtp []byte) error {
	if len(rtp) < 13 {
		return errors.New("avdtp: truncated RTP packet")
	}
	// Strip standard 12-byte RTP header (plus any CSRC entries).
	cc := int(rtp[0] & 0x0F)
	hdrLen := 12 + cc*4
	if (rtp[0] & 0x10) != 0 { // RTP header extension
		if len(rtp) < hdrLen+4 {
			return errors.New("avdtp: truncated RTP extension")
		}
		extWords := int(binary.BigEndian.Uint16(rtp[hdrLen+2 : hdrLen+4]))
		hdrLen += 4 + extWords*4
	}
	if len(rtp) <= hdrLen {
		return errors.New("avdtp: empty RTP payload")
	}
	payload := rtp[hdrLen:]

	s.mu.Lock()
	seid := s.selectedSEID
	aacDec := s.codecs.AAC
	ldacDec := s.codecs.LDAC
	onPCM := s.onPCM
	s.mu.Unlock()

	switch seid {
	case seidAAC:
		if aacDec == nil {
			return errors.New("avdtp: AAC decoder not configured")
		}
		pcm, rate, err := aacDec(payload)
		if err != nil {
			return err
		}
		if onPCM != nil && len(pcm) > 0 {
			onPCM(pcm, rate)
		}
		return nil

	case seidLDAC:
		if ldacDec == nil {
			return errors.New("avdtp: LDAC decoder not configured")
		}
		pcm, rate, err := ldacDec(payload)
		if err != nil {
			return err
		}
		if onPCM != nil && len(pcm) > 0 {
			onPCM(pcm, rate)
		}
		return nil

	default:
		// A2DP SBC RTP payload starts with 1-byte SBC payload header (low 4 bits = frame count).
		if len(payload) < 5 {
			return errors.New("avdtp: truncated SBC payload")
		}
		frameCount := int(payload[0] & 0x0F)
		offset := 1
		for i := 0; i < frameCount && offset < len(payload); i++ {
			pcm, hdr, err := s.sbc.DecodeFrame(payload[offset:])
			if err != nil {
				return err
			}
			if onPCM != nil && len(pcm) > 0 {
				onPCM(pcm, hdr.SampleRate)
			}
			offset += hdr.FrameLen
		}
		return nil
	}
}
