// Package discovery implements the DNS-SD TXT discovery record contract and
// loopback endpoint verifier for the replacement speaker control plane.
//
// It does not open a multicast UDP socket or advertise on the LAN. Instead, it
// defines the canonical _lithe-speaker._tcp.local. TXT schema, enforces strict
// bounds and key uniqueness on parsed records, restricts discovered addresses
// to explicit loopback IPs in this prototype, and cross-verifies any discovered
// record against the live TLS 1.3 certificate and GET /v1/pairing descriptor
// before returning a fingerprint-pinned pairingclient.Client.
package discovery

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"

	"speakerplatform/internal/control"
	"speakerplatform/internal/httpapi"
	"speakerplatform/internal/pairing"
	"speakerplatform/internal/pairingclient"
)

const (
	// ServiceType is the DNS-SD service type reserved for the control plane.
	ServiceType   = "_lithe-speaker._tcp.local."
	RecordVersion = 1
	maxTXTEntries = 12
	maxTXTEntry   = 255
	maxTXTTotal   = 512
)

var (
	ErrRecord   = errors.New("invalid discovery TXT record")
	ErrEndpoint = errors.New("invalid or non-loopback discovery endpoint")
	ErrMismatch = errors.New("discovery record does not match live TLS device identity")
)

var (
	devicePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{2,31}$`)
	hex64Pattern  = regexp.MustCompile(`^[a-f0-9]{64}$`)
	schemaPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+$`)
)

// Record represents a validated _lithe-speaker._tcp.local. TXT payload.
type Record struct {
	Version           int    `json:"version"`
	DeviceID          string `json:"device_id"`
	Fingerprint       string `json:"fingerprint"`
	APIVersion        int    `json:"api_version"`
	SchemaVersion     string `json:"schema_version"`
	TLSMinimum        string `json:"tls_minimum"`
	ProofFormat       string `json:"proof_format"`
	Backend           string `json:"backend"`
	HardwareConnected bool   `json:"hardware_connected"`
}

// FromIdentity builds a canonical discovery Record for a simulated device
// identity.
func FromIdentity(identity *pairing.Identity) (Record, error) {
	if identity == nil {
		return Record{}, ErrRecord
	}
	rec := Record{
		Version:           RecordVersion,
		DeviceID:          identity.DeviceID(),
		Fingerprint:       strings.ToLower(identity.Fingerprint()),
		APIVersion:        control.APIVersion,
		SchemaVersion:     control.SchemaVersion,
		TLSMinimum:        "1.3",
		ProofFormat:       pairing.ProofFormat,
		Backend:           "simulated",
		HardwareConnected: false,
	}
	if err := rec.Validate(); err != nil {
		return Record{}, err
	}
	return rec, nil
}

// Validate checks all structural and prototype-safety invariants on r.
func (r Record) Validate() error {
	if r.Version != RecordVersion {
		return fmt.Errorf("%w: unsupported record version %d", ErrRecord, r.Version)
	}
	if !devicePattern.MatchString(r.DeviceID) {
		return fmt.Errorf("%w: invalid device id", ErrRecord)
	}
	if !hex64Pattern.MatchString(r.Fingerprint) {
		return fmt.Errorf("%w: invalid fingerprint", ErrRecord)
	}
	if r.APIVersion != control.APIVersion || !schemaPattern.MatchString(r.SchemaVersion) {
		return fmt.Errorf("%w: unsupported API or schema version", ErrRecord)
	}
	if r.TLSMinimum != "1.3" || r.ProofFormat != pairing.ProofFormat {
		return fmt.Errorf("%w: unsupported TLS or proof format", ErrRecord)
	}
	if r.Backend != "simulated" || r.HardwareConnected {
		return fmt.Errorf("%w: only simulated hardware_connected=false records are permitted", ErrRecord)
	}
	return nil
}

// FormatTXT serializes r into canonical DNS-SD TXT entries.
func (r Record) FormatTXT() ([]string, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	hw := "0"
	if r.HardwareConnected {
		hw = "1"
	}
	return []string{
		"v=" + strconv.Itoa(r.Version),
		"id=" + r.DeviceID,
		"fp=" + r.Fingerprint,
		"api=" + strconv.Itoa(r.APIVersion),
		"schema=" + r.SchemaVersion,
		"tls=" + r.TLSMinimum,
		"proto=" + r.ProofFormat,
		"backend=" + r.Backend,
		"hw=" + hw,
	}, nil
}

// ParseTXT decodes and validates a slice of DNS-SD TXT strings. Duplicate keys,
// unknown keys, missing fields, control characters and oversized payloads fail
// closed with ErrRecord.
func ParseTXT(entries []string) (Record, error) {
	if len(entries) == 0 || len(entries) > maxTXTEntries {
		return Record{}, fmt.Errorf("%w: entry count out of bounds", ErrRecord)
	}
	total := 0
	seen := make(map[string]string, len(entries))
	for _, entry := range entries {
		if len(entry) == 0 || len(entry) > maxTXTEntry {
			return Record{}, fmt.Errorf("%w: entry length out of bounds", ErrRecord)
		}
		total += len(entry)
		if total > maxTXTTotal {
			return Record{}, fmt.Errorf("%w: total TXT size exceeds %d bytes", ErrRecord, maxTXTTotal)
		}
		for i := 0; i < len(entry); i++ {
			if entry[i] < 0x20 || entry[i] > 0x7e {
				return Record{}, fmt.Errorf("%w: non-printable ASCII in TXT entry", ErrRecord)
			}
		}
		key, val, ok := strings.Cut(entry, "=")
		if !ok || key == "" || val == "" {
			return Record{}, fmt.Errorf("%w: malformed key=value entry", ErrRecord)
		}
		if _, dup := seen[key]; dup {
			return Record{}, fmt.Errorf("%w: duplicate TXT key %q", ErrRecord, key)
		}
		seen[key] = val
	}

	required := []string{"v", "id", "fp", "api", "schema", "tls", "proto", "backend", "hw"}
	if len(seen) != len(required) {
		return Record{}, fmt.Errorf("%w: unexpected or missing TXT keys", ErrRecord)
	}
	for _, k := range required {
		if _, ok := seen[k]; !ok {
			return Record{}, fmt.Errorf("%w: missing required TXT key %q", ErrRecord, k)
		}
	}

	ver, err := strconv.Atoi(seen["v"])
	if err != nil {
		return Record{}, fmt.Errorf("%w: invalid version", ErrRecord)
	}
	apiVer, err := strconv.Atoi(seen["api"])
	if err != nil {
		return Record{}, fmt.Errorf("%w: invalid api version", ErrRecord)
	}
	if seen["hw"] != "0" {
		return Record{}, fmt.Errorf("%w: hardware_connected must be 0 in this prototype", ErrRecord)
	}
	rec := Record{
		Version:           ver,
		DeviceID:          seen["id"],
		Fingerprint:       seen["fp"],
		APIVersion:        apiVer,
		SchemaVersion:     seen["schema"],
		TLSMinimum:        seen["tls"],
		ProofFormat:       seen["proto"],
		Backend:           seen["backend"],
		HardwareConnected: false,
	}
	if err := rec.Validate(); err != nil {
		return Record{}, err
	}
	return rec, nil
}

// ValidateLoopbackEndpoint verifies that host is an explicit loopback IP and
// port is non-zero, returning the canonical https://<host>:<port> base URL.
func ValidateLoopbackEndpoint(host string, port uint16) (string, error) {
	if port == 0 {
		return "", fmt.Errorf("%w: port must be non-zero", ErrEndpoint)
	}
	addr := net.JoinHostPort(host, strconv.Itoa(int(port)))
	if err := httpapi.ValidateListen(addr); err != nil {
		return "", fmt.Errorf("%w: %v", ErrEndpoint, err)
	}
	return "https://" + addr, nil
}

// VerifyAgainstDescriptor confirms that a parsed discovery Record matches the
// live TLS-verified Descriptor from GET /v1/pairing.
func VerifyAgainstDescriptor(rec Record, desc pairingclient.Descriptor) error {
	if err := rec.Validate(); err != nil {
		return err
	}
	if rec.DeviceID != desc.Device {
		return fmt.Errorf("%w: device id %q != %q", ErrMismatch, rec.DeviceID, desc.Device)
	}
	if len(rec.Fingerprint) != len(desc.Fingerprint) ||
		subtle.ConstantTimeCompare([]byte(rec.Fingerprint), []byte(strings.ToLower(desc.Fingerprint))) != 1 {
		return fmt.Errorf("%w: fingerprint mismatch between TXT record and TLS certificate", ErrMismatch)
	}
	if desc.TLSMinimum != rec.TLSMinimum || desc.ProofFormat != rec.ProofFormat {
		return fmt.Errorf("%w: protocol parameters disagree with descriptor", ErrMismatch)
	}
	return nil
}

// ProbeAndVerify parses txt, validates the loopback host/port, probes the live
// TLS 1.3 endpoint, verifies that the certificate and descriptor match the TXT
// record, and returns a fingerprint-pinned pairingclient.Client.
func ProbeAndVerify(ctx context.Context, host string, port uint16, txt []string, dial pairingclient.DialFunc) (*pairingclient.Client, pairingclient.Descriptor, error) {
	rec, err := ParseTXT(txt)
	if err != nil {
		return nil, pairingclient.Descriptor{}, err
	}
	baseURL, err := ValidateLoopbackEndpoint(host, port)
	if err != nil {
		return nil, pairingclient.Descriptor{}, err
	}
	desc, err := pairingclient.ProbeDescriptor(ctx, baseURL, rec.DeviceID, pairingclient.WithProbeDialer(dial))
	if err != nil {
		return nil, pairingclient.Descriptor{}, err
	}
	if err := VerifyAgainstDescriptor(rec, desc); err != nil {
		return nil, pairingclient.Descriptor{}, err
	}
	client, err := pairingclient.New(pairingclient.Config{
		BaseURL:     baseURL,
		DeviceID:    rec.DeviceID,
		Fingerprint: rec.Fingerprint,
		DialContext: dial,
	})
	if err != nil {
		return nil, pairingclient.Descriptor{}, err
	}
	return client, desc, nil
}
