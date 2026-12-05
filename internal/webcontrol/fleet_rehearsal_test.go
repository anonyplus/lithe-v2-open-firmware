package webcontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"speakerplatform/internal/control"
	"speakerplatform/internal/discovery"
	"speakerplatform/internal/pairing"
	"speakerplatform/internal/pairingapi"
	"speakerplatform/internal/pairingclient"
)

type fleetNode struct {
	deviceID string
	name     string
	bridge   *control.SimulatedBridge
	udpAddr  string
	roomCfg  RoomConfig
}

func TestNineRoomFleetDiscoveryFaultIsolationAndRecovery(t *testing.T) {
	roomSpecs := []struct {
		id   string
		name string
	}{
		{"living-room-1", "Living Room"},
		{"kitchen-2", "Kitchen"},
		{"dining-3", "Dining Room"},
		{"master-bed-4", "Master Bedroom"},
		{"master-bath-5", "Master Bathroom"},
		{"study-6", "Study"},
		{"guest-bed-7", "Guest Bedroom"},
		{"patio-8", "Patio"},
		{"hallway-9", "Hallway"},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	nodes := make([]*fleetNode, 0, len(roomSpecs))
	rooms := make([]RoomConfig, 0, len(roomSpecs))
	allIDs := make([]string, 0, len(roomSpecs))

	for i, spec := range roomSpecs {
		bridge := &control.SimulatedBridge{Outer: true, Delay: 2 * time.Millisecond}
		engine, err := control.NewWithOptions(bridge, control.Options{QueueDepth: 8, SimulateSources: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(engine.Close)

		identity, err := pairing.NewIdentity(spec.id, nil)
		if err != nil {
			t.Fatal(err)
		}
		manager, err := pairing.New(pairing.Config{DeviceID: spec.id})
		if err != nil {
			t.Fatal(err)
		}
		pin, err := manager.RotatePIN()
		if err != nil {
			t.Fatal(err)
		}
		apiSrv, err := pairingapi.New(engine, identity, manager)
		if err != nil {
			t.Fatal(err)
		}
		pl := newPipeListener()
		go func() { _ = apiSrv.Serve(pl) }()
		t.Cleanup(func() {
			_ = pl.Close()
			_ = apiSrv.Shutdown(context.Background())
		})

		rec, err := discovery.FromIdentity(identity)
		if err != nil {
			t.Fatal(err)
		}
		responder, err := discovery.NewResponder(discovery.Advertisement{
			Record: rec,
			Host:   "127.0.0.1",
			Port:   9443,
		})
		if err != nil {
			t.Fatal(err)
		}
		udpSrv, err := responder.ListenLoopback("127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = udpSrv.Close() })
		go func() { _ = udpSrv.Serve(ctx) }()

		// 1. Discover and verify each room over loopback UDP DNS-SD + TLS 1.3
		probeClient, adv, desc, err := discovery.DiscoverAndVerifyUDP(ctx, udpSrv.Addr().String(), uint16(0x5100+i), pl.DialContext)
		if err != nil {
			t.Fatalf("discover room %s failed: %v", spec.id, err)
		}
		probeClient.CloseIdleConnections()
		if adv.Record.DeviceID != spec.id || desc.Fingerprint != identity.Fingerprint() || !desc.PINSet {
			t.Fatalf("unexpected discovery descriptor for %s: adv=%+v desc=%+v", spec.id, adv, desc)
		}

		// 2. Pair a pinned TLS 1.3 client for the web gateway
		unauthedClient, err := pairingclient.New(pairingclient.Config{
			BaseURL:     "https://127.0.0.1:9443",
			DeviceID:    spec.id,
			Fingerprint: desc.Fingerprint,
			DialContext: pl.DialContext,
		})
		if err != nil {
			t.Fatal(err)
		}
		cred, err := unauthedClient.Pair(ctx, pin, fmt.Sprintf("Fleet Gateway %d", i+1))
		unauthedClient.CloseIdleConnections()
		if err != nil {
			t.Fatalf("pair room %s: %v", spec.id, err)
		}

		authedClient, err := pairingclient.New(pairingclient.Config{
			BaseURL:     "https://127.0.0.1:9443",
			DeviceID:    spec.id,
			Fingerprint: cred.Fingerprint,
			Token:       cred.Token,
			DialContext: pl.DialContext,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(authedClient.CloseIdleConnections)

		rc := RoomConfig{
			DeviceID: spec.id,
			Name:     spec.name,
			Client:   authedClient,
		}
		nodes = append(nodes, &fleetNode{
			deviceID: spec.id,
			name:     spec.name,
			bridge:   bridge,
			udpAddr:  udpSrv.Addr().String(),
			roomCfg:  rc,
		})
		rooms = append(rooms, rc)
		allIDs = append(allIDs, spec.id)
	}

	gw, err := New(Config{Rooms: rooms})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	// 3. Inject faults on 2 rooms:
	//    - patio-8 (index 7): CorruptCRC = true (corrupts CRC-16/XMODEM on Mailbox 112 reply)
	//    - hallway-9 (index 8): OmitReply = true (simulates silent MCU / UART readback timeout)
	nodes[7].bridge.CorruptCRC = true
	nodes[8].bridge.OmitReply = true

	postGroup := func(path string, payload any) *http.Response {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, ts.URL+path, bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", gw.CSRFToken())
		req.Header.Set("Origin", ts.URL)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	resp := postGroup("/api/group/set", map[string]any{
		"id_prefix":  "fleet-bass-fault",
		"devices":    allIDs,
		"field":      "bass",
		"value":      -2,
		"timeout_ms": 80,
		"wait":       true,
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for 9-room group set with isolated faults, got %d", resp.StatusCode)
	}
	var setOut GroupSetResponse
	if err := json.NewDecoder(resp.Body).Decode(&setOut); err != nil {
		t.Fatal(err)
	}
	if len(setOut.Results) != 9 {
		t.Fatalf("expected 9 room results, got %d", len(setOut.Results))
	}

	for i, r := range setOut.Results {
		bass := r.State.Settings["bass"]
		if i < 7 {
			// Healthy outer-bridge rooms observe the readback (-2) with simulated_legacy_field_observation
			if r.Command.Status != "outcome_unknown" || bass.Reported != float64(-2) ||
				bass.Provenance != "simulated_legacy_field_observation" || bass.Fresh {
				t.Fatalf("healthy room %s failed unexpectedly: %+v", r.DeviceID, r)
			}
		} else {
			// Fault-injected rooms (patio-8 CRC error, hallway-9 omitted reply) reject readback
			// (Reported stays 0, Provenance stays simulated_initial_state) without blocking the 7 healthy rooms
			if r.Command.Status != "outcome_unknown" || bass.Reported != float64(0) ||
				bass.Provenance != "simulated_initial_state" || bass.Fresh {
				t.Fatalf("faulted room %s did not reject readback as expected: %+v", r.DeviceID, r)
			}
		}
	}

	// 4. Clear faults on patio-8 and hallway-9 and verify readback recovery
	nodes[7].bridge.CorruptCRC = false
	nodes[8].bridge.OmitReply = false

	recoverResp := postGroup("/api/group/set", map[string]any{
		"id_prefix":  "fleet-bass-recover",
		"devices":    []string{"patio-8", "hallway-9"},
		"field":      "bass",
		"value":      -2,
		"timeout_ms": 500,
		"wait":       true,
	})
	defer recoverResp.Body.Close()
	var recoverOut GroupSetResponse
	if err := json.NewDecoder(recoverResp.Body).Decode(&recoverOut); err != nil {
		t.Fatal(err)
	}
	for _, r := range recoverOut.Results {
		bass := r.State.Settings["bass"]
		if r.Command.Status != "outcome_unknown" || bass.Reported != float64(-2) ||
			bass.Provenance != "simulated_legacy_field_observation" {
			t.Fatalf("recovered room %s did not restore readback: %+v", r.DeviceID, r)
		}
	}

	// 5. Reconcile all 9 rooms via POST /api/group/source, start a 2-room AirPlay 2 group
	//    (living-room-1, kitchen-2), dynamically join the remaining 7 rooms mid-session,
	//    hand kitchen-2 over to spotify without disrupting the other 8 rooms, and rejoin kitchen-2.
	recResp := postGroup("/api/group/source", map[string]any{
		"id_prefix": "fleet-src-rec",
		"devices":   allIDs,
		"operation": "reconcile",
		"wait":      true,
	})
	var recOut GroupSourceResponse
	if err := json.NewDecoder(recResp.Body).Decode(&recOut); err != nil {
		recResp.Body.Close()
		t.Fatal(err)
	}
	recResp.Body.Close()
	if len(recOut.Results) != 9 {
		t.Fatalf("expected 9 reconciled rooms, got %d", len(recOut.Results))
	}

	// Initial 2-room AirPlay 2 group
	initGroupResp := postGroup("/api/group/source", map[string]any{
		"id_prefix":  "fleet-ap-init",
		"devices":    allIDs[:2],
		"operation":  "select",
		"source":     "airplay",
		"session_id": "fleet-ap2-session",
		"wait":       true,
	})
	initGroupResp.Body.Close()

	// Dynamically join the remaining 7 rooms into the active AirPlay 2 session
	joinGroupResp := postGroup("/api/group/source", map[string]any{
		"id_prefix":  "fleet-ap-join",
		"devices":    allIDs[2:],
		"operation":  "select",
		"source":     "airplay",
		"session_id": "fleet-ap2-session",
		"wait":       true,
	})
	var joinOut GroupSourceResponse
	if err := json.NewDecoder(joinGroupResp.Body).Decode(&joinOut); err != nil {
		joinGroupResp.Body.Close()
		t.Fatal(err)
	}
	joinGroupResp.Body.Close()
	if len(joinOut.Results) != 7 {
		t.Fatalf("expected 7 joined rooms, got %d", len(joinOut.Results))
	}

	// Implicit takeover (without takeover: true) on kitchen-2 must fail closed and keep airplay
	implicitResp := postGroup("/api/rooms/kitchen-2/source", map[string]any{
		"id":         "kitchen-spotify-implicit",
		"operation":  "select",
		"source":     "spotify",
		"session_id": "kitchen-spot-1",
		"wait":       true,
	})
	var implicitOut SourceResponse
	if err := json.NewDecoder(implicitResp.Body).Decode(&implicitOut); err != nil {
		implicitResp.Body.Close()
		t.Fatal(err)
	}
	implicitResp.Body.Close()
	if implicitOut.SourceCommand.Status != "failed" || implicitOut.State.Source.Reported != "airplay" {
		t.Fatalf("expected implicit takeover to fail and preserve airplay, got %+v", implicitOut)
	}

	// Explicit takeover (takeover: true) hands kitchen-2 over to spotify while the other 8 rooms remain on airplay
	handoverResp := postGroup("/api/rooms/kitchen-2/source", map[string]any{
		"id":         "kitchen-spotify-explicit",
		"operation":  "select",
		"source":     "spotify",
		"session_id": "kitchen-spot-1",
		"takeover":   true,
		"wait":       true,
	})
	var handoverOut SourceResponse
	if err := json.NewDecoder(handoverResp.Body).Decode(&handoverOut); err != nil {
		handoverResp.Body.Close()
		t.Fatal(err)
	}
	handoverResp.Body.Close()
	if handoverOut.SourceCommand.Status != "confirmed" || handoverOut.State.Source.Reported != "spotify" {
		t.Fatalf("expected kitchen-2 on spotify after explicit handover, got %+v", handoverOut)
	}

	// Release kitchen-2 via POST /api/group/source (automatic active lease resolution)
	leaveResp := postGroup("/api/group/source", map[string]any{
		"id_prefix": "fleet-leave",
		"devices":   []string{"kitchen-2"},
		"operation": "release",
		"wait":      true,
	})
	var leaveOut GroupSourceResponse
	if err := json.NewDecoder(leaveResp.Body).Decode(&leaveOut); err != nil {
		leaveResp.Body.Close()
		t.Fatal(err)
	}
	leaveResp.Body.Close()
	if len(leaveOut.Results) != 1 || leaveOut.Results[0].State.Source.Reported != "none" {
		t.Fatalf("expected kitchen-2 idle (none) after group release, got %+v", leaveOut)
	}

	// Rejoin kitchen-2 back to the AirPlay 2 group
	rejoinResp := postGroup("/api/group/source", map[string]any{
		"id_prefix":  "fleet-ap-rejoin",
		"devices":    []string{"kitchen-2"},
		"operation":  "select",
		"source":     "airplay",
		"session_id": "fleet-ap2-session",
		"wait":       true,
	})
	rejoinResp.Body.Close()

	// 6. Query GET /api/rooms and verify all 9 rooms have bass == -2 and active source == airplay
	stateResp, err := ts.Client().Get(ts.URL + "/api/rooms")
	if err != nil {
		t.Fatal(err)
	}
	defer stateResp.Body.Close()
	var fleetState RoomsResponse
	if err := json.NewDecoder(stateResp.Body).Decode(&fleetState); err != nil {
		t.Fatal(err)
	}
	if len(fleetState.Rooms) != 9 || fleetState.Backend != "simulated" || fleetState.HardwareConnected {
		t.Fatalf("unexpected 9-room fleet state header: %+v", fleetState)
	}
	for _, room := range fleetState.Rooms {
		bass := room.State.Settings["bass"]
		if bass.Reported != float64(-2) || bass.Fresh || bass.Provenance != "simulated_legacy_field_observation" {
			t.Fatalf("room %s unexpected bass setting: %+v", room.DeviceID, bass)
		}
		if room.State.Source.Reported != "airplay" {
			t.Fatalf("room %s unexpected active source: %+v", room.DeviceID, room.State.Source)
		}
	}
}
