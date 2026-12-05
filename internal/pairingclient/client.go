// Package pairingclient implements the fingerprint-pinned TLS 1.3 management
// and pairing client for the replacement speaker control plane.
//
// It is the client counterpart to internal/pairing and internal/pairingapi:
//   - ProbeDescriptor inspects GET /v1/pairing over TLS 1.3 for an expected
//     device identifier, verifying the presented self-signed certificate for
//     <device>.local and returning the SHA-256 certificate fingerprint for
//     trust-on-first-use pinning.
//   - New constructs a Client bound to one explicit loopback HTTPS endpoint,
//     one device identifier and one pinned 64-hex SHA-256 certificate
//     fingerprint. Any certificate mismatch is rejected during the TLS
//     handshake before an HTTP request or bearer token is transmitted.
//   - Pair executes the begin/complete HMAC-SHA256 PIN challenge flow using
//     pairing.Proof and returns a ClientCredential suitable for atomic local
//     storage via CredentialStore.
//   - Authenticated methods cover /v1/pairing/status, token revocation,
//     /v1/capabilities, /v1/state, /v1/commands, /v1/source-commands and the
//     bounded /v1/events Server-Sent Events stream.
//
// Like the server prototype, this package dials only explicit loopback IPs over
// TLS 1.3 and never falls back to plaintext HTTP.
package pairingclient

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"speakerplatform/internal/control"
	"speakerplatform/internal/httpapi"
	"speakerplatform/internal/legacy"
	"speakerplatform/internal/pairing"
	"speakerplatform/internal/source"
)

var (
	ErrConfig            = errors.New("invalid pairing client configuration")
	ErrIdentityMismatch  = errors.New("server certificate or descriptor does not match pinned device identity")
	ErrUnauthorized      = errors.New("bearer token missing, unknown, revoked or expired")
	ErrProofRejected     = errors.New("pairing proof rejected")
	ErrChallenge         = errors.New("unknown, used or expired pairing challenge")
	ErrNoPIN             = errors.New("no pairing PIN is active on the device")
	ErrNotFound          = errors.New("requested resource or command id not found")
	ErrConflict          = errors.New("request id already used for a different command")
	ErrBusy              = errors.New("server queue or session capacity exhausted")
	ErrSourceUnavailable = errors.New("source control is unavailable on the device")
	ErrProtocol          = errors.New("unexpected control-plane response")
)

const (
	defaultTimeout = 5 * time.Second
	minTimeout     = 100 * time.Millisecond
	maxTimeout     = 30 * time.Second
	maxResponse    = 64 << 10
	maxSSELine     = 64 << 10
)

var (
	devicePattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{2,31}$`)
	pinPattern        = regexp.MustCompile(`^[0-9]{8}$`)
	hex16Pattern      = regexp.MustCompile(`^[a-f0-9]{16}$`)
	hex64Pattern      = regexp.MustCompile(`^[a-f0-9]{64}$`)
	namePattern       = regexp.MustCompile(`^[A-Za-z0-9 ._-]{1,32}$`)
	idPattern         = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	assetTokenPattern = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)
)

// CooldownError is returned when the server answers 429 Too Many Requests.
type CooldownError struct {
	Message    string
	RetryAfter time.Duration
}

func (e *CooldownError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("%s (retry after %s)", e.Message, e.RetryAfter)
	}
	return e.Message
}

func (e *CooldownError) Is(target error) bool {
	return target == pairing.ErrCooldown || target == ErrBusy
}

// Descriptor is the public pre-authentication summary from GET /v1/pairing.
type Descriptor struct {
	Device           string `json:"device"`
	Fingerprint      string `json:"fingerprint"`
	TLSMinimum       string `json:"tls_minimum"`
	ProofFormat      string `json:"proof_format"`
	PINSet           bool   `json:"pin_set"`
	AdminPasswordSet bool   `json:"admin_password_set,omitempty"`
}

// DialFunc dials the underlying transport connection before TLS 1.3 is negotiated.
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// ProbeOption configures optional transport hooks for ProbeDescriptor.
type ProbeOption func(*probeConfig)

type probeConfig struct {
	dial DialFunc
}

// WithProbeDialer overrides the underlying transport dialer for ProbeDescriptor
// (used by isolated in-memory pipe tests when OS socket creation is restricted).
func WithProbeDialer(dial DialFunc) ProbeOption {
	return func(c *probeConfig) {
		c.dial = dial
	}
}

// Config configures a fingerprint-pinned management client.
type Config struct {
	BaseURL     string
	DeviceID    string
	Fingerprint string
	Token       string
	AdminToken  string
	Timeout     time.Duration
	AllowLAN    bool
	Random      io.Reader
	DialContext DialFunc
}

// Client is a concurrency-safe TLS 1.3 management client pinned to a single
// device certificate fingerprint.
type Client struct {
	baseURL     string
	deviceID    string
	fingerprint [32]byte
	fpHex       string
	random      io.Reader
	httpClient  *http.Client
	streamHTTP  *http.Client

	mu         sync.RWMutex
	token      string
	adminToken string
}

// ProbeDescriptor performs a trust-on-first-use inspection of baseURL for
// expectedDeviceID. It requires an explicit loopback HTTPS URL, TLS 1.3, a
// valid self-signed server certificate for <expectedDeviceID>.local, and a
// matching GET /v1/pairing JSON payload.
func ProbeDescriptor(ctx context.Context, baseURL, expectedDeviceID string, opts ...ProbeOption) (Descriptor, error) {
	parsed, err := validateBaseURL(baseURL, false)
	if err != nil {
		return Descriptor{}, err
	}
	if !devicePattern.MatchString(expectedDeviceID) {
		return Descriptor{}, fmt.Errorf("%w: invalid device id", ErrConfig)
	}
	var pcfg probeConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&pcfg)
		}
	}
	var observedFP string
	var fpMu sync.Mutex
	transport := &http.Transport{
		DialContext:       pcfg.dial,
		ForceAttemptHTTP2: true,
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS13,
			ServerName:         expectedDeviceID + ".local",
			InsecureSkipVerify: true, // Verified explicitly in VerifyConnection below.
			VerifyConnection: func(cs tls.ConnectionState) error {
				fp, err := verifyLeafCertificate(cs, expectedDeviceID, nil)
				if err != nil {
					return err
				}
				fpMu.Lock()
				observedFP = fp
				fpMu.Unlock()
				return nil
			},
		},
	}
	defer transport.CloseIdleConnections()
	httpClient := &http.Client{Timeout: defaultTimeout, Transport: transport}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed+"/v1/pairing", nil)
	if err != nil {
		return Descriptor{}, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return Descriptor{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Descriptor{}, decodeProblem(resp)
	}
	var desc Descriptor
	if err := decodeResponseJSON(resp.Body, &desc); err != nil {
		return Descriptor{}, err
	}
	fpMu.Lock()
	handshakeFP := observedFP
	fpMu.Unlock()
	if err := validateDescriptor(desc, expectedDeviceID, handshakeFP); err != nil {
		return Descriptor{}, err
	}
	return desc, nil
}

// New validates cfg and constructs a Client that pins cfg.Fingerprint during
// every TLS 1.3 handshake.
func New(cfg Config) (*Client, error) {
	parsedURL, err := validateBaseURL(cfg.BaseURL, cfg.AllowLAN)
	if err != nil {
		return nil, err
	}
	if !devicePattern.MatchString(cfg.DeviceID) {
		return nil, fmt.Errorf("%w: invalid device id", ErrConfig)
	}
	fpLower := strings.ToLower(cfg.Fingerprint)
	if !hex64Pattern.MatchString(fpLower) {
		return nil, fmt.Errorf("%w: fingerprint must be 64 hex characters", ErrConfig)
	}
	fpBytes, err := hex.DecodeString(fpLower)
	if err != nil || len(fpBytes) != sha256.Size {
		return nil, fmt.Errorf("%w: invalid fingerprint", ErrConfig)
	}
	var pinned [32]byte
	copy(pinned[:], fpBytes)

	token := strings.ToLower(cfg.Token)
	if token != "" && !hex64Pattern.MatchString(token) {
		return nil, fmt.Errorf("%w: bearer token must be 64 lowercase hex characters", ErrConfig)
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = defaultTimeout
	}
	if timeout < minTimeout || timeout > maxTimeout {
		return nil, fmt.Errorf("%w: timeout must be between %s and %s", ErrConfig, minTimeout, maxTimeout)
	}
	random := cfg.Random
	if random == nil {
		random = rand.Reader
	}

	makeTransport := func() *http.Transport {
		dial := cfg.DialContext
		if dial == nil {
			dial = (&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}).DialContext
		}
		return &http.Transport{
			DialContext:           dial,
			ForceAttemptHTTP2:     true,
			TLSHandshakeTimeout:   timeout,
			ResponseHeaderTimeout: timeout,
			TLSClientConfig: &tls.Config{
				MinVersion:         tls.VersionTLS13,
				ServerName:         cfg.DeviceID + ".local",
				InsecureSkipVerify: true, // Verified against pinned SHA-256 fingerprint in VerifyConnection.
				VerifyConnection: func(cs tls.ConnectionState) error {
					_, err := verifyLeafCertificate(cs, cfg.DeviceID, &pinned)
					return err
				},
			},
		}
	}

	return &Client{
		baseURL:     parsedURL,
		deviceID:    cfg.DeviceID,
		fingerprint: pinned,
		fpHex:       fpLower,
		random:      random,
		httpClient:  &http.Client{Timeout: timeout, Transport: makeTransport()},
		streamHTTP:  &http.Client{Transport: makeTransport()},
		token:       token,
		adminToken:  strings.ToLower(strings.TrimSpace(cfg.AdminToken)),
	}, nil
}

// SetAdminToken sets or clears the X-Admin-Token header sent on admin-gated calls.
func (c *Client) SetAdminToken(token string) {
	c.mu.Lock()
	c.adminToken = strings.ToLower(strings.TrimSpace(token))
	c.mu.Unlock()
}

// AdminToken returns the currently configured X-Admin-Token header value, if any.
func (c *Client) AdminToken() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.adminToken
}

// DeviceID returns the pinned device identifier.
func (c *Client) DeviceID() string { return c.deviceID }

// Fingerprint returns the pinned 64-character lowercase hex SHA-256 digest.
func (c *Client) Fingerprint() string { return c.fpHex }

// SetToken installs or clears the bearer token used for authenticated routes.
func (c *Client) SetToken(token string) error {
	token = strings.ToLower(token)
	if token != "" && !hex64Pattern.MatchString(token) {
		return fmt.Errorf("%w: bearer token must be 64 lowercase hex characters", ErrConfig)
	}
	c.mu.Lock()
	c.token = token
	c.mu.Unlock()
	return nil
}

// Token returns the currently configured bearer token, if any.
func (c *Client) Token() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.token
}

// CloseIdleConnections closes any idle connections held by the underlying HTTP
// transports.
func (c *Client) CloseIdleConnections() {
	c.httpClient.CloseIdleConnections()
	c.streamHTTP.CloseIdleConnections()
}

// Describe reads GET /v1/pairing and verifies that the response matches the
// client's pinned device ID, certificate fingerprint and protocol invariants.
func (c *Client) Describe(ctx context.Context) (Descriptor, error) {
	var desc Descriptor
	if err := c.doJSON(ctx, http.MethodGet, "/v1/pairing", nil, false, http.StatusOK, &desc); err != nil {
		return Descriptor{}, err
	}
	if err := validateDescriptor(desc, c.deviceID, c.fpHex); err != nil {
		return Descriptor{}, err
	}
	return desc, nil
}

// Pair runs the PIN challenge-response protocol against the pinned device,
// stores the resulting bearer token on the client, and returns the credential
// record for optional persistence via CredentialStore.
func (c *Client) Pair(ctx context.Context, pin, clientName string) (ClientCredential, error) {
	if !pinPattern.MatchString(pin) {
		return ClientCredential{}, fmt.Errorf("%w: PIN must be 8 digits", ErrConfig)
	}
	if !namePattern.MatchString(clientName) {
		return ClientCredential{}, fmt.Errorf("%w: client name must be 1-32 allowed characters", ErrConfig)
	}
	desc, err := c.Describe(ctx)
	if err != nil {
		return ClientCredential{}, err
	}
	if !desc.PINSet {
		return ClientCredential{}, ErrNoPIN
	}
	var nonceBytes [16]byte
	if _, err := io.ReadFull(c.random, nonceBytes[:]); err != nil {
		return ClientCredential{}, err
	}
	clientNonce := hex.EncodeToString(nonceBytes[:])

	var challenge pairing.Challenge
	if err := c.doJSON(ctx, http.MethodPost, "/v1/pairing/begin", nil, false, http.StatusCreated, &challenge); err != nil {
		return ClientCredential{}, err
	}
	proof, err := pairing.Proof(pin, c.deviceID, challenge.ID, challenge.ServerNonce, clientNonce)
	if err != nil {
		return ClientCredential{}, fmt.Errorf("%w: invalid challenge from server: %v", ErrProtocol, err)
	}
	completeReq := struct {
		SessionID   string `json:"session_id"`
		ClientNonce string `json:"client_nonce"`
		Proof       string `json:"proof"`
		Name        string `json:"name"`
	}{
		SessionID:   challenge.ID,
		ClientNonce: clientNonce,
		Proof:       proof,
		Name:        clientName,
	}
	var issued pairing.Token
	if err := c.doJSON(ctx, http.MethodPost, "/v1/pairing/complete", completeReq, false, http.StatusCreated, &issued); err != nil {
		return ClientCredential{}, err
	}
	if !hex64Pattern.MatchString(issued.Value) || !hex16Pattern.MatchString(issued.ID) || issued.Name != clientName {
		return ClientCredential{}, fmt.Errorf("%w: malformed token response", ErrProtocol)
	}
	c.mu.Lock()
	c.token = issued.Value
	c.mu.Unlock()
	return ClientCredential{
		Version:     credentialVersion,
		DeviceID:    c.deviceID,
		Fingerprint: c.fpHex,
		TokenID:     issued.ID,
		Token:       issued.Value,
		Name:        issued.Name,
		ExpiresAt:   issued.ExpiresAt.UTC(),
	}, nil
}

// PairingStatus reads GET /v1/pairing/status using the active bearer token.
func (c *Client) PairingStatus(ctx context.Context) (pairing.Snapshot, error) {
	var snap pairing.Snapshot
	if err := c.doJSON(ctx, http.MethodGet, "/v1/pairing/status", nil, true, http.StatusOK, &snap); err != nil {
		return pairing.Snapshot{}, err
	}
	return snap, nil
}

// RevokeToken deletes one token grant on the device by its 16-hex identifier.
func (c *Client) RevokeToken(ctx context.Context, tokenID string) error {
	tokenID = strings.ToLower(tokenID)
	if !hex16Pattern.MatchString(tokenID) {
		return fmt.Errorf("%w: token id must be 16 lowercase hex characters", ErrConfig)
	}
	return c.doJSON(ctx, http.MethodDelete, "/v1/pairing/tokens/"+tokenID, nil, true, http.StatusNoContent, nil)
}

// Capabilities describes the server's /v1/capabilities payload.
type Capabilities struct {
	APIVersion        int                      `json:"api_version"`
	SchemaVersion     string                   `json:"schema_version"`
	SchemaURL         string                   `json:"schema_url"`
	Backend           string                   `json:"backend"`
	HardwareConnected bool                     `json:"hardware_connected"`
	Fields            map[string]legacy.Field  `json:"fields"`
	RecoveryActions   []string                 `json:"recovery_actions"`
	EventTransport    string                   `json:"event_transport"`
	SourceControl     control.SourceCapability `json:"source_control"`
}

// Capabilities reads GET /v1/capabilities.
func (c *Client) Capabilities(ctx context.Context) (Capabilities, error) {
	var capOut Capabilities
	if err := c.doJSON(ctx, http.MethodGet, "/v1/capabilities", nil, true, http.StatusOK, &capOut); err != nil {
		return Capabilities{}, err
	}
	return capOut, nil
}

// HardwareAudioStatus reads GET /v1/hardware/audio.
func (c *Client) HardwareAudioStatus(ctx context.Context) (control.HardwareAudioState, error) {
	var out control.HardwareAudioState
	if err := c.doJSON(ctx, http.MethodGet, "/v1/hardware/audio", nil, true, http.StatusOK, &out); err != nil {
		return control.HardwareAudioState{}, err
	}
	return out, nil
}

// SetHardwareAudio submits POST /v1/hardware/audio.
func (c *Client) SetHardwareAudio(ctx context.Context, volume *int, muted *bool, src *string) (control.HardwareAudioState, error) {
	return c.UpdateHardwareAudio(ctx, control.HardwareAudioUpdate{
		Volume: volume,
		Muted:  muted,
		Source: src,
	})
}

// UpdateHardwareAudio submits POST /v1/hardware/audio with optional master, left/right channel, mute, or source fields.
func (c *Client) UpdateHardwareAudio(ctx context.Context, req control.HardwareAudioUpdate) (control.HardwareAudioState, error) {
	payload := map[string]any{}
	if req.Volume != nil {
		payload["volume"] = *req.Volume
	}
	if req.LeftVolume != nil {
		payload["left_volume"] = *req.LeftVolume
	}
	if req.RightVolume != nil {
		payload["right_volume"] = *req.RightVolume
	}
	if req.ChannelsLinked != nil {
		payload["channels_linked"] = *req.ChannelsLinked
	}
	if req.Muted != nil {
		payload["muted"] = *req.Muted
	}
	if req.Source != nil {
		payload["source"] = *req.Source
	}
	var out control.HardwareAudioState
	if err := c.doJSON(ctx, http.MethodPost, "/v1/hardware/audio", payload, true, http.StatusOK, &out); err != nil {
		return control.HardwareAudioState{}, err
	}
	return out, nil
}

// SetBluetoothPIN submits POST /v1/bluetooth/pin.
func (c *Client) SetBluetoothPIN(ctx context.Context, pin string) error {
	payload := map[string]string{"pin": pin}
	return c.doJSON(ctx, http.MethodPost, "/v1/bluetooth/pin", payload, true, http.StatusOK, nil)
}

// NetworkStatus describes GET /v1/network/status.
type NetworkStatus struct {
	Mode          string `json:"mode"`
	WlanIP        string `json:"wlan_ip"`
	APIP          string `json:"ap_ip"`
	SSID          string `json:"ssid"`
	MAC           string `json:"mac"`
	WPAConfigured bool   `json:"wpa_configured"`
	DeviceName    string `json:"device_name"`
}

// NetworkStatus reads GET /v1/network/status.
func (c *Client) NetworkStatus(ctx context.Context) (NetworkStatus, error) {
	var out NetworkStatus
	if err := c.doJSON(ctx, http.MethodGet, "/v1/network/status", nil, true, http.StatusOK, &out); err != nil {
		return NetworkStatus{}, err
	}
	return out, nil
}

// ConfigureWiFi submits POST /v1/network/wifi to provision station Wi-Fi and optional device name.
func (c *Client) ConfigureWiFi(ctx context.Context, ssid, psk, deviceName string) (map[string]string, error) {
	payload := map[string]string{
		"ssid":        ssid,
		"psk":         psk,
		"device_name": deviceName,
	}
	var out map[string]string
	if err := c.doJSON(ctx, http.MethodPost, "/v1/network/wifi", payload, true, http.StatusOK, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ResetWiFi submits POST /v1/network/reset to clear saved Wi-Fi credentials and enter Onboarding SoftAP.
func (c *Client) ResetWiFi(ctx context.Context) (map[string]string, error) {
	var out map[string]string
	if err := c.doJSON(ctx, http.MethodPost, "/v1/network/reset", map[string]bool{"confirm": true}, true, http.StatusOK, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// SoftwareReset submits POST /v1/system/software-reset to restore default audio/DSP software settings and restart services without rebooting or dropping Wi-Fi.
func (c *Client) SoftwareReset(ctx context.Context) (map[string]string, error) {
	var out map[string]string
	if err := c.doJSON(ctx, http.MethodPost, "/v1/system/software-reset", map[string]bool{"confirm": true}, true, http.StatusAccepted, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// Reboot submits POST /v1/system/reboot to perform a clean OS reboot of the speaker.
func (c *Client) Reboot(ctx context.Context) (map[string]string, error) {
	var out map[string]string
	if err := c.doJSON(ctx, http.MethodPost, "/v1/system/reboot", map[string]bool{"confirm": true}, true, http.StatusAccepted, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// AdminSession represents an unlocked Admin Mode response or Household Admin pair result.
type AdminSession struct {
	PasswordSet    bool      `json:"password_set"`
	AdminToken     string    `json:"admin_token"`
	ExpiresAt      time.Time `json:"expires_at"`
	SSHEnabled     bool      `json:"ssh_enabled,omitempty"`
	SSHRunning     bool      `json:"ssh_running,omitempty"`
	AdminUnlocked  bool      `json:"admin_unlocked"`
}

// AdminStatus reads GET /v1/admin/status.
func (c *Client) AdminStatus(ctx context.Context) (control.AdminStatus, error) {
	var st control.AdminStatus
	if err := c.doJSON(ctx, http.MethodGet, "/v1/admin/status", nil, true, http.StatusOK, &st); err != nil {
		return control.AdminStatus{}, err
	}
	return st, nil
}

// SetAdminPassword configures or rotates the Household Admin Password and optionally toggles SSH.
func (c *Client) SetAdminPassword(ctx context.Context, currentPassword, newPassword string, disableSSH *bool) (AdminSession, error) {
	payload := map[string]any{
		"current_password": currentPassword,
		"new_password":     newPassword,
	}
	if disableSSH != nil {
		payload["disable_ssh"] = *disableSSH
	}
	var out AdminSession
	if err := c.doJSON(ctx, http.MethodPost, "/v1/admin/password", payload, true, http.StatusOK, &out); err != nil {
		return AdminSession{}, err
	}
	if out.AdminToken != "" {
		c.SetAdminToken(out.AdminToken)
	}
	return out, nil
}

// UnlockAdmin unlocks Admin Mode for 24h using the speaker's Household Admin Password.
func (c *Client) UnlockAdmin(ctx context.Context, password string) (AdminSession, error) {
	var out AdminSession
	if err := c.doJSON(ctx, http.MethodPost, "/v1/admin/unlock", map[string]string{"password": password}, true, http.StatusOK, &out); err != nil {
		return AdminSession{}, err
	}
	if out.AdminToken != "" {
		c.SetAdminToken(out.AdminToken)
	}
	return out, nil
}

// LockAdmin revokes the active X-Admin-Token on the speaker.
func (c *Client) LockAdmin(ctx context.Context) error {
	if err := c.doJSON(ctx, http.MethodPost, "/v1/admin/lock", map[string]any{}, true, http.StatusOK, nil); err != nil {
		return err
	}
	c.SetAdminToken("")
	return nil
}

// SetSSHEnabled enables or disables on-device Dropbear SSH access (requires Admin Mode when password set).
func (c *Client) SetSSHEnabled(ctx context.Context, enabled bool) (control.AdminStatus, error) {
	var st control.AdminStatus
	if err := c.doJSON(ctx, http.MethodPost, "/v1/admin/ssh", map[string]bool{"enabled": enabled}, true, http.StatusOK, &st); err != nil {
		return control.AdminStatus{}, err
	}
	return st, nil
}

// AdminPair pairs a client directly using the speaker's Household Admin Password,
// storing both the issued bearer token and admin token on the Client.
func (c *Client) AdminPair(ctx context.Context, adminPassword, clientName string) (ClientCredential, AdminSession, error) {
	if !namePattern.MatchString(clientName) {
		return ClientCredential{}, AdminSession{}, fmt.Errorf("%w: client name must be 1-32 allowed characters", ErrConfig)
	}
	if adminPassword == "" {
		return ClientCredential{}, AdminSession{}, fmt.Errorf("%w: admin password is required", ErrConfig)
	}
	var res struct {
		Token        string    `json:"token"`
		ID           string    `json:"id"`
		Name         string    `json:"name"`
		ExpiresAt    time.Time `json:"expires_at"`
		AdminToken   string    `json:"admin_token"`
		AdminExpires time.Time `json:"admin_expires_at"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/v1/pairing/admin-pair", map[string]string{
		"password": adminPassword,
		"name":     clientName,
	}, false, http.StatusCreated, &res); err != nil {
		return ClientCredential{}, AdminSession{}, err
	}
	if !hex64Pattern.MatchString(res.Token) || !hex16Pattern.MatchString(res.ID) || res.Name != clientName {
		return ClientCredential{}, AdminSession{}, fmt.Errorf("%w: malformed admin-pair response", ErrProtocol)
	}
	c.mu.Lock()
	c.token = res.Token
	c.adminToken = strings.ToLower(strings.TrimSpace(res.AdminToken))
	c.mu.Unlock()
	cred := ClientCredential{
		Version:     credentialVersion,
		DeviceID:    c.deviceID,
		Fingerprint: c.fpHex,
		TokenID:     res.ID,
		Token:       res.Token,
		Name:        res.Name,
		ExpiresAt:   res.ExpiresAt.UTC(),
	}
	sess := AdminSession{
		PasswordSet:   true,
		AdminToken:    res.AdminToken,
		ExpiresAt:     res.AdminExpires.UTC(),
		AdminUnlocked: true,
	}
	return cred, sess, nil
}

// State reads GET /v1/state.
func (c *Client) State(ctx context.Context) (control.Snapshot, error) {
	var state control.Snapshot
	if err := c.doJSON(ctx, http.MethodGet, "/v1/state", nil, true, http.StatusOK, &state); err != nil {
		return control.Snapshot{}, err
	}
	return state, nil
}

// CommandResult wraps the POST /v1/commands response.
type CommandResult struct {
	Command  control.Command `json:"command"`
	Replayed bool            `json:"replayed"`
}

// SubmitCommand submits a setting command to POST /v1/commands. timeoutMS may
// be 0 to use the server's 1000 ms default.
func (c *Client) SubmitCommand(ctx context.Context, id, field string, value any, timeoutMS int) (CommandResult, error) {
	if !idPattern.MatchString(id) || strings.TrimSpace(field) == "" {
		return CommandResult{}, fmt.Errorf("%w: invalid command id or field", ErrConfig)
	}
	payload := map[string]any{
		"id":    id,
		"field": field,
		"value": value,
	}
	if timeoutMS != 0 {
		payload["timeout_ms"] = timeoutMS
	}
	var out CommandResult
	if err := c.doJSONAccept(ctx, http.MethodPost, "/v1/commands", payload, true, []int{http.StatusAccepted, http.StatusOK}, &out); err != nil {
		return CommandResult{}, err
	}
	return out, nil
}

// Command queries GET /v1/commands/{id}.
func (c *Client) Command(ctx context.Context, id string) (control.Command, error) {
	if !idPattern.MatchString(id) {
		return control.Command{}, fmt.Errorf("%w: invalid command id", ErrConfig)
	}
	var cmd control.Command
	if err := c.doJSON(ctx, http.MethodGet, "/v1/commands/"+id, nil, true, http.StatusOK, &cmd); err != nil {
		return control.Command{}, err
	}
	return cmd, nil
}

// WaitCommand polls GET /v1/commands/{id} until the command reaches a terminal
// status (confirmed, outcome_unknown, failed, expired_before_dispatch) or ctx
// expires. When pollInterval <= 0, 15 ms is used.
func (c *Client) WaitCommand(ctx context.Context, id string, pollInterval time.Duration) (control.Command, error) {
	if pollInterval <= 0 {
		pollInterval = 15 * time.Millisecond
	}
	for {
		cmd, err := c.Command(ctx, id)
		if err != nil {
			return control.Command{}, err
		}
		if cmd.Status != "accepted" && cmd.Status != "running" {
			return cmd, nil
		}
		timer := time.NewTimer(pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return cmd, ctx.Err()
		case <-timer.C:
		}
	}
}

// SourceCommandRequest is the wire request for POST /v1/source-commands.
type SourceCommandRequest struct {
	ID        string                  `json:"id"`
	Operation control.SourceOperation `json:"operation"`
	Source    source.Source           `json:"source,omitempty"`
	SessionID string                  `json:"session_id,omitempty"`
	Takeover  *bool                   `json:"takeover,omitempty"`
	Lease     *source.Ticket          `json:"lease,omitempty"`
	TimeoutMS int                     `json:"timeout_ms,omitempty"`
}

// SourceCommandResult wraps the POST /v1/source-commands response.
type SourceCommandResult struct {
	SourceCommand control.SourceCommand `json:"source_command"`
	Replayed      bool                  `json:"replayed"`
}

// SubmitSource submits a source lifecycle command to POST /v1/source-commands.
func (c *Client) SubmitSource(ctx context.Context, req SourceCommandRequest) (SourceCommandResult, error) {
	if !idPattern.MatchString(req.ID) {
		return SourceCommandResult{}, fmt.Errorf("%w: invalid source command id", ErrConfig)
	}
	var out SourceCommandResult
	if err := c.doJSONAccept(ctx, http.MethodPost, "/v1/source-commands", req, true, []int{http.StatusAccepted, http.StatusOK}, &out); err != nil {
		return SourceCommandResult{}, err
	}
	return out, nil
}

// SourceCommand queries GET /v1/source-commands/{id}.
func (c *Client) SourceCommand(ctx context.Context, id string) (control.SourceCommand, error) {
	if !idPattern.MatchString(id) {
		return control.SourceCommand{}, fmt.Errorf("%w: invalid source command id", ErrConfig)
	}
	var cmd control.SourceCommand
	if err := c.doJSON(ctx, http.MethodGet, "/v1/source-commands/"+id, nil, true, http.StatusOK, &cmd); err != nil {
		return control.SourceCommand{}, err
	}
	return cmd, nil
}

// WaitSourceCommand polls GET /v1/source-commands/{id} until the source command
// reaches a terminal status or ctx expires. When pollInterval <= 0, 15 ms is
// used.
func (c *Client) WaitSourceCommand(ctx context.Context, id string, pollInterval time.Duration) (control.SourceCommand, error) {
	if pollInterval <= 0 {
		pollInterval = 15 * time.Millisecond
	}
	for {
		cmd, err := c.SourceCommand(ctx, id)
		if err != nil {
			return control.SourceCommand{}, err
		}
		if cmd.Status != "accepted" && cmd.Status != "running" {
			return cmd, nil
		}
		timer := time.NewTimer(pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return cmd, ctx.Err()
		case <-timer.C:
		}
	}
}

// PutAnnouncementAsset registers the audio for one notification under an opaque
// token. A following announcement source select must name that token in its
// session id; the daemon then plays exactly these bytes.
func (c *Client) PutAnnouncementAsset(ctx context.Context, token string, wav []byte) error {
	token = strings.ToLower(strings.TrimSpace(token))
	if !assetTokenPattern.MatchString(token) {
		return fmt.Errorf("%w: announcement token must be 1-64 lowercase alphanumerics", ErrConfig)
	}
	if len(wav) == 0 || len(wav) > control.MaxAnnouncementAssetBytes {
		return fmt.Errorf("%w: announcement audio must be 1-%d bytes", ErrConfig, control.MaxAnnouncementAssetBytes)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.baseURL+"/v1/announcements/assets/"+token, bytes.NewReader(wav))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "audio/wav")
	if bearer := c.Token(); bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	} else {
		return ErrUnauthorized
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return decodeProblem(resp)
	}
	return nil
}

// StreamEvent is one decoded Server-Sent Event from GET /v1/events.
type StreamEvent struct {
	ID    string
	Type  string
	Event control.Event
}

// SubscribeEvents opens GET /v1/events and streams decoded events until ctx is
// cancelled or the server closes the stream.
func (c *Client) SubscribeEvents(ctx context.Context) (<-chan StreamEvent, <-chan error, error) {
	return c.subscribeEvents(ctx, 45*time.Second)
}

func (c *Client) subscribeEvents(ctx context.Context, idle time.Duration) (<-chan StreamEvent, <-chan error, error) {
	token := c.Token()
	if token == "" {
		return nil, nil, ErrUnauthorized
	}
	ctx, cancel := context.WithCancelCause(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/events", nil)
	if err != nil {
		cancel(nil)
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := c.streamHTTP.Do(req)
	if err != nil {
		cancel(nil)
		return nil, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		deadline := time.AfterFunc(c.httpClient.Timeout, func() { cancel(context.DeadlineExceeded) })
		defer deadline.Stop()
		defer cancel(nil)
		defer resp.Body.Close()
		return nil, nil, decodeProblem(resp)
	}
	mediaType, _, mediaErr := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mediaErr != nil || mediaType != "text/event-stream" {
		_ = resp.Body.Close()
		cancel(nil)
		return nil, nil, fmt.Errorf("%w: unexpected event stream Content-Type %q", ErrProtocol, resp.Header.Get("Content-Type"))
	}
	events := make(chan StreamEvent, 16)
	errs := make(chan error, 1)
	go func() {
		defer cancel(nil)
		defer close(events)
		defer close(errs)
		defer resp.Body.Close()
		if err := readActiveSSE(ctx, cancel, resp.Body, idle, events); err != nil && !errors.Is(err, context.Canceled) {
			errs <- err
		}
	}()
	return events, errs, nil
}

func readSSEStream(ctx context.Context, r io.Reader, out chan<- StreamEvent) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 4096), maxSSELine)
	var id, eventType string
	var dataLines []string

	flush := func() error {
		if len(dataLines) == 0 && id == "" && eventType == "" {
			return nil
		}
		defer func() {
			id = ""
			eventType = ""
			dataLines = nil
		}()
		if len(dataLines) == 0 {
			return fmt.Errorf("%w: SSE frame without data", ErrProtocol)
		}
		raw := strings.Join(dataLines, "\n")
		var ev control.Event
		if err := decodeResponseJSON(strings.NewReader(raw), &ev); err != nil {
			return fmt.Errorf("%w: invalid SSE JSON: %v", ErrProtocol, err)
		}
		if eventType != "" && ev.Type != eventType {
			return fmt.Errorf("%w: SSE event header %q disagrees with payload %q", ErrProtocol, eventType, ev.Type)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case out <- StreamEvent{ID: id, Type: ev.Type, Event: ev}:
			return nil
		}
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, found := strings.Cut(line, ":")
		if !found {
			return fmt.Errorf("%w: malformed SSE line", ErrProtocol)
		}
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "id":
			id = value
		case "event":
			eventType = value
		case "data":
			if len(dataLines) >= 4 {
				return fmt.Errorf("%w: too many data lines in SSE frame", ErrProtocol)
			}
			dataLines = append(dataLines, value)
		default:
			return fmt.Errorf("%w: unsupported SSE field %q", ErrProtocol, field)
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if len(dataLines) != 0 || id != "" || eventType != "" {
		return fmt.Errorf("%w: incomplete SSE frame at EOF", ErrProtocol)
	}
	return nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, body any, auth bool, wantStatus int, out any) error {
	return c.doJSONAccept(ctx, method, path, body, auth, []int{wantStatus}, out)
}

func (c *Client) doJSONAccept(ctx context.Context, method, path string, body any, auth bool, wantStatuses []int, out any) error {
	var bodyReader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth {
		token := c.Token()
		if token == "" {
			return ErrUnauthorized
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if adminTok := c.AdminToken(); adminTok != "" {
		req.Header.Set("X-Admin-Token", adminTok)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	matched := false
	for _, want := range wantStatuses {
		if resp.StatusCode == want {
			matched = true
			break
		}
	}
	if !matched {
		return decodeProblem(resp)
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponse))
		return nil
	}
	return decodeResponseJSON(resp.Body, out)
}

func validateBaseURL(raw string, allowLAN bool) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrConfig, err)
	}
	if parsed.Scheme != "https" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return "", fmt.Errorf("%w: base URL must be https://<loopback-ip>:<port> with no path or query", ErrConfig)
	}
	if allowLAN {
		if err := httpapi.ValidateLANListen(parsed.Host); err != nil {
			return "", fmt.Errorf("%w: %v", ErrConfig, err)
		}
	} else {
		if err := httpapi.ValidateListen(parsed.Host); err != nil {
			return "", fmt.Errorf("%w: %v", ErrConfig, err)
		}
	}
	return "https://" + parsed.Host, nil
}

func verifyLeafCertificate(cs tls.ConnectionState, deviceID string, pinned *[32]byte) (string, error) {
	if cs.Version != tls.VersionTLS13 {
		return "", fmt.Errorf("%w: negotiated TLS version is not 1.3", ErrIdentityMismatch)
	}
	if len(cs.PeerCertificates) != 1 {
		return "", fmt.Errorf("%w: expected exactly one peer certificate", ErrIdentityMismatch)
	}
	leaf := cs.PeerCertificates[0]
	sum := sha256.Sum256(leaf.Raw)
	if pinned != nil && subtle.ConstantTimeCompare(sum[:], pinned[:]) != 1 {
		return "", fmt.Errorf("%w: certificate fingerprint does not match pinned digest", ErrIdentityMismatch)
	}
	if leaf.IsCA || leaf.Subject.CommonName != "lithe-"+deviceID {
		return "", fmt.Errorf("%w: certificate subject or CA constraint is invalid", ErrIdentityMismatch)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:     pool,
		DNSName:   deviceID + ".local",
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		return "", fmt.Errorf("%w: %v", ErrIdentityMismatch, err)
	}
	return hex.EncodeToString(sum[:]), nil
}

func validateDescriptor(desc Descriptor, expectedDevice, expectedFP string) error {
	if desc.Device != expectedDevice || !strings.EqualFold(desc.Fingerprint, expectedFP) {
		return fmt.Errorf("%w: descriptor (%s, %s) does not match (%s, %s)", ErrIdentityMismatch, desc.Device, desc.Fingerprint, expectedDevice, expectedFP)
	}
	if desc.TLSMinimum != "1.3" || desc.ProofFormat != pairing.ProofFormat {
		return fmt.Errorf("%w: unsupported descriptor protocol (%s, %s)", ErrProtocol, desc.TLSMinimum, desc.ProofFormat)
	}
	return nil
}

func decodeStrictJSON(r io.Reader, out any) error {
	return decodeBoundedJSON(r, out, true)
}

// API v1 permits additive response members. Private persisted formats remain
// strict, while both paths enforce the same size and single-value bounds.
func decodeResponseJSON(r io.Reader, out any) error {
	return decodeBoundedJSON(r, out, false)
}

func decodeBoundedJSON(r io.Reader, out any, strict bool) error {
	limited := io.LimitReader(r, maxResponse+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return err
	}
	if len(data) > maxResponse {
		return fmt.Errorf("%w: response exceeds %d-byte limit", ErrProtocol, maxResponse)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if strict {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("%w: %v", ErrProtocol, err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("%w: trailing JSON data", ErrProtocol)
	}
	return nil
}

func decodeProblem(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var problem struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(data, &problem)
	msg := problem.Error
	if msg == "" {
		msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return fmt.Errorf("%w: %s", ErrUnauthorized, msg)
	case http.StatusForbidden:
		if strings.Contains(msg, "proof") {
			return fmt.Errorf("%w: %s", ErrProofRejected, msg)
		}
		return fmt.Errorf("%w: %s", ErrProtocol, msg)
	case http.StatusNotFound:
		if strings.Contains(msg, "challenge") {
			return fmt.Errorf("%w: %s", ErrChallenge, msg)
		}
		return fmt.Errorf("%w: %s", ErrNotFound, msg)
	case http.StatusConflict:
		return fmt.Errorf("%w: %s", ErrConflict, msg)
	case http.StatusTooManyRequests:
		var retry time.Duration
		if raw := resp.Header.Get("Retry-After"); raw != "" {
			if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
				retry = time.Duration(secs) * time.Second
			}
		}
		return &CooldownError{Message: msg, RetryAfter: retry}
	case http.StatusServiceUnavailable:
		if strings.Contains(msg, "PIN") {
			return fmt.Errorf("%w: %s", ErrNoPIN, msg)
		}
		if strings.Contains(msg, "source") {
			return fmt.Errorf("%w: %s", ErrSourceUnavailable, msg)
		}
		return fmt.Errorf("%w: %s", ErrBusy, msg)
	default:
		return fmt.Errorf("%w: HTTP %d: %s", ErrProtocol, resp.StatusCode, msg)
	}
}
