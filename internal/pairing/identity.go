// Package pairing is the control-plane access layer for the replacement
// speaker platform. It has two independent halves:
//
//   - Identity: a self-signed device certificate for the local HTTPS surface.
//   - Manager: short-lived PIN challenges and hashed, expiring, revocable
//     bearer tokens.
//
// Nothing here listens, dials, prints or persists anything. A server is expected
// to own the listener, the certificate storage and the user-visible PIN. The
// package deliberately keeps tokens hashed in memory and never returns a stored
// secret again, so a snapshot cannot be replayed as a credential.
//
// This is the platform's own pairing protocol, not Apple AirPlay pairing. AirPlay
// authentication stays with the receiver. See docs/PAIRING-AND-TLS.md.
package pairing

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"regexp"
	"time"
)

var (
	ErrConfig = errors.New("invalid pairing configuration")
	ErrDevice = errors.New("invalid device identifier")
)

// devicePattern is deliberately narrower than a hostname: the identifier also
// becomes the certificate DNS name and the proof transcript field.
var devicePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{2,31}$`)

const certificateLifetime = 365 * 24 * time.Hour

// Identity is a generated P-256 key and matching self-signed certificate.
// Certificates are trust-on-first-use: the fingerprint is the anchor, and no
// private key, seed or certificate is stored in this repository.
type Identity struct {
	deviceID    string
	certificate tls.Certificate
	leaf        *x509.Certificate
	fingerprint string
}

// NewIdentity generates the device key and certificate. seed may be nil, in
// which case crypto/rand is used; callers pass a reader only for reproducibility.
func NewIdentity(deviceID string, seed io.Reader) (*Identity, error) {
	if !devicePattern.MatchString(deviceID) {
		return nil, ErrDevice
	}
	if seed == nil {
		seed = rand.Reader
	}
	now := time.Now().UTC()
	key, err := ecdsa.GenerateKey(elliptic.P256(), seed)
	if err != nil {
		return nil, err
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(seed, serialLimit)
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "lithe-" + deviceID, Organization: []string{"Lithe replacement platform"}},
		NotBefore:             now.Add(-5 * time.Minute).Truncate(time.Second),
		NotAfter:              now.Add(certificateLifetime).Truncate(time.Second),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		DNSNames:              []string{deviceID + ".local", "localhost"},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	der, err := x509.CreateCertificate(seed, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(der)
	return &Identity{
		deviceID:    deviceID,
		certificate: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf},
		leaf:        leaf,
		fingerprint: hex.EncodeToString(sum[:]),
	}, nil
}

// DeviceID is the validated identifier the certificate and proofs are bound to.
func (i *Identity) DeviceID() string { return i.deviceID }

// Fingerprint is the SHA-256 of the DER certificate, the value a client pins.
func (i *Identity) Fingerprint() string { return i.fingerprint }

// Leaf exposes a copy of the parsed certificate for inspection.
func (i *Identity) Leaf() *x509.Certificate { return i.leaf }

// ServerConfig returns a fresh TLS 1.3-only configuration. It is a copy so a
// caller cannot mutate the stored certificate or weaken the minimum version.
func (i *Identity) ServerConfig() *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{i.certificate},
		NextProtos:   []string{"h2", "http/1.1"},
	}
}

// Verify accepts the device certificate itself as the only root. It is a helper
// for tests and for a client that already pinned Fingerprint.
func (i *Identity) Verify(rawCerts [][]byte, _ [][]*x509.Certificate) error {
	roots := x509.NewCertPool()
	roots.AddCert(i.leaf)
	if len(rawCerts) != 1 {
		return fmt.Errorf("pairing: expected one presented certificate")
	}
	leaf, err := x509.ParseCertificate(rawCerts[0])
	if err != nil {
		return err
	}
	_, err = leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: i.deviceID + ".local", KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	return err
}
