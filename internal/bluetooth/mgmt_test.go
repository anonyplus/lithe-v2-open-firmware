package bluetooth

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestBuildMgmtCommands(t *testing.T) {
	devClass := buildMgmtSetDevClass(0, 0x04, 0x14)
	if !bytes.Equal(devClass, []byte{0x0E, 0x00, 0x00, 0x00, 0x02, 0x00, 0x04, 0x14}) {
		t.Fatalf("unexpected set_dev_class bytes: %x", devClass)
	}
	// Reserved low 2 bits in minor byte must always be masked to zero.
	masked := buildMgmtSetDevClass(0, 0x04, 0x17)
	if masked[7]&0x03 != 0 {
		t.Fatalf("expected minor&0x03 == 0, got 0x%02x", masked[7])
	}

	namePkt := buildMgmtSetLocalName(0, "Living Room 01")
	if len(namePkt) != 6+260 {
		t.Fatalf("expected 266-byte set_local_name, got %d", len(namePkt))
	}
	if binary.LittleEndian.Uint16(namePkt[0:2]) != mgmtOpSetLocalName || binary.LittleEndian.Uint16(namePkt[4:6]) != 260 {
		t.Fatalf("unexpected set_local_name header: %x", namePkt[:6])
	}
	if got := string(bytes.TrimRight(namePkt[6:6+249], "\x00")); got != "Living Room 01" {
		t.Fatalf("unexpected name: %q", got)
	}
	if got := string(bytes.TrimRight(namePkt[6+249:], "\x00")); got != "Living Roo" {
		t.Fatalf("unexpected short_name: %q", got)
	}

	uuidPkt := buildMgmtAddAudioSinkUUID(0)
	if len(uuidPkt) != 6+17 || uuidPkt[6+12] != 0x0B || uuidPkt[6+13] != 0x11 || uuidPkt[6+16] != 0x24 {
		t.Fatalf("unexpected add_uuid bytes: %x", uuidPkt)
	}

	discPkt := buildMgmtSetDiscoverable(0, 1, 0)
	if !bytes.Equal(discPkt, []byte{0x06, 0x00, 0x00, 0x00, 0x03, 0x00, 0x01, 0x00, 0x00}) {
		t.Fatalf("unexpected set_discoverable bytes: %x", discPkt)
	}

	emptyKeys := buildMgmtLoadLinkKeys(0, nil)
	if !bytes.Equal(emptyKeys, []byte{0x12, 0x00, 0x00, 0x00, 0x03, 0x00, 0x00, 0x00, 0x00}) {
		t.Fatalf("unexpected empty load_link_keys bytes: %x", emptyKeys)
	}

	var key [16]byte
	for i := range key {
		key[i] = byte(i + 1)
	}
	addr := [6]byte{0x3C, 0x65, 0x2C, 0x93, 0x90, 0xCC}
	oneKey := buildMgmtLoadLinkKeys(0, []StoredLinkKey{{Addr: addr, Key: key, KeyType: 0x04, PinLen: 0}})
	if len(oneKey) != 6+3+25 || binary.LittleEndian.Uint16(oneKey[4:6]) != 28 {
		t.Fatalf("expected 34-byte load_link_keys (28-byte payload), got %d", len(oneKey))
	}
	if !bytes.Equal(oneKey[9:15], addr[:]) || oneKey[15] != 0x00 || oneKey[16] != 0x04 || !bytes.Equal(oneKey[17:33], key[:]) {
		t.Fatalf("unexpected load_link_keys entry encoding: %x", oneKey[9:])
	}

	ucReply := buildMgmtUserConfirmReply(0, addr, mgmtAddrTypeBREDR)
	if len(ucReply) != 6+7 || binary.LittleEndian.Uint16(ucReply[0:2]) != mgmtOpUserConfirmRply || !bytes.Equal(ucReply[6:12], addr[:]) {
		t.Fatalf("unexpected user_confirm_reply bytes: %x", ucReply)
	}

	pinReply := buildMgmtPinCodeReply(0, addr, mgmtAddrTypeBREDR, "0000")
	if len(pinReply) != 6+24 || binary.LittleEndian.Uint16(pinReply[0:2]) != mgmtOpPinCodeReply || pinReply[13] != 4 || string(pinReply[14:18]) != "0000" {
		t.Fatalf("unexpected pin_code_reply bytes: %x", pinReply)
	}
}

func TestParseMgmtCmdResult(t *testing.T) {
	ccOK := []byte{0x01, 0x00, 0x00, 0x00, 0x03, 0x00, 0x05, 0x00, 0x00}
	if st, ok := parseMgmtCmdResult(ccOK, mgmtOpSetPowered, 0); !ok || st != 0x00 {
		t.Fatalf("expected matched status 0x00, got ok=%v st=0x%02x", ok, st)
	}
	ccErr := []byte{0x01, 0x00, 0x00, 0x00, 0x03, 0x00, 0x05, 0x00, 0x0D}
	if st, ok := parseMgmtCmdResult(ccErr, mgmtOpSetPowered, 0); !ok || st != 0x0D {
		t.Fatalf("expected matched status 0x0D, got ok=%v st=0x%02x", ok, st)
	}
	csErr := []byte{0x02, 0x00, 0x00, 0x00, 0x03, 0x00, 0x0E, 0x00, 0x0D}
	if st, ok := parseMgmtCmdResult(csErr, mgmtOpSetDevClass, 0); !ok || st != 0x0D {
		t.Fatalf("expected cmd_status 0x0D, got ok=%v st=0x%02x", ok, st)
	}
	if _, ok := parseMgmtCmdResult(ccOK, mgmtOpSetSSP, 0); ok {
		t.Fatalf("mismatched opcode should not match")
	}
	if _, ok := parseMgmtCmdResult(ccOK, mgmtOpSetPowered, 1); ok {
		t.Fatalf("mismatched index should not match")
	}
}
