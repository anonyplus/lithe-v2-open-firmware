package discovery

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"time"
)

var mdnsMulticastAddr = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}

// LANMulticastServer announces and answers _lithe-speaker._tcp.local.,
// _airplay._tcp.local., and _raop._tcp.local. queries over UDP multicast/unicast.
type LANMulticastServer struct {
	conn       *net.UDPConn
	ip         net.IP
	hostTarget string
	lithePkt   []byte

	mu         sync.RWMutex
	airplayPkt []byte
	raopPkt    []byte
	addrPkt    []byte
	apInstName string
	raopInst   string
}

// ListenLANMulticast joins 224.0.0.251:5353 on the named interface (or the
// first up non-loopback IPv4 interface if ifaceName is empty) and prepares the
// _lithe-speaker._tcp.local. DNS-SD response packet.
func ListenLANMulticast(rec Record, ifaceName string, port uint16) (*LANMulticastServer, error) {
	if port == 0 {
		return nil, ErrEndpoint
	}
	iface, ip, err := findLANInterface(ifaceName)
	if err != nil {
		return nil, err
	}
	adv := Advertisement{Record: rec, Host: ip.String(), Port: port, TTL: defaultDNSTTL}
	lithePkt, err := encodeAdvertisementPacket(0, adv, ip)
	if err != nil {
		return nil, err
	}
	hostTarget := rec.DeviceID + ".local."
	addrPkt, _ := buildAddressPacket(hostTarget, ip, defaultDNSTTL)
	conn, err := net.ListenMulticastUDP("udp4", iface, mdnsMulticastAddr)
	if err != nil {
		return nil, err
	}
	return &LANMulticastServer{
		conn:       conn,
		ip:         ip,
		hostTarget: strings.ToLower(hostTarget),
		lithePkt:   lithePkt,
		addrPkt:    addrPkt,
	}, nil
}

func findLANInterface(preferred string) (*net.Interface, net.IP, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, nil, err
	}
	for _, ifc := range ifaces {
		if preferred != "" && ifc.Name != preferred {
			continue
		}
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			if ip4 := ipNet.IP.To4(); ip4 != nil && !ip4.IsLoopback() {
				c := ifc
				return &c, ip4, nil
			}
		}
	}
	return nil, nil, ErrEndpoint
}

// Close closes the underlying multicast UDP socket.
func (s *LANMulticastServer) Close() error {
	if s == nil || s.conn == nil {
		return nil
	}
	return s.conn.Close()
}

// SetAirPlayInfo updates (or clears when info == nil) the advertised
// _airplay._tcp.local. and _raop._tcp.local. DNS-SD packets.
func (s *LANMulticastServer) SetAirPlayInfo(info *AirPlayServiceInfo) error {
	if s == nil {
		return nil
	}
	if info == nil {
		s.mu.Lock()
		hadAirPlay := len(s.airplayPkt) > 0 || len(s.raopPkt) > 0
		s.airplayPkt = nil
		s.raopPkt = nil
		s.apInstName = ""
		s.raopInst = ""
		s.mu.Unlock()
		if hadAirPlay && s.conn != nil {
			// Best-effort clear; next periodic announce won't include AirPlay.
			_, _ = s.conn.WriteToUDP(s.lithePkt, mdnsMulticastAddr)
		}
		return nil
	}
	apPkt, err := buildAirPlayPacket(*info, s.hostTarget, s.ip, defaultDNSTTL)
	if err != nil {
		return err
	}
	raopPkt, err := buildRAOPPacket(*info, s.hostTarget, s.ip, defaultDNSTTL)
	if err != nil {
		return err
	}
	apInst := strings.ToLower(sanitizeInstanceLabel(info.Name) + "." + airplayServiceType)
	raopInst := strings.ToLower(raopInstanceName(*info))

	s.mu.Lock()
	s.airplayPkt = apPkt
	s.raopPkt = raopPkt
	s.apInstName = apInst
	s.raopInst = raopInst
	s.mu.Unlock()
	if s.conn != nil {
		_, _ = s.conn.WriteToUDP(apPkt, mdnsMulticastAddr)
		_, _ = s.conn.WriteToUDP(raopPkt, mdnsMulticastAddr)
	}
	return nil
}

func (s *LANMulticastServer) announceAll() {
	s.mu.RLock()
	apPkt := s.airplayPkt
	raopPkt := s.raopPkt
	s.mu.RUnlock()
	_, _ = s.conn.WriteToUDP(s.lithePkt, mdnsMulticastAddr)
	if len(apPkt) > 0 {
		_, _ = s.conn.WriteToUDP(apPkt, mdnsMulticastAddr)
	}
	if len(raopPkt) > 0 {
		_, _ = s.conn.WriteToUDP(raopPkt, mdnsMulticastAddr)
	}
}

// Serve sends unsolicited announcements, repeats every 60s, and answers
// _lithe-speaker._tcp.local., _airplay._tcp.local., _raop._tcp.local., and
// host A queries until ctx is cancelled.
func (s *LANMulticastServer) Serve(ctx context.Context) error {
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = s.conn.Close()
		case <-done:
		}
	}()
	s.announceAll()
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-ticker.C:
				s.announceAll()
			}
		}
	}()
	buf := make([]byte, maxDNSPacket+1)
	for {
		n, peer, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
				return nil
			}
			return err
		}
		if n > maxDNSPacket {
			continue
		}
		qs, isQuery, err := decodeDNSSDQuestions(buf[:n])
		if err != nil || !isQuery {
			continue
		}
		s.mu.RLock()
		apPkt := s.airplayPkt
		raopPkt := s.raopPkt
		apInst := s.apInstName
		raopInst := s.raopInst
		s.mu.RUnlock()

		var sendLithe, sendAP, sendRAOP, sendAddr bool
		var unicastPeer bool
		for _, q := range qs {
			if q.Class != dnsClassIN {
				continue
			}
			if q.QU || (peer != nil && peer.Port != 5353) {
				unicastPeer = true
			}
			switch q.Name {
			case ServiceType:
				sendLithe = true
			case airplayServiceType, apInst:
				if apInst != "" && len(apPkt) > 0 {
					sendAP = true
				}
			case raopServiceType, raopInst:
				if raopInst != "" && len(raopPkt) > 0 {
					sendRAOP = true
				}
			case "_services._dns-sd._udp.local.":
				sendLithe = true
				if len(apPkt) > 0 {
					sendAP = true
					sendRAOP = true
				}
			case s.hostTarget:
				if len(s.addrPkt) > 0 {
					sendAddr = true
				}
			}
		}
		sendPkt := func(pkt []byte) {
			if len(pkt) == 0 {
				return
			}
			if unicastPeer && peer != nil {
				_, _ = s.conn.WriteToUDP(pkt, peer)
			}
			_, _ = s.conn.WriteToUDP(pkt, mdnsMulticastAddr)
		}
		if sendLithe {
			sendPkt(s.lithePkt)
		}
		if sendAP {
			sendPkt(apPkt)
		}
		if sendRAOP {
			sendPkt(raopPkt)
		}
		if sendAddr && !sendLithe && !sendAP && !sendRAOP {
			sendPkt(s.addrPkt)
		}
	}
}
