package spotify

import (
	"testing"
)

func TestBuildZeroConfAdvertisement(t *testing.T) {
	cfg := ZeroConfConfig{
		DeviceName: "Living Room Speaker",
		DeviceID:   "lithe-speaker-1",
		Port:       38400,
		DeviceType: DeviceTypeSpeaker,
	}

	ad, err := BuildZeroConfAdvertisement(cfg)
	if err != nil {
		t.Fatalf("BuildZeroConfAdvertisement failed: %v", err)
	}

	if ad.ServiceName != "Living Room Speaker._spotify-connect._tcp.local." {
		t.Errorf("unexpected ServiceName: %s", ad.ServiceName)
	}

	if ad.Port != 38400 {
		t.Errorf("expected port 38400, got %d", ad.Port)
	}

	if ad.TXT["VERSION"] != "1.0" || ad.TXT["CPath"] != "/" || ad.TXT["Stack"] != "SP" {
		t.Errorf("invalid Spotify Connect TXT record: %+v", ad.TXT)
	}

	if ad.TXT["brand"] != "Lithe Audio" || ad.TXT["devicetype"] != "Speaker" {
		t.Errorf("invalid brand or devicetype: %+v", ad.TXT)
	}

	// Empty device name should fail
	if _, err := BuildZeroConfAdvertisement(ZeroConfConfig{DeviceName: ""}); err != ErrInvalidDeviceName {
		t.Errorf("expected ErrInvalidDeviceName on empty name, got %v", err)
	}
}
