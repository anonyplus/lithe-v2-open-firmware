package cast

import (
	"testing"
)

func TestCastZeroConfAdvertisement(t *testing.T) {
	cfg := ZeroConfConfig{
		DeviceName: "Living Room Ceiling Pair",
		DeviceID:   "cast-device-uuid-1234",
		Port:       8009,
		Model:      "Lithe Audio V2",
		Active:     true,
	}

	ad, err := BuildZeroConfAdvertisement(cfg)
	if err != nil {
		t.Fatalf("BuildZeroConfAdvertisement failed: %v", err)
	}

	if ad.ServiceName != "cast-device-uuid-1234._googlecast._tcp.local." {
		t.Errorf("unexpected ServiceName: %s", ad.ServiceName)
	}
	if ad.Port != 8009 {
		t.Errorf("expected port 8009, got %d", ad.Port)
	}
	if ad.TXT["fn"] != "Living Room Ceiling Pair" {
		t.Errorf("expected fn 'Living Room Ceiling Pair', got %s", ad.TXT["fn"])
	}
	if ad.TXT["md"] != "Lithe Audio V2" {
		t.Errorf("expected md 'Lithe Audio V2', got %s", ad.TXT["md"])
	}
	if ad.TXT["ca"] != "4101" {
		t.Errorf("expected ca 4101, got %s", ad.TXT["ca"])
	}
	if ad.TXT["st"] != "1" {
		t.Errorf("expected st 1 for active session, got %s", ad.TXT["st"])
	}
	if ad.TXT["ve"] != "05" {
		t.Errorf("expected ve 05, got %s", ad.TXT["ve"])
	}

	// Invalid empty name should fail
	_, err = BuildZeroConfAdvertisement(ZeroConfConfig{DeviceName: ""})
	if err != ErrInvalidDeviceName {
		t.Errorf("expected ErrInvalidDeviceName, got %v", err)
	}
}
