package bluetooth

import (
	"encoding/binary"
	"strings"
)

// Linux kernel Bluetooth Management API (HCI_CHANNEL_CONTROL = 3) constants and wire helpers
// matching Linux 3.8 include/net/bluetooth/mgmt.h.
const (
	hciChannelControl = 3
	hciDevNone        = 0xFFFF

	mgmtHeaderSize = 6

	mgmtOpReadVersion     uint16 = 0x0001
	mgmtOpSetPowered      uint16 = 0x0005
	mgmtOpSetDiscoverable uint16 = 0x0006
	mgmtOpSetConnectable  uint16 = 0x0007
	mgmtOpSetLinkSecurity uint16 = 0x0008
	mgmtOpSetPairable     uint16 = 0x0009
	mgmtOpSetSSP          uint16 = 0x000B
	mgmtOpSetDevClass     uint16 = 0x000E
	mgmtOpSetLocalName    uint16 = 0x000F
	mgmtOpAddUUID         uint16 = 0x0010
	mgmtOpLoadLinkKeys    uint16 = 0x0012
	mgmtOpPinCodeReply    uint16 = 0x0016
	mgmtOpSetIOCapability uint16 = 0x0018
	mgmtOpUserConfirmRply uint16 = 0x001C

	mgmtEvCmdComplete        uint16 = 0x0001
	mgmtEvCmdStatus          uint16 = 0x0002
	mgmtEvNewSettings        uint16 = 0x0006
	mgmtEvNewLinkKey         uint16 = 0x0009
	mgmtEvDeviceConnected    uint16 = 0x000B
	mgmtEvDeviceDisconnected uint16 = 0x000C
	mgmtEvConnectFailed      uint16 = 0x000D
	mgmtEvPinCodeRequest     uint16 = 0x000E
	mgmtEvUserConfirmRequest uint16 = 0x000F
	mgmtEvUserPasskeyRequest uint16 = 0x0010
	mgmtEvAuthFailed         uint16 = 0x0011
	mgmtEvPasskeyNotify      uint16 = 0x0017

	mgmtStatusSuccess         byte = 0x00
	mgmtStatusRejected        byte = 0x0B
	mgmtStatusInvalidParams   byte = 0x0D
	mgmtStatusNotPowered      byte = 0x0F
	mgmtStatusAlreadyPaired   byte = 0x13

	mgmtAddrTypeBREDR        byte = 0x00
	mgmtIOCapDisplayYesNo    byte = 0x01
	mgmtIOCapNoInputNoOutput byte = 0x03

	mgmtMaxNameLen      = 248
	mgmtMaxShortNameLen = 10
)

// A2DP Audio Sink UUID 0x110B expanded to the 128-bit Bluetooth Base UUID in little-endian byte order
// as expected by struct mgmt_cp_add_uuid.
var uuid128A2DPSinkLE = [16]byte{
	0xFB, 0x34, 0x9B, 0x5F, 0x80, 0x00, 0x00, 0x80,
	0x00, 0x10, 0x00, 0x00, 0x0B, 0x11, 0x00, 0x00,
}

func buildMgmtCommand(opcode, index uint16, params []byte) []byte {
	pkt := make([]byte, mgmtHeaderSize+len(params))
	binary.LittleEndian.PutUint16(pkt[0:2], opcode)
	binary.LittleEndian.PutUint16(pkt[2:4], index)
	binary.LittleEndian.PutUint16(pkt[4:6], uint16(len(params)))
	copy(pkt[mgmtHeaderSize:], params)
	return pkt
}

func buildMgmtSetMode(opcode, index uint16, enabled bool) []byte {
	var val byte
	if enabled {
		val = 1
	}
	return buildMgmtCommand(opcode, index, []byte{val})
}

func buildMgmtSetDiscoverable(index uint16, mode byte, timeout uint16) []byte {
	var params [3]byte
	params[0] = mode
	binary.LittleEndian.PutUint16(params[1:3], timeout)
	return buildMgmtCommand(mgmtOpSetDiscoverable, index, params[:])
}

// buildMgmtSetDevClass builds MGMT_OP_SET_DEV_CLASS. Linux 3.8 requires minor & 0x03 == 0.
func buildMgmtSetDevClass(index uint16, major, minor byte) []byte {
	return buildMgmtCommand(mgmtOpSetDevClass, index, []byte{major & 0x1F, minor & 0xFC})
}

// buildMgmtSetLocalName builds MGMT_OP_SET_LOCAL_NAME (name[249] + short_name[11]).
func buildMgmtSetLocalName(index uint16, name string) []byte {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "Lithe Speaker"
	}
	var params [260]byte
	full := truncateUTF8(name, mgmtMaxNameLen)
	copy(params[0:249], full)
	short := truncateUTF8(name, mgmtMaxShortNameLen)
	copy(params[249:260], short)
	return buildMgmtCommand(mgmtOpSetLocalName, index, params[:])
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && (s[n]&0xC0) == 0x80 {
		n--
	}
	return s[:n]
}

// buildMgmtAddAudioSinkUUID registers A2DP Sink (0x110B) with Audio | Rendering service class hint (0x24).
func buildMgmtAddAudioSinkUUID(index uint16) []byte {
	var params [17]byte
	copy(params[0:16], uuid128A2DPSinkLE[:])
	params[16] = 0x24 // Audio (0x20) | Rendering (0x04)
	return buildMgmtCommand(mgmtOpAddUUID, index, params[:])
}

func buildMgmtSetIOCapability(index uint16, cap byte) []byte {
	return buildMgmtCommand(mgmtOpSetIOCapability, index, []byte{cap})
}

func buildMgmtLoadLinkKeys(index uint16, entries []StoredLinkKey) []byte {
	const entrySize = 25
	params := make([]byte, 3+len(entries)*entrySize)
	params[0] = 0 // debug_keys = 0
	binary.LittleEndian.PutUint16(params[1:3], uint16(len(entries)))
	off := 3
	for _, entry := range entries {
		copy(params[off:off+6], entry.Addr[:])
		params[off+6] = mgmtAddrTypeBREDR
		params[off+7] = entry.KeyType
		copy(params[off+8:off+24], entry.Key[:])
		params[off+24] = entry.PinLen
		off += entrySize
	}
	return buildMgmtCommand(mgmtOpLoadLinkKeys, index, params)
}

func buildMgmtUserConfirmReply(index uint16, addr [6]byte, addrType byte) []byte {
	var params [7]byte
	copy(params[0:6], addr[:])
	params[6] = addrType
	return buildMgmtCommand(mgmtOpUserConfirmRply, index, params[:])
}

func buildMgmtPinCodeReply(index uint16, addr [6]byte, addrType byte, pin string) []byte {
	if len(pin) > 16 {
		pin = pin[:16]
	}
	var params [24]byte
	copy(params[0:6], addr[:])
	params[6] = addrType
	params[7] = byte(len(pin))
	copy(params[8:24], pin)
	return buildMgmtCommand(mgmtOpPinCodeReply, index, params[:])
}

func parseMgmtEvent(pkt []byte) (event, index uint16, params []byte, ok bool) {
	if len(pkt) < mgmtHeaderSize {
		return 0, 0, nil, false
	}
	event = binary.LittleEndian.Uint16(pkt[0:2])
	index = binary.LittleEndian.Uint16(pkt[2:4])
	paramLen := int(binary.LittleEndian.Uint16(pkt[4:6]))
	if mgmtHeaderSize+paramLen > len(pkt) {
		return 0, 0, nil, false
	}
	return event, index, pkt[mgmtHeaderSize : mgmtHeaderSize+paramLen], true
}

func parseMgmtCmdResult(pkt []byte, wantOpcode, wantIndex uint16) (status byte, matched bool) {
	ev, idx, params, ok := parseMgmtEvent(pkt)
	if !ok || idx != wantIndex || len(params) < 3 {
		return 0, false
	}
	if ev != mgmtEvCmdComplete && ev != mgmtEvCmdStatus {
		return 0, false
	}
	if binary.LittleEndian.Uint16(params[0:2]) != wantOpcode {
		return 0, false
	}
	return params[2], true
}
