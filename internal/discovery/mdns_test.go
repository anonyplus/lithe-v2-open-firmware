package discovery

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	"speakerplatform/internal/control"
	"speakerplatform/internal/pairing"
	"speakerplatform/internal/pairingapi"
	"speakerplatform/internal/pairingclient"
)

func TestMDNSPacketRoundTripAndCompressionPointerSafety(t *testing.T) {
	id, err := pairing.NewIdentity("kitchen-a1", nil)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := FromIdentity(id)
	if err != nil {
		t.Fatal(err)
	}

	for _, host := range []string{"127.0.0.1", "::1"} {
		adv := Advertisement{
			Record: rec,
			Host:   host,
			Port:   9443,
			TTL:    120,
		}
		pkt, err := EncodeAdvertisement(0x1234, adv)
		if err != nil {
			t.Fatalf("EncodeAdvertisement(%s): %v", host, err)
		}
		decoded, err := DecodeAdvertisement(pkt)
		if err != nil {
			t.Fatalf("DecodeAdvertisement(%s): %v", host, err)
		}
		if decoded != adv {
			t.Fatalf("decoded %+v != %+v", decoded, adv)
		}
	}

	// Verify query round-trip
	q, err := EncodePTRQuery(0x4242)
	if err != nil {
		t.Fatal(err)
	}
	qid, matched, err := DecodePTRQuery(q)
	if err != nil || !matched || qid != 0x4242 {
		t.Fatalf("DecodePTRQuery: id=0x%x matched=%v err=%v", qid, matched, err)
	}

	// Craft a query with a self-referencing compression pointer loop at offset 12 (0xC0, 0x0C)
	loopPkt := make([]byte, 18)
	binary.BigEndian.PutUint16(loopPkt[0:2], 1)
	binary.BigEndian.PutUint16(loopPkt[4:6], 1) // QDCOUNT = 1
	loopPkt[12] = 0xC0
	loopPkt[13] = 0x0C
	if _, _, err := DecodePTRQuery(loopPkt); !errors.Is(err, ErrRecord) {
		t.Fatalf("expected ErrRecord for compression pointer loop, got %v", err)
	}

	// Craft an advertisement with a non-loopback A record IP (192.168.1.50)
	validAdv := Advertisement{Record: rec, Host: "127.0.0.1", Port: 9443, TTL: 120}
	tampered, err := EncodeAdvertisement(1, validAdv)
	if err != nil {
		t.Fatal(err)
	}
	// Last 4 bytes of IPv4 Advertisement are the A record RDATA
	copy(tampered[len(tampered)-4:], []byte{192, 168, 1, 50})
	if _, err := DecodeAdvertisement(tampered); !errors.Is(err, ErrEndpoint) {
		t.Fatalf("expected ErrEndpoint for non-loopback A record, got %v", err)
	}
}

func TestResponderAndDiscoverAndVerifyEndToEnd(t *testing.T) {
	engine, err := control.NewWithOptions(
		&control.SimulatedBridge{Outer: true, Delay: time.Millisecond},
		control.Options{QueueDepth: 4, SimulateSources: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()

	identity, err := pairing.NewIdentity("study-b2", nil)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := pairing.New(pairing.Config{DeviceID: "study-b2"})
	if err != nil {
		t.Fatal(err)
	}
	pin, err := manager.RotatePIN()
	if err != nil {
		t.Fatal(err)
	}
	srv, err := pairingapi.New(engine, identity, manager)
	if err != nil {
		t.Fatal(err)
	}

	var ln net.Listener
	var dial pairingclient.DialFunc
	if canDialLoopback() {
		ln, err = srv.Listen("127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
	} else {
		pl := newPipeListener("127.0.0.1:49445")
		ln = pl
		dial = pl.DialContext
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = ln.Close()
		if err := <-done; err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			t.Errorf("serve: %v", err)
		}
	}()

	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	portNum, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		t.Fatal(err)
	}

	rec, err := FromIdentity(identity)
	if err != nil {
		t.Fatal(err)
	}
	responder, err := NewResponder(Advertisement{
		Record: rec,
		Host:   host,
		Port:   uint16(portNum),
		TTL:    120,
	})
	if err != nil {
		t.Fatalf("NewResponder: %v", err)
	}

	clientSide, serverSide := net.Pipe()
	defer clientSide.Close()
	defer serverSide.Close()

	go func() {
		qbuf := make([]byte, maxDNSPacket)
		n, err := serverSide.Read(qbuf)
		if err != nil {
			return
		}
		resp, matched, err := responder.HandleQuery(qbuf[:n])
		if err != nil || !matched {
			return
		}
		_, _ = serverSide.Write(resp)
	}()

	ctx := context.Background()
	client, adv, desc, err := DiscoverAndVerify(ctx, clientSide, 0x0077, dial)
	if err != nil {
		t.Fatalf("DiscoverAndVerify: %v", err)
	}
	defer client.CloseIdleConnections()
	if adv.Record.DeviceID != "study-b2" || desc.Fingerprint != identity.Fingerprint() {
		t.Fatalf("unexpected discovered identity: adv=%+v desc=%+v", adv, desc)
	}

	if _, err := client.Pair(ctx, pin, "mDNS Discovered Client"); err != nil {
		t.Fatalf("Pair: %v", err)
	}
	if _, err := client.SubmitCommand(ctx, "mdns-bass-1", "bass", -2, 1000); err != nil {
		t.Fatalf("SubmitCommand: %v", err)
	}
	cmd, err := client.WaitCommand(ctx, "mdns-bass-1", 10*time.Millisecond)
	if err != nil || cmd.Status != "outcome_unknown" {
		t.Fatalf("unexpected command status after outer bridge rehearsal: %+v (%v)", cmd, err)
	}
}

func FuzzDecodeAdvertisement(f *testing.F) {
	id, err := pairing.NewIdentity("kitchen-a1", nil)
	if err == nil {
		if rec, err := FromIdentity(id); err == nil {
			if pkt, err := EncodeAdvertisement(1, Advertisement{Record: rec, Host: "127.0.0.1", Port: 9443, TTL: 120}); err == nil {
				f.Add(pkt)
			}
		}
	}
	f.Add([]byte{0, 1, 0x84, 0, 0, 0, 0, 1, 0, 0, 0, 3})
	f.Fuzz(func(t *testing.T, data []byte) {
		adv, err := DecodeAdvertisement(data)
		if err == nil {
			if err := adv.Validate(); err != nil {
				t.Fatalf("decoded advertisement failed Validate: %v", err)
			}
			reencoded, err := EncodeAdvertisement(1, adv)
			if err != nil {
				t.Fatalf("EncodeAdvertisement failed on valid decoded advertisement: %v", err)
			}
			roundtrip, err := DecodeAdvertisement(reencoded)
			if err != nil || roundtrip != adv {
				t.Fatalf("roundtrip mismatch: %+v vs %+v (%v)", roundtrip, adv, err)
			}
		}
	})
}
