package control

import (
	"bytes"
	"encoding/binary"

	"speakerplatform/internal/legacy"
)

func parseUnsolicitedOuterFrame(buf []byte) (mailbox uint16, payload []byte, remaining []byte, ok bool, needMore bool) {
	idx := bytes.Index(buf, []byte{0xAA, 0xAA})
	if idx < 0 {
		if len(buf) > 0 && buf[len(buf)-1] == 0xAA {
			return 0, nil, []byte{0xAA}, false, true
		}
		return 0, nil, nil, false, true
	}
	buf = buf[idx:]
	if len(buf) < 10 {
		return 0, nil, buf, false, true
	}
	kind := buf[2]
	mailbox = binary.BigEndian.Uint16(buf[3:5])
	status := buf[5]
	frameCRC := binary.BigEndian.Uint16(buf[6:8])
	payloadLen := int(binary.BigEndian.Uint16(buf[8:10]))
	if (kind != legacy.OuterKindCommand && kind != legacy.OuterKindResponse) || status > 1 || payloadLen > 64 {
		return 0, nil, buf[2:], false, false
	}
	if len(buf) < 10+payloadLen {
		return 0, nil, buf, false, true
	}
	payloadCopy := append([]byte(nil), buf[10:10+payloadLen]...)
	crcInput := make([]byte, 0, 8+len(payloadCopy))
	crcInput = append(crcInput, buf[0:6]...)
	crcInput = append(crcInput, buf[8:10]...)
	crcInput = append(crcInput, payloadCopy...)
	expectedCRC := legacy.CRC16XMODEM(crcInput)
	if frameCRC != 0 && frameCRC != expectedCRC {
		return 0, nil, buf[2:], false, false
	}
	return mailbox, payloadCopy, buf[10+payloadLen:], true, false
}
