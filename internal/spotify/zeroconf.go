package spotify

import (
	"errors"
	"fmt"
	"strings"
)

var (
	ErrInvalidDeviceName = errors.New("invalid spotify connect device name")
	ErrInvalidPort       = errors.New("invalid spotify connect discovery port")
)

// DeviceType defines Spotify device classification.
type DeviceType string

const (
	DeviceTypeSpeaker     DeviceType = "Speaker"
	DeviceTypeAudioDongle DeviceType = "AudioDongle"
	DeviceTypeAVR         DeviceType = "AVR"
)

// ZeroConfConfig holds Spotify Connect mDNS advertisement parameters.
type ZeroConfConfig struct {
	DeviceName string
	DeviceID   string
	Port       uint16
	DeviceType DeviceType
}

// ZeroConfAdvertisement holds the synthesized DNS-SD metadata for Spotify Connect discovery.
type ZeroConfAdvertisement struct {
	ServiceName string            `json:"service_name"`
	Port        uint16            `json:"port"`
	TXT         map[string]string `json:"txt"`
}

// BuildZeroConfAdvertisement generates the RFC 6763 DNS-SD metadata for _spotify-connect._tcp.local.
func BuildZeroConfAdvertisement(cfg ZeroConfConfig) (ZeroConfAdvertisement, error) {
	name := strings.TrimSpace(cfg.DeviceName)
	if name == "" || len(name) > 64 {
		return ZeroConfAdvertisement{}, ErrInvalidDeviceName
	}
	if cfg.Port == 0 {
		cfg.Port = 38400 // standard default librespot discovery port
	}
	if cfg.DeviceType == "" {
		cfg.DeviceType = DeviceTypeSpeaker
	}
	if cfg.DeviceID == "" {
		cfg.DeviceID = "lithe-speaker-dev"
	}

	serviceName := fmt.Sprintf("%s._spotify-connect._tcp.local.", name)

	return ZeroConfAdvertisement{
		ServiceName: serviceName,
		Port:        cfg.Port,
		TXT: map[string]string{
			"VERSION":    "1.0",
			"CPath":      "/",
			"Stack":      "SP",
			"brand":      "Lithe Audio",
			"model":      "Wi-Fi V2",
			"devicetype": string(cfg.DeviceType),
		},
	}, nil
}
