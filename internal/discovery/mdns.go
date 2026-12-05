package discovery

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"speakerplatform/internal/httpapi"
	"speakerplatform/internal/pairingclient"
)

const (
	dnsFlagResponse   uint16 = 0x8000
	dnsFlagAuthAnswer uint16 = 0x0400
	dnsTypeA          uint16 = 1
	dnsTypePTR        uint16 = 12
	dnsTypeTXT        uint16 = 16
	dnsTypeAAAA       uint16 = 28
	dnsTypeSRV        uint16 = 33
	dnsTypeANY        uint16 = 255
	dnsClassIN        uint16 = 1
	dnsCacheFlush     uint16 = 0x8000
	defaultDNSTTL     uint32 = 120
	maxDNSPacket             = 1472
	maxDNSRecords            = 16
	maxDNSNameLen            = 253
	maxPointerHops           = 8
)

// Advertisement combines a validated _lithe-speaker._tcp.local. TXT Record with
// its SRV/A/AAAA loopback endpoint for DNS-SD wire synthesis and verification.
type Advertisement struct {
	Record Record `json:"record"`
	Host   string `json:"host"`
	Port   uint16 `json:"port"`
	TTL    uint32 `json:"ttl"`
}

// Validate checks that the advertisement's TXT record and loopback endpoint
// satisfy all prototype safety invariants.
func (a Advertisement) Validate() error {
	if err := a.Record.Validate(); err != nil {
		return err
	}
	if _, err := ValidateLoopbackEndpoint(a.Host, a.Port); err != nil {
		return err
	}
	return nil
}

func encodeDNSName(buf []byte, name string) ([]byte, error) {
	trimmed := strings.TrimSuffix(name, ".")
	if trimmed == "" || len(trimmed) > maxDNSNameLen {
		return nil, fmt.Errorf("%w: invalid DNS name %q", ErrRecord, name)
	}
	labels := strings.Split(trimmed, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return nil, fmt.Errorf("%w: invalid DNS label in %q", ErrRecord, name)
		}
		for i := 0; i < len(label); i++ {
			if label[i] <= 0x20 || label[i] > 0x7e {
				return nil, fmt.Errorf("%w: non-ASCII character in DNS label %q", ErrRecord, label)
			}
		}
		buf = append(buf, byte(len(label)))
		buf = append(buf, label...)
	}
	buf = append(buf, 0)
	return buf, nil
}

func decodeDNSName(packet []byte, start int) (string, int, error) {
	if start < 0 || start >= len(packet) {
		return "", 0, fmt.Errorf("%w: DNS name offset out of bounds", ErrRecord)
	}
	var labels []string
	pos := start
	nextOffset := -1
	hops := 0
	totalLen := 0

	for {
		if pos >= len(packet) {
			return "", 0, fmt.Errorf("%w: truncated DNS name", ErrRecord)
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
				return "", 0, fmt.Errorf("%w: truncated DNS compression pointer", ErrRecord)
			}
			target := ((length & 0x3F) << 8) | int(packet[pos+1])
			if target < 12 || target >= pos {
				return "", 0, fmt.Errorf("%w: invalid or forward DNS compression pointer", ErrRecord)
			}
			if nextOffset == -1 {
				nextOffset = pos + 2
			}
			hops++
			if hops > maxPointerHops {
				return "", 0, fmt.Errorf("%w: DNS compression pointer hop limit exceeded", ErrRecord)
			}
			pos = target
			continue
		}
		if length&0xC0 != 0 {
			return "", 0, fmt.Errorf("%w: unsupported DNS label prefix", ErrRecord)
		}
		pos++
		if pos+length > len(packet) {
			return "", 0, fmt.Errorf("%w: truncated DNS label bytes", ErrRecord)
		}
		label := string(packet[pos : pos+length])
		for i := 0; i < len(label); i++ {
			if label[i] <= 0x20 || label[i] > 0x7e {
				return "", 0, fmt.Errorf("%w: invalid byte in DNS label", ErrRecord)
			}
		}
		totalLen += length + 1
		if totalLen > maxDNSNameLen {
			return "", 0, fmt.Errorf("%w: DNS name exceeds maximum length", ErrRecord)
		}
		labels = append(labels, strings.ToLower(label))
		pos += length
	}
	if len(labels) == 0 {
		return "", 0, fmt.Errorf("%w: empty DNS root name not permitted", ErrRecord)
	}
	return strings.Join(labels, ".") + ".", nextOffset, nil
}

// EncodePTRQuery constructs a DNS-SD PTR query packet for
// _lithe-speaker._tcp.local.
func EncodePTRQuery(queryID uint16) ([]byte, error) {
	buf := make([]byte, 12, 64)
	binary.BigEndian.PutUint16(buf[0:2], queryID)
	binary.BigEndian.PutUint16(buf[2:4], 0) // standard query
	binary.BigEndian.PutUint16(buf[4:6], 1) // QDCOUNT = 1
	var err error
	buf, err = encodeDNSName(buf, ServiceType)
	if err != nil {
		return nil, err
	}
	var qtail [4]byte
	binary.BigEndian.PutUint16(qtail[0:2], dnsTypePTR)
	binary.BigEndian.PutUint16(qtail[2:4], dnsClassIN)
	buf = append(buf, qtail[:]...)
	return buf, nil
}

// DecodePTRQuery parses an incoming DNS query packet and returns (queryID,
// matched, err) where matched is true when a question asks for
// _lithe-speaker._tcp.local. (PTR or ANY, class IN).
func DecodePTRQuery(packet []byte) (uint16, bool, error) {
	if len(packet) < 12 || len(packet) > maxDNSPacket {
		return 0, false, fmt.Errorf("%w: DNS query size out of bounds", ErrRecord)
	}
	queryID := binary.BigEndian.Uint16(packet[0:2])
	flags := binary.BigEndian.Uint16(packet[2:4])
	if flags&dnsFlagResponse != 0 {
		return 0, false, fmt.Errorf("%w: packet is a response, not a query", ErrRecord)
	}
	qdCount := int(binary.BigEndian.Uint16(packet[4:6]))
	anCount := int(binary.BigEndian.Uint16(packet[6:8]))
	nsCount := int(binary.BigEndian.Uint16(packet[8:10]))
	arCount := int(binary.BigEndian.Uint16(packet[10:12]))
	if qdCount == 0 || qdCount > maxDNSRecords || anCount+nsCount+arCount > maxDNSRecords {
		return 0, false, fmt.Errorf("%w: DNS query record counts out of bounds", ErrRecord)
	}
	offset := 12
	matched := false
	for i := 0; i < qdCount; i++ {
		qname, next, err := decodeDNSName(packet, offset)
		if err != nil {
			return 0, false, err
		}
		if next+4 > len(packet) {
			return 0, false, fmt.Errorf("%w: truncated DNS question", ErrRecord)
		}
		qtype := binary.BigEndian.Uint16(packet[next : next+2])
		qclass := binary.BigEndian.Uint16(packet[next+2 : next+4]) &^ dnsCacheFlush
		offset = next + 4
		if qname == ServiceType && qclass == dnsClassIN && (qtype == dnsTypePTR || qtype == dnsTypeANY) {
			matched = true
		}
	}
	return queryID, matched, nil
}

func appendRRHeader(buf []byte, name string, rrType, rrClass uint16, ttl uint32, rdLen uint16) ([]byte, error) {
	var err error
	buf, err = encodeDNSName(buf, name)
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

// EncodeAdvertisement serializes a validated Advertisement into a DNS-SD wire
// response packet containing PTR, SRV, TXT, and A/AAAA records.
func EncodeAdvertisement(queryID uint16, adv Advertisement) ([]byte, error) {
	if err := adv.Validate(); err != nil {
		return nil, err
	}
	ip := net.ParseIP(adv.Host)
	if ip == nil || !ip.IsLoopback() {
		return nil, ErrEndpoint
	}
	return encodeAdvertisementPacket(queryID, adv, ip)
}

func encodeAdvertisementPacket(queryID uint16, adv Advertisement, ip net.IP) ([]byte, error) {
	txtEntries, err := adv.Record.FormatTXT()
	if err != nil {
		return nil, err
	}
	ttl := adv.TTL
	if ttl == 0 {
		ttl = defaultDNSTTL
	}

	instanceName := adv.Record.DeviceID + "." + ServiceType
	hostTarget := adv.Record.DeviceID + ".local."

	buf := make([]byte, 12, 512)
	binary.BigEndian.PutUint16(buf[0:2], queryID)
	binary.BigEndian.PutUint16(buf[2:4], dnsFlagResponse|dnsFlagAuthAnswer)
	binary.BigEndian.PutUint16(buf[4:6], 0) // QDCOUNT = 0
	binary.BigEndian.PutUint16(buf[6:8], 1) // ANCOUNT = 1 (PTR)
	binary.BigEndian.PutUint16(buf[8:10], 0)
	binary.BigEndian.PutUint16(buf[10:12], 3) // ARCOUNT = 3 (SRV, TXT, A/AAAA)

	// 1. PTR record: _lithe-speaker._tcp.local. -> <device>._lithe-speaker._tcp.local.
	ptrRData, err := encodeDNSName(nil, instanceName)
	if err != nil {
		return nil, err
	}
	buf, err = appendRRHeader(buf, ServiceType, dnsTypePTR, dnsClassIN, ttl, uint16(len(ptrRData)))
	if err != nil {
		return nil, err
	}
	buf = append(buf, ptrRData...)

	// 2. SRV record: <device>._lithe-speaker._tcp.local. -> 0 0 <port> <device>.local.
	srvTarget, err := encodeDNSName(nil, hostTarget)
	if err != nil {
		return nil, err
	}
	srvRData := make([]byte, 6+len(srvTarget))
	binary.BigEndian.PutUint16(srvRData[0:2], 0) // priority
	binary.BigEndian.PutUint16(srvRData[2:4], 0) // weight
	binary.BigEndian.PutUint16(srvRData[4:6], adv.Port)
	copy(srvRData[6:], srvTarget)
	buf, err = appendRRHeader(buf, instanceName, dnsTypeSRV, dnsClassIN|dnsCacheFlush, ttl, uint16(len(srvRData)))
	if err != nil {
		return nil, err
	}
	buf = append(buf, srvRData...)

	// 3. TXT record: <device>._lithe-speaker._tcp.local. -> length-prefixed strings
	var txtRData []byte
	for _, entry := range txtEntries {
		if len(entry) == 0 || len(entry) > 255 {
			return nil, ErrRecord
		}
		txtRData = append(txtRData, byte(len(entry)))
		txtRData = append(txtRData, entry...)
	}
	buf, err = appendRRHeader(buf, instanceName, dnsTypeTXT, dnsClassIN|dnsCacheFlush, ttl, uint16(len(txtRData)))
	if err != nil {
		return nil, err
	}
	buf = append(buf, txtRData...)

	// 4. A or AAAA record: <device>.local. -> loopback IP
	if ip4 := ip.To4(); ip4 != nil {
		buf, err = appendRRHeader(buf, hostTarget, dnsTypeA, dnsClassIN|dnsCacheFlush, ttl, 4)
		if err != nil {
			return nil, err
		}
		buf = append(buf, ip4...)
	} else {
		ip16 := ip.To16()
		buf, err = appendRRHeader(buf, hostTarget, dnsTypeAAAA, dnsClassIN|dnsCacheFlush, ttl, 16)
		if err != nil {
			return nil, err
		}
		buf = append(buf, ip16...)
	}

	if len(buf) > maxDNSPacket {
		return nil, fmt.Errorf("%w: encoded DNS-SD packet exceeds %d bytes", ErrRecord, maxDNSPacket)
	}
	return buf, nil
}

// DecodeAdvertisement parses and validates a DNS-SD wire response packet into
// an Advertisement, verifying that the PTR, SRV, TXT, and A/AAAA records are
// mutually consistent and resolve to a loopback endpoint.
func DecodeAdvertisement(packet []byte) (Advertisement, error) {
	if len(packet) < 12 || len(packet) > maxDNSPacket {
		return Advertisement{}, fmt.Errorf("%w: DNS response size out of bounds", ErrRecord)
	}
	flags := binary.BigEndian.Uint16(packet[2:4])
	if flags&dnsFlagResponse == 0 || flags&0x000F != 0 {
		return Advertisement{}, fmt.Errorf("%w: invalid DNS response flags 0x%04x", ErrRecord, flags)
	}
	qdCount := int(binary.BigEndian.Uint16(packet[4:6]))
	anCount := int(binary.BigEndian.Uint16(packet[6:8]))
	nsCount := int(binary.BigEndian.Uint16(packet[8:10]))
	arCount := int(binary.BigEndian.Uint16(packet[10:12]))
	totalRR := anCount + nsCount + arCount
	if qdCount > maxDNSRecords || totalRR < 4 || totalRR > maxDNSRecords {
		return Advertisement{}, fmt.Errorf("%w: DNS record counts out of bounds", ErrRecord)
	}

	offset := 12
	for i := 0; i < qdCount; i++ {
		_, next, err := decodeDNSName(packet, offset)
		if err != nil {
			return Advertisement{}, err
		}
		if next+4 > len(packet) {
			return Advertisement{}, fmt.Errorf("%w: truncated question in DNS response", ErrRecord)
		}
		offset = next + 4
	}

	var (
		ptrInstance string
		srvOwner    string
		srvTarget   string
		srvPort     uint16
		srvTTL      uint32
		txtOwner    string
		txtEntries  []string
		addrOwner   string
		addrHost    string
	)

	for i := 0; i < totalRR; i++ {
		rrName, next, err := decodeDNSName(packet, offset)
		if err != nil {
			return Advertisement{}, err
		}
		if next+10 > len(packet) {
			return Advertisement{}, fmt.Errorf("%w: truncated DNS resource record header", ErrRecord)
		}
		rrType := binary.BigEndian.Uint16(packet[next : next+2])
		rrClass := binary.BigEndian.Uint16(packet[next+2:next+4]) &^ dnsCacheFlush
		rrTTL := binary.BigEndian.Uint32(packet[next+4 : next+8])
		rdLen := int(binary.BigEndian.Uint16(packet[next+8 : next+10]))
		rdataStart := next + 10
		rdataEnd := rdataStart + rdLen
		if rdataEnd > len(packet) {
			return Advertisement{}, fmt.Errorf("%w: truncated DNS resource record payload", ErrRecord)
		}
		offset = rdataEnd

		if rrClass != dnsClassIN {
			return Advertisement{}, fmt.Errorf("%w: unsupported DNS class %d", ErrRecord, rrClass)
		}

		switch rrType {
		case dnsTypePTR:
			if rrName != ServiceType || ptrInstance != "" {
				return Advertisement{}, fmt.Errorf("%w: unexpected or duplicate PTR record", ErrRecord)
			}
			target, end, err := decodeDNSName(packet, rdataStart)
			if err != nil || end != rdataEnd {
				return Advertisement{}, fmt.Errorf("%w: invalid PTR RDATA", ErrRecord)
			}
			ptrInstance = target
		case dnsTypeSRV:
			if srvOwner != "" || rdLen < 7 {
				return Advertisement{}, fmt.Errorf("%w: duplicate or short SRV record", ErrRecord)
			}
			srvPort = binary.BigEndian.Uint16(packet[rdataStart+4 : rdataStart+6])
			target, end, err := decodeDNSName(packet, rdataStart+6)
			if err != nil || end != rdataEnd {
				return Advertisement{}, fmt.Errorf("%w: invalid SRV target name", ErrRecord)
			}
			srvOwner = rrName
			srvTarget = target
			srvTTL = rrTTL
		case dnsTypeTXT:
			if txtOwner != "" || rdLen == 0 {
				return Advertisement{}, fmt.Errorf("%w: duplicate or empty TXT record", ErrRecord)
			}
			pos := rdataStart
			for pos < rdataEnd {
				slen := int(packet[pos])
				pos++
				if slen == 0 || pos+slen > rdataEnd {
					return Advertisement{}, fmt.Errorf("%w: malformed TXT character-string", ErrRecord)
				}
				txtEntries = append(txtEntries, string(packet[pos:pos+slen]))
				pos += slen
			}
			txtOwner = rrName
		case dnsTypeA:
			if addrOwner != "" || rdLen != 4 {
				return Advertisement{}, fmt.Errorf("%w: duplicate or invalid A record", ErrRecord)
			}
			addrOwner = rrName
			addrHost = net.IP(packet[rdataStart:rdataEnd]).String()
		case dnsTypeAAAA:
			if addrOwner != "" || rdLen != 16 {
				return Advertisement{}, fmt.Errorf("%w: duplicate or invalid AAAA record", ErrRecord)
			}
			addrOwner = rrName
			addrHost = net.IP(packet[rdataStart:rdataEnd]).String()
		default:
			return Advertisement{}, fmt.Errorf("%w: unsupported DNS record type %d", ErrRecord, rrType)
		}
	}
	if offset != len(packet) {
		return Advertisement{}, fmt.Errorf("%w: trailing bytes after DNS records", ErrRecord)
	}
	if ptrInstance == "" || srvOwner != ptrInstance || txtOwner != ptrInstance || addrOwner != srvTarget {
		return Advertisement{}, fmt.Errorf("%w: inconsistent PTR/SRV/TXT/A record names", ErrRecord)
	}

	rec, err := ParseTXT(txtEntries)
	if err != nil {
		return Advertisement{}, err
	}
	expectedInstance := rec.DeviceID + "." + ServiceType
	expectedHostTarget := rec.DeviceID + ".local."
	if ptrInstance != expectedInstance || srvTarget != expectedHostTarget {
		return Advertisement{}, fmt.Errorf("%w: DNS instance/host names disagree with TXT device_id", ErrRecord)
	}
	if _, err := ValidateLoopbackEndpoint(addrHost, srvPort); err != nil {
		return Advertisement{}, err
	}
	return Advertisement{
		Record: rec,
		Host:   addrHost,
		Port:   srvPort,
		TTL:    srvTTL,
	}, nil
}

// Responder answers _lithe-speaker._tcp.local. PTR/ANY queries with a single
// validated loopback Advertisement. It does not bind a multicast socket.
type Responder struct {
	adv Advertisement
}

// NewResponder constructs a validated DNS-SD Responder for adv.
func NewResponder(adv Advertisement) (*Responder, error) {
	if err := adv.Validate(); err != nil {
		return nil, err
	}
	return &Responder{adv: adv}, nil
}

// HandleQuery decodes a DNS query packet and returns (responsePacket, matched,
// err).
func (r *Responder) HandleQuery(packet []byte) ([]byte, bool, error) {
	queryID, matched, err := DecodePTRQuery(packet)
	if err != nil || !matched {
		return nil, false, err
	}
	resp, err := EncodeAdvertisement(queryID, r.adv)
	if err != nil {
		return nil, false, err
	}
	return resp, true, nil
}

// DiscoverAndVerify sends a _lithe-speaker._tcp.local. PTR query over rw,
// decodes and validates the DNS-SD response packet, probes the discovered
// loopback TLS 1.3 endpoint, cross-verifies the leaf certificate against the
// TXT record, and returns a fingerprint-pinned pairingclient.Client.
func DiscoverAndVerify(
	ctx context.Context,
	rw io.ReadWriter,
	queryID uint16,
	dial pairingclient.DialFunc,
) (*pairingclient.Client, Advertisement, pairingclient.Descriptor, error) {
	if rw == nil {
		return nil, Advertisement{}, pairingclient.Descriptor{}, errors.New("nil discovery transport")
	}
	query, err := EncodePTRQuery(queryID)
	if err != nil {
		return nil, Advertisement{}, pairingclient.Descriptor{}, err
	}
	if _, err := rw.Write(query); err != nil {
		return nil, Advertisement{}, pairingclient.Descriptor{}, err
	}
	buf := make([]byte, maxDNSPacket+1)
	n, err := rw.Read(buf)
	if err != nil {
		return nil, Advertisement{}, pairingclient.Descriptor{}, err
	}
	if n > maxDNSPacket {
		return nil, Advertisement{}, pairingclient.Descriptor{}, fmt.Errorf("%w: oversized DNS response", ErrRecord)
	}
	adv, err := DecodeAdvertisement(buf[:n])
	if err != nil {
		return nil, Advertisement{}, pairingclient.Descriptor{}, err
	}
	txtEntries, err := adv.Record.FormatTXT()
	if err != nil {
		return nil, Advertisement{}, pairingclient.Descriptor{}, err
	}
	client, desc, err := ProbeAndVerify(ctx, adv.Host, adv.Port, txtEntries, dial)
	if err != nil {
		return nil, Advertisement{}, pairingclient.Descriptor{}, err
	}
	return client, adv, desc, nil
}

// LoopbackServer serves a Responder over a unicast loopback UDP socket
// (127.0.0.1 or ::1). It never binds a wildcard address or joins a multicast
// group, and it drops queries from non-loopback peers.
type LoopbackServer struct {
	responder *Responder
	conn      net.PacketConn
}

// ListenLoopback binds a unicast loopback UDP socket for r.
func (r *Responder) ListenLoopback(listen string) (*LoopbackServer, error) {
	if err := httpapi.ValidateListen(listen); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrEndpoint, err)
	}
	conn, err := net.ListenPacket("udp", listen)
	if err != nil {
		return nil, err
	}
	return &LoopbackServer{responder: r, conn: conn}, nil
}

// Addr returns the bound loopback UDP address.
func (s *LoopbackServer) Addr() net.Addr {
	return s.conn.LocalAddr()
}

// Close closes the underlying loopback UDP socket.
func (s *LoopbackServer) Close() error {
	return s.conn.Close()
}

// Serve answers _lithe-speaker._tcp.local. PTR/ANY queries until ctx is
// cancelled or Close is called.
func (s *LoopbackServer) Serve(ctx context.Context) error {
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = s.conn.Close()
		case <-done:
		}
	}()
	buf := make([]byte, maxDNSPacket+1)
	for {
		n, peer, err := s.conn.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
				return nil
			}
			return err
		}
		udpPeer, ok := peer.(*net.UDPAddr)
		if !ok || !udpPeer.IP.IsLoopback() || n > maxDNSPacket {
			continue
		}
		resp, matched, err := s.responder.HandleQuery(buf[:n])
		if err != nil || !matched {
			continue
		}
		_, _ = s.conn.WriteTo(resp, peer)
	}
}

// DiscoverAndVerifyUDP sends a unicast DNS-SD PTR query to a loopback UDP
// responder (127.0.0.1:<port> or [::1]:<port>), validates the response, and
// cross-verifies the discovered TLS 1.3 pairing endpoint.
func DiscoverAndVerifyUDP(
	ctx context.Context,
	serverAddr string,
	queryID uint16,
	dial pairingclient.DialFunc,
) (*pairingclient.Client, Advertisement, pairingclient.Descriptor, error) {
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(serverAddr))
	if err != nil {
		return nil, Advertisement{}, pairingclient.Descriptor{}, fmt.Errorf("%w: %v", ErrEndpoint, err)
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil || portNum <= 0 || portNum > 65535 {
		return nil, Advertisement{}, pairingclient.Descriptor{}, fmt.Errorf("%w: invalid UDP port", ErrEndpoint)
	}
	if _, err := ValidateLoopbackEndpoint(host, uint16(portNum)); err != nil {
		return nil, Advertisement{}, pairingclient.Descriptor{}, err
	}
	ip := net.ParseIP(host)
	localIP := net.IPv4(127, 0, 0, 1)
	if ip != nil && ip.To4() == nil {
		localIP = net.IPv6loopback
	}
	conn, err := net.DialUDP("udp", &net.UDPAddr{IP: localIP, Port: 0}, &net.UDPAddr{IP: ip, Port: portNum})
	if err != nil {
		return nil, Advertisement{}, pairingclient.Descriptor{}, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	}
	return DiscoverAndVerify(ctx, conn, queryID, dial)
}
