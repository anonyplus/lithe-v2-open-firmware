package discovery

import (
	"encoding/binary"
	"net"
	"strings"
	"testing"
)

func buildTestBPListInfo(name, devID string, txtEntries []string) []byte {
	var txtBlob []byte
	for _, e := range txtEntries {
		txtBlob = append(txtBlob, byte(len(e)))
		txtBlob = append(txtBlob, e...)
	}

	var objs [][]byte
	// 0: dict {name:1, deviceID:2, txtAirPlay:3} -> keys 4,5,6; vals 1,2,3
	objs = append(objs, []byte{0xD3, 4, 5, 6, 1, 2, 3})
	encodeASCIIStr := func(s string) []byte {
		if len(s) < 15 {
			b := []byte{0x50 | byte(len(s))}
			return append(b, s...)
		}
		b := []byte{0x5F, 0x10, byte(len(s))}
		return append(b, s...)
	}
	encodeData := func(raw []byte) []byte {
		if len(raw) < 15 {
			b := []byte{0x40 | byte(len(raw))}
			return append(b, raw...)
		}
		b := []byte{0x4F, 0x10, byte(len(raw))}
		return append(b, raw...)
	}
	objs = append(objs, encodeASCIIStr(name))
	objs = append(objs, encodeASCIIStr(devID))
	objs = append(objs, encodeData(txtBlob))
	objs = append(objs, encodeASCIIStr("name"))
	objs = append(objs, encodeASCIIStr("deviceID"))
	objs = append(objs, encodeASCIIStr("txtAirPlay"))

	buf := []byte("bplist00")
	offsets := make([]byte, len(objs)*2)
	for i, o := range objs {
		binary.BigEndian.PutUint16(offsets[i*2:], uint16(len(buf)))
		buf = append(buf, o...)
	}
	offTableStart := uint64(len(buf))
	buf = append(buf, offsets...)
	var trailer [32]byte
	trailer[6] = 2 // offSize
	trailer[7] = 1 // refSize
	binary.BigEndian.PutUint64(trailer[8:16], uint64(len(objs)))
	binary.BigEndian.PutUint64(trailer[16:24], 0)
	binary.BigEndian.PutUint64(trailer[24:32], offTableStart)
	buf = append(buf, trailer[:]...)
	return buf
}

func TestParseAirPlayInfoBPListAndEncodePackets(t *testing.T) {
	bplist := buildTestBPListInfo(
		"Living Room 01",
		"02:00:00:00:00:55",
		[]string{
			"btaddr=00:00:00:00:00:00",
			"deviceid=02:00:00:00:00:55",
			"features=0x401C4A00,0x5C340",
			"flags=0x4",
			"model=ShairportSync",
			"pk=9879618747d0bac7a23755177ad431e001f7ca03f1f9be45aa84f53367507260",
			"srcvers=366.0",
			"vv=0",
		},
	)
	name, devID, txt, err := parseAirPlayInfoBPList(bplist)
	if err != nil {
		t.Fatalf("parseAirPlayInfoBPList failed: %v", err)
	}
	if name != "Living Room 01" || devID != "02:00:00:00:00:55" || len(txt) != 8 {
		t.Fatalf("unexpected parsed /info: name=%q devID=%q txt=%v", name, devID, txt)
	}

	info := AirPlayServiceInfo{Name: name, Port: 7000, DeviceID: devID, TXTAirPlay: txt}
	ip := net.ParseIP("192.168.50.55")
	apPkt, err := buildAirPlayPacket(info, "living-room.local.", ip, defaultDNSTTL)
	if err != nil {
		t.Fatalf("buildAirPlayPacket failed: %v", err)
	}
	apStr := string(apPkt)
	if !strings.Contains(apStr, "model=ShairportSync") {
		t.Fatalf("expected AirPlay TXT to include model=ShairportSync, got %q", apStr)
	}
	if !strings.Contains(apStr, "vv=2") || strings.Contains(apStr, "vv=0") {
		t.Fatalf("expected AirPlay TXT to rewrite vv=0 to vv=2, got %q", apStr)
	}
	if !strings.Contains(apStr, "manufacturer=Lithe Audio") || !strings.Contains(apStr, "rsf=0x0") {
		t.Fatalf("expected AirPlay TXT to include manufacturer=Lithe Audio and rsf=0x0, got %q", apStr)
	}
	if strings.Contains(apStr, "btaddr=00:00:00:00:00:00") {
		t.Fatalf("expected AirPlay TXT to strip placeholder zero btaddr, got %q", apStr)
	}

	raopPkt, err := buildRAOPPacket(info, "living-room.local.", ip, defaultDNSTTL)
	if err != nil {
		t.Fatalf("buildRAOPPacket failed: %v", err)
	}
	raopStr := string(raopPkt)
	if !strings.Contains(raopStr, "020000000055@Living Room 01") || !strings.Contains(raopStr, "am=ShairportSync") || !strings.Contains(raopStr, "vs=366.0") {
		t.Fatalf("unexpected RAOP AirPlay 2 packet contents: %q", raopStr)
	}
	if !strings.Contains(raopStr, "et=0,1") || strings.Contains(raopStr, "et=0,1,4") || strings.Contains(raopStr, "et=0,4") || !strings.Contains(raopStr, "vv=2") {
		t.Fatalf("expected RAOP TXT to advertise et=0,1 (without 4) and vv=2, got %q", raopStr)
	}
}

func TestDecodeDNSSDQuestionsHandlesSpaces(t *testing.T) {
	pkt := make([]byte, 12)
	binary.BigEndian.PutUint16(pkt[4:6], 1)
	var err error
	pkt, err = encodeDNSSDName(pkt, "Living Room 01._airplay._tcp.local.")
	if err != nil {
		t.Fatal(err)
	}
	pkt = append(pkt, 0x00, 0x10, 0x80, 0x01) // TXT, QU=1
	qs, isQuery, err := decodeDNSSDQuestions(pkt)
	if err != nil || !isQuery || len(qs) != 1 {
		t.Fatalf("decodeDNSSDQuestions failed: qs=%+v isQuery=%t err=%v", qs, isQuery, err)
	}
	if qs[0].Name != "living room 01._airplay._tcp.local." || !qs[0].QU {
		t.Fatalf("unexpected question: %+v", qs[0])
	}
}
