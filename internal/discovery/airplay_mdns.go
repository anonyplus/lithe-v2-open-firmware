package discovery

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	airplayServiceType = "_airplay._tcp.local."
	raopServiceType    = "_raop._tcp.local."
	airplayModelName   = "ShairportSync"
)

// AirPlayServiceInfo holds live RTSP /info TXT metadata read from the local
// AirPlay 2 receiver so speakerd can advertise RFC 6763 DNS-SD records with a
// speaker model icon, AirPlay 2 features, and multi-room group identity.
type AirPlayServiceInfo struct {
	Name       string
	Port       uint16
	DeviceID   string
	TXTAirPlay []string
}

// FetchLocalAirPlayInfo queries GET /info on the local AirPlay 2 RTSP listener
// (e.g. 127.0.0.1:7000) and decodes its binary plist identity and TXT records.
func FetchLocalAirPlayInfo(addr string, defaultPort uint16) (AirPlayServiceInfo, error) {
	conn, err := net.DialTimeout("tcp", addr, 1200*time.Millisecond)
	if err != nil {
		return AirPlayServiceInfo{}, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(1500 * time.Millisecond))

	req := "GET /info RTSP/1.0\r\nCSeq: 1\r\nUser-Agent: AirPlay/366.0\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		return AirPlayServiceInfo{}, err
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		return AirPlayServiceInfo{}, err
	}
	if !strings.HasPrefix(statusLine, "RTSP/1.") || !strings.Contains(statusLine, " 200 ") {
		return AirPlayServiceInfo{}, fmt.Errorf("unexpected RTSP /info status %q", strings.TrimSpace(statusLine))
	}
	contentLen := -1
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return AirPlayServiceInfo{}, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			break
		}
		if colon := strings.IndexByte(trimmed, ':'); colon > 0 {
			if strings.EqualFold(trimmed[:colon], "Content-Length") {
				n, convErr := strconv.Atoi(strings.TrimSpace(trimmed[colon+1:]))
				if convErr != nil || n <= 0 || n > 1<<20 {
					return AirPlayServiceInfo{}, errors.New("invalid RTSP /info Content-Length")
				}
				contentLen = n
			}
		}
	}
	if contentLen <= 0 {
		return AirPlayServiceInfo{}, errors.New("missing RTSP /info Content-Length")
	}
	body := make([]byte, contentLen)
	if _, err := io.ReadFull(br, body); err != nil {
		return AirPlayServiceInfo{}, err
	}
	name, devID, txt, err := parseAirPlayInfoBPList(body)
	if err != nil {
		return AirPlayServiceInfo{}, err
	}
	if defaultPort == 0 {
		defaultPort = 7000
	}
	return AirPlayServiceInfo{
		Name:       name,
		Port:       defaultPort,
		DeviceID:   devID,
		TXTAirPlay: txt,
	}, nil
}

// buildAirPlayPacket encodes a DNS-SD response for _airplay._tcp.local. using
// shairport-sync's live AirPlay 2 keys while advertising AirPlay 2 multi-room
// capability (vv=2), Lithe Audio manufacturer identity, and speaker model icon.
func buildAirPlayPacket(info AirPlayServiceInfo, hostTarget string, ip net.IP, ttl uint32) ([]byte, error) {
	if strings.TrimSpace(info.Name) == "" {
		return nil, errors.New("empty AirPlay name")
	}
	txt := rewriteTXTKey(info.TXTAirPlay, "model", airplayModelName)
	txt = rewriteTXTKey(txt, "vv", "2")
	txt = rewriteTXTKey(txt, "manufacturer", "Lithe Audio")
	txt = rewriteTXTKey(txt, "rsf", "0x0")
	if lookupTXTValue(txt, "btaddr") == "00:00:00:00:00:00" {
		txt = removeTXTKey(txt, "btaddr")
	}
	instanceName := sanitizeInstanceLabel(info.Name) + "." + airplayServiceType
	return buildServicePacket(airplayServiceType, instanceName, hostTarget, info.Port, ip, txt, ttl)
}

// buildRAOPPacket encodes an AirPlay 2-capable _raop._tcp.local. DNS-SD response
// aligned with shairport-sync's live feature flags, public key, and model icon.
func buildRAOPPacket(info AirPlayServiceInfo, hostTarget string, ip net.IP, ttl uint32) ([]byte, error) {
	if strings.TrimSpace(info.Name) == "" {
		return nil, errors.New("empty RAOP name")
	}
	instanceName := raopInstanceName(info)
	ft := lookupTXTValue(info.TXTAirPlay, "features")
	if ft == "" {
		ft = "0x401C4A00,0x5C340"
	}
	sf := lookupTXTValue(info.TXTAirPlay, "flags")
	if sf == "" {
		sf = "0x4"
	}
	pk := lookupTXTValue(info.TXTAirPlay, "pk")
	vs := lookupTXTValue(info.TXTAirPlay, "srcvers")
	if vs == "" {
		vs = "366.0"
	}
	vv := lookupTXTValue(info.TXTAirPlay, "vv")
	if vv == "" || vv == "0" {
		vv = "2"
	}
	txt := []string{
		"ch=2",
		"cn=0,1",
		"da=true",
		"et=0,1",
		"ft=" + ft,
		"md=0,1,2",
		"am=" + airplayModelName,
		"sf=" + sf,
		"sr=44100",
		"ss=16",
		"tp=UDP",
		"vn=65537",
		"vs=" + vs,
		"vv=" + vv,
	}
	if pk != "" {
		txt = append(txt, "pk="+pk)
	}
	return buildServicePacket(raopServiceType, instanceName, hostTarget, info.Port, ip, txt, ttl)
}

func buildServicePacket(serviceType, instanceName, hostTarget string, port uint16, ip net.IP, txtEntries []string, ttl uint32) ([]byte, error) {
	ip4 := ip.To4()
	if ip4 == nil || port == 0 {
		return nil, ErrEndpoint
	}
	buf := make([]byte, 12, 640)
	binary.BigEndian.PutUint16(buf[2:4], dnsFlagResponse|dnsFlagAuthAnswer)
	binary.BigEndian.PutUint16(buf[6:8], 1)   // ANCOUNT = 1 (PTR)
	binary.BigEndian.PutUint16(buf[10:12], 3) // ARCOUNT = 3 (SRV, TXT, A)

	ptrRData, err := encodeDNSSDName(nil, instanceName)
	if err != nil {
		return nil, err
	}
	buf, err = appendDNSSDRRHeader(buf, serviceType, dnsTypePTR, dnsClassIN, ttl, uint16(len(ptrRData)))
	if err != nil {
		return nil, err
	}
	buf = append(buf, ptrRData...)

	srvTarget, err := encodeDNSSDName(nil, hostTarget)
	if err != nil {
		return nil, err
	}
	srvRData := make([]byte, 6+len(srvTarget))
	binary.BigEndian.PutUint16(srvRData[4:6], port)
	copy(srvRData[6:], srvTarget)
	buf, err = appendDNSSDRRHeader(buf, instanceName, dnsTypeSRV, dnsClassIN|dnsCacheFlush, ttl, uint16(len(srvRData)))
	if err != nil {
		return nil, err
	}
	buf = append(buf, srvRData...)

	var txtRData []byte
	for _, entry := range txtEntries {
		if len(entry) == 0 || len(entry) > 255 {
			continue
		}
		txtRData = append(txtRData, byte(len(entry)))
		txtRData = append(txtRData, entry...)
	}
	if len(txtRData) == 0 {
		txtRData = []byte{0}
	}
	buf, err = appendDNSSDRRHeader(buf, instanceName, dnsTypeTXT, dnsClassIN|dnsCacheFlush, ttl, uint16(len(txtRData)))
	if err != nil {
		return nil, err
	}
	buf = append(buf, txtRData...)

	buf, err = appendDNSSDRRHeader(buf, hostTarget, dnsTypeA, dnsClassIN|dnsCacheFlush, ttl, 4)
	if err != nil {
		return nil, err
	}
	buf = append(buf, ip4...)

	if len(buf) > maxDNSPacket {
		return nil, fmt.Errorf("%w: DNS-SD packet exceeds %d bytes (%d)", ErrRecord, maxDNSPacket, len(buf))
	}
	return buf, nil
}

func buildAddressPacket(hostTarget string, ip net.IP, ttl uint32) ([]byte, error) {
	ip4 := ip.To4()
	if ip4 == nil {
		return nil, ErrEndpoint
	}
	buf := make([]byte, 12, 64)
	binary.BigEndian.PutUint16(buf[2:4], dnsFlagResponse|dnsFlagAuthAnswer)
	binary.BigEndian.PutUint16(buf[6:8], 1)
	buf, err := appendDNSSDRRHeader(buf, hostTarget, dnsTypeA, dnsClassIN|dnsCacheFlush, ttl, 4)
	if err != nil {
		return nil, err
	}
	buf = append(buf, ip4...)
	return buf, nil
}

func appendDNSSDRRHeader(buf []byte, name string, rrType, rrClass uint16, ttl uint32, rdLen uint16) ([]byte, error) {
	var err error
	buf, err = encodeDNSSDName(buf, name)
	if err != nil {
		return nil, err
	}
	var meta [10]byte
	binary.BigEndian.PutUint16(meta[0:2], rrType)
	binary.BigEndian.PutUint16(meta[2:4], rrClass)
	binary.BigEndian.PutUint32(meta[4:8], ttl)
	binary.BigEndian.PutUint16(meta[8:10], rdLen)
	return append(buf, meta[:]...), nil
}

// encodeDNSSDName encodes an RFC 6763 DNS-SD name (allowing spaces and
// printable UTF-8 inside service instance labels, unlike strict hostnames).
func encodeDNSSDName(buf []byte, name string) ([]byte, error) {
	trimmed := strings.TrimSuffix(name, ".")
	if trimmed == "" || len(trimmed) > maxDNSNameLen {
		return nil, fmt.Errorf("%w: invalid DNS-SD name %q", ErrRecord, name)
	}
	labels := strings.Split(trimmed, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return nil, fmt.Errorf("%w: invalid DNS-SD label in %q", ErrRecord, name)
		}
		buf = append(buf, byte(len(label)))
		buf = append(buf, label...)
	}
	buf = append(buf, 0)
	return buf, nil
}

func sanitizeInstanceLabel(name string) string {
	cleaned := strings.ReplaceAll(strings.ToValidUTF8(strings.TrimSpace(name), ""), ".", "-")
	return truncateUTF8Label(cleaned, 63)
}

func raopInstanceName(info AirPlayServiceInfo) string {
	macHex := compactUpperMAC(info.DeviceID)
	if macHex == "" {
		macHex = "020000000001"
	}
	prefix := macHex + "@"
	return prefix + truncateUTF8Label(sanitizeInstanceLabel(info.Name), 63-len(prefix)) + "." + raopServiceType
}

func truncateUTF8Label(name string, limit int) string {
	if len(name) <= limit {
		return name
	}
	for limit > 0 && !utf8.RuneStart(name[limit]) {
		limit--
	}
	return name[:limit]
}

func compactUpperMAC(mac string) string {
	var b strings.Builder
	for i := 0; i < len(mac); i++ {
		c := mac[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			if c >= 'a' && c <= 'f' {
				c -= 'a' - 'A'
			}
			b.WriteByte(c)
		}
	}
	if b.Len() != 12 {
		return ""
	}
	return b.String()
}

func rewriteTXTKey(entries []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(entries)+1)
	replaced := false
	for _, e := range entries {
		if strings.HasPrefix(e, prefix) {
			if !replaced {
				out = append(out, prefix+value)
				replaced = true
			}
			continue
		}
		out = append(out, e)
	}
	if !replaced {
		out = append(out, prefix+value)
	}
	return out
}

func lookupTXTValue(entries []string, key string) string {
	prefix := key + "="
	for _, e := range entries {
		if strings.HasPrefix(e, prefix) {
			return strings.TrimPrefix(e, prefix)
		}
	}
	return ""
}

func removeTXTKey(entries []string, key string) []string {
	prefix := key + "="
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if !strings.HasPrefix(e, prefix) {
			out = append(out, e)
		}
	}
	return out
}

type dnsQuestion struct {
	Name  string
	Type  uint16
	Class uint16
	QU    bool
}

func decodeDNSSDQuestions(packet []byte) ([]dnsQuestion, bool, error) {
	if len(packet) < 12 || len(packet) > maxDNSPacket {
		return nil, false, ErrRecord
	}
	flags := binary.BigEndian.Uint16(packet[2:4])
	if flags&dnsFlagResponse != 0 {
		return nil, false, nil
	}
	qdCount := int(binary.BigEndian.Uint16(packet[4:6]))
	if qdCount == 0 || qdCount > maxDNSRecords {
		return nil, false, nil
	}
	offset := 12
	out := make([]dnsQuestion, 0, qdCount)
	for i := 0; i < qdCount; i++ {
		qname, next, err := decodeDNSSDName(packet, offset)
		if err != nil || next+4 > len(packet) {
			return nil, false, err
		}
		qtype := binary.BigEndian.Uint16(packet[next : next+2])
		rawClass := binary.BigEndian.Uint16(packet[next+2 : next+4])
		offset = next + 4
		out = append(out, dnsQuestion{
			Name:  qname,
			Type:  qtype,
			Class: rawClass &^ dnsCacheFlush,
			QU:    rawClass&dnsCacheFlush != 0,
		})
	}
	return out, true, nil
}

func decodeDNSSDName(packet []byte, start int) (string, int, error) {
	if start < 0 || start >= len(packet) {
		return "", 0, ErrRecord
	}
	var labels []string
	pos := start
	nextOffset := -1
	hops := 0
	totalLen := 0
	for {
		if pos >= len(packet) {
			return "", 0, ErrRecord
		}
		length := int(packet[pos])
		if length == 0 {
			if nextOffset == -1 {
				nextOffset = pos + 1
			}
			break
		}
		if length&0xC0 == 0xC0 {
			if pos+1 >= len(packet) {
				return "", 0, ErrRecord
			}
			target := ((length & 0x3F) << 8) | int(packet[pos+1])
			if target < 12 || target >= pos {
				return "", 0, ErrRecord
			}
			if nextOffset == -1 {
				nextOffset = pos + 2
			}
			hops++
			if hops > maxPointerHops {
				return "", 0, ErrRecord
			}
			pos = target
			continue
		}
		if length&0xC0 != 0 {
			return "", 0, ErrRecord
		}
		pos++
		if pos+length > len(packet) {
			return "", 0, ErrRecord
		}
		totalLen += length + 1
		if totalLen > maxDNSNameLen {
			return "", 0, ErrRecord
		}
		labels = append(labels, strings.ToLower(string(packet[pos:pos+length])))
		pos += length
	}
	if len(labels) == 0 {
		return "", 0, ErrRecord
	}
	return strings.Join(labels, ".") + ".", nextOffset, nil
}

// parseAirPlayInfoBPList extracts name, deviceID, and txtAirPlay entries from
// shairport-sync's binary plist /info payload without external dependencies.
func parseAirPlayInfoBPList(data []byte) (name, deviceID string, txt []string, err error) {
	if len(data) < 40 || string(data[:8]) != "bplist00" {
		return "", "", nil, errors.New("not a bplist00 payload")
	}
	trailer := data[len(data)-32:]
	offSize := int(trailer[6])
	refSize := int(trailer[7])
	numObjects := binary.BigEndian.Uint64(trailer[8:16])
	topObject := binary.BigEndian.Uint64(trailer[16:24])
	offTableStart := binary.BigEndian.Uint64(trailer[24:32])

	if offSize < 1 || offSize > 8 || refSize < 1 || refSize > 8 || numObjects == 0 || numObjects > 4096 {
		return "", "", nil, errors.New("invalid bplist00 trailer bounds")
	}
	if offTableStart < 8 || offTableStart+numObjects*uint64(offSize) > uint64(len(data)-32) {
		return "", "", nil, errors.New("bplist00 offset table out of bounds")
	}
	if topObject >= numObjects {
		return "", "", nil, errors.New("bplist00 top object out of bounds")
	}

	readUint := func(pos uint64, width int) uint64 {
		var v uint64
		for i := 0; i < width; i++ {
			v = (v << 8) | uint64(data[pos+uint64(i)])
		}
		return v
	}
	objOffset := func(idx uint64) (uint64, error) {
		if idx >= numObjects {
			return 0, errors.New("bplist00 object index out of range")
		}
		off := readUint(offTableStart+idx*uint64(offSize), offSize)
		if off < 8 || off >= offTableStart {
			return 0, errors.New("bplist00 object offset out of range")
		}
		return off, nil
	}
	readCount := func(pos uint64, nibble byte) (uint64, uint64, error) {
		if nibble != 0x0F {
			return uint64(nibble), pos + 1, nil
		}
		if pos+1 >= offTableStart {
			return 0, 0, errors.New("bplist00 truncated length int")
		}
		intMarker := data[pos+1]
		if intMarker>>4 != 0x1 {
			return 0, 0, errors.New("bplist00 non-int extended count")
		}
		intLen := 1 << int(intMarker&0x0F)
		if intLen > 8 || pos+2+uint64(intLen) > offTableStart {
			return 0, 0, errors.New("bplist00 extended count out of bounds")
		}
		return readUint(pos+2, intLen), pos + 2 + uint64(intLen), nil
	}
	var decodeObj func(idx uint64, depth int) (any, error)
	decodeObj = func(idx uint64, depth int) (any, error) {
		if depth > 8 {
			return nil, errors.New("bplist00 depth exceeded")
		}
		pos, err := objOffset(idx)
		if err != nil {
			return nil, err
		}
		marker := data[pos]
		kind, info := marker>>4, marker&0x0F
		switch kind {
		case 0x4: // data
			cnt, start, err := readCount(pos, info)
			if err != nil || start+cnt > offTableStart {
				return nil, errors.New("bplist00 data out of bounds")
			}
			cp := make([]byte, cnt)
			copy(cp, data[start:start+cnt])
			return cp, nil
		case 0x5: // ASCII string
			cnt, start, err := readCount(pos, info)
			if err != nil || start+cnt > offTableStart {
				return nil, errors.New("bplist00 ASCII string out of bounds")
			}
			return string(data[start : start+cnt]), nil
		case 0x6: // UTF-16BE string
			cnt, start, err := readCount(pos, info)
			if err != nil || start+cnt*2 > offTableStart {
				return nil, errors.New("bplist00 UTF-16 string out of bounds")
			}
			units := make([]uint16, cnt)
			for i := uint64(0); i < cnt; i++ {
				units[i] = binary.BigEndian.Uint16(data[start+i*2:])
			}
			return string(utf16.Decode(units)), nil
		case 0xA: // array
			cnt, start, err := readCount(pos, info)
			if err != nil || cnt > 256 || start+cnt*uint64(refSize) > offTableStart {
				return nil, errors.New("bplist00 array out of bounds")
			}
			arr := make([]any, 0, cnt)
			for i := uint64(0); i < cnt; i++ {
				ref := readUint(start+i*uint64(refSize), refSize)
				elem, err := decodeObj(ref, depth+1)
				if err != nil {
					return nil, err
				}
				arr = append(arr, elem)
			}
			return arr, nil
		case 0xD: // dict
			cnt, start, err := readCount(pos, info)
			if err != nil || cnt > 256 || start+cnt*2*uint64(refSize) > offTableStart {
				return nil, errors.New("bplist00 dict out of bounds")
			}
			out := make(map[string]any, cnt)
			for i := uint64(0); i < cnt; i++ {
				kRef := readUint(start+i*uint64(refSize), refSize)
				vRef := readUint(start+(cnt+i)*uint64(refSize), refSize)
				kObj, err := decodeObj(kRef, depth+1)
				if err != nil {
					return nil, err
				}
				kStr, ok := kObj.(string)
				if !ok {
					continue
				}
				vObj, err := decodeObj(vRef, depth+1)
				if err != nil {
					return nil, err
				}
				out[kStr] = vObj
			}
			return out, nil
		default:
			return nil, nil
		}
	}

	top, err := decodeObj(topObject, 0)
	if err != nil {
		return "", "", nil, err
	}
	dict, ok := top.(map[string]any)
	if !ok {
		return "", "", nil, errors.New("bplist00 root is not a dictionary")
	}
	if n, ok := dict["name"].(string); ok {
		name = n
	}
	if d, ok := dict["deviceID"].(string); ok {
		deviceID = d
	}
	switch rawTxt := dict["txtAirPlay"].(type) {
	case []byte:
		txt = parseLengthPrefixedTXT(rawTxt)
	case []any:
		for _, item := range rawTxt {
			switch v := item.(type) {
			case string:
				if v != "" {
					txt = append(txt, v)
				}
			case []byte:
				txt = append(txt, parseLengthPrefixedTXT(v)...)
			}
		}
	}
	if deviceID == "" {
		deviceID = lookupTXTValue(txt, "deviceid")
	}
	return name, deviceID, txt, nil
}

func parseLengthPrefixedTXT(blob []byte) []string {
	var out []string
	for off := 0; off < len(blob); {
		n := int(blob[off])
		off++
		if n == 0 || off+n > len(blob) {
			break
		}
		out = append(out, string(blob[off:off+n]))
		off += n
	}
	return out
}
