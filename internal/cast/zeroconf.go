package cast

import (
	"errors"
	"fmt"
	"strings"
)

var (
	ErrInvalidDeviceName = errors.New("invalid google cast device name")
	ErrInvalidPort       = errors.New("invalid google cast discovery port")
)

// ZeroConfConfig holds Google Cast mDNS advertisement parameters.
type ZeroConfConfig struct {
	DeviceName string
	DeviceID   string
	Port       uint16
	Model      string
	Active     bool
}

// ZeroConfAdvertisement holds synthesized RFC 6763 DNS-SD metadata for Google Cast discovery.
type ZeroConfAdvertisement struct {
	ServiceName string            `json:"service_name"`
	Port        uint16            `json:"port"`
	TXT         map[string]string `json:"txt"`
}

// BuildZeroConfAdvertisement generates RFC 6763 DNS-SD metadata for _googlecast._tcp.local.
func BuildZeroConfAdvertisement(cfg ZeroConfConfig) (ZeroConfAdvertisement, error) {
	name := strings.TrimSpace(cfg.DeviceName)
	if name == "" || len(name) > 64 {
		return ZeroConfAdvertisement{}, ErrInvalidDeviceName
	}
	if cfg.Port == 0 {
		cfg.Port = 8009 // standard default Google Cast TLS port
	}
	if cfg.DeviceID == "" {
		cfg.DeviceID = "lithe-cast-speaker"
	}
	if cfg.Model == "" {
		cfg.Model = "Lithe Audio V2"
	}

	state := "0"
	if cfg.Active {
		state = "1"
	}

	serviceName := fmt.Sprintf("%s._googlecast._tcp.local.", cfg.DeviceID)

	return ZeroConfAdvertisement{
		ServiceName: serviceName,
		Port:        cfg.Port,
		TXT: map[string]string{
			"id": cfg.DeviceID,
			"fn": name,
			"md": cfg.Model,
			"ca": "4101", // Audio-only receiver with volume control
			"ic": "/setup/icon.png",
			"ve": "05",
			"st": state,
			"rs": "",
			"bs": "FA8D",
		},
	}, nil
}
