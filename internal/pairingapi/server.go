// Package pairingapi serves the control plane over TLS 1.3.
//
// It composes the pairing manager from internal/pairing with the existing
// foundation API: pre-authentication requests can only read the device
// descriptor and run the PIN pairing flow, everything else needs a bearer token
// issued by that flow. There is no plaintext listener and the address must be an
// explicit loopback IP, matching the rest of the prototype.
//
// The server is a library. It does not print a PIN or advertise itself on the
// network, and persistence is opt-in through WithStore; AirPlay pairing is
// untouched. See docs/PAIRING-AND-TLS.md.
package pairingapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"speakerplatform/internal/control"
	"speakerplatform/internal/httpapi"
	"speakerplatform/internal/pairing"
)

var ErrConfig = errors.New("invalid pairing endpoint configuration")

const (
	requestBytes   = 2048
	maxHeaderBytes = 8192
)

type Server struct {
	engine   *control.Engine
	identity *pairing.Identity
	manager  *pairing.Manager
	save     func(pairing.State) error
	pinPath  string
	handler  http.Handler
	http     *http.Server
}

// Option adjusts an optional server capability. The zero configuration keeps
// every token in memory only.
type Option func(*Server) error

// WithStore persists the identity and the hashed token table after each token is
// issued or revoked. A failed save leaves the previous token table in use.
func WithStore(store *pairing.Store) Option {
	return func(s *Server) error {
		if store == nil {
			return ErrConfig
		}
		s.save = func(state pairing.State) error {
			return store.Save(s.identity, state)
		}
		return nil
	}
}

// WithPINPath persists Management PIN updates atomically to path.
func WithPINPath(path string) Option {
	return func(s *Server) error {
		if strings.TrimSpace(path) == "" {
			return ErrConfig
		}
		s.pinPath = path
		return nil
	}
}

// New validates the composition and returns a server. The identity and the
// manager must describe the same device, because the fingerprint and the proof
// transcript are both bound to that identifier.
func New(engine *control.Engine, identity *pairing.Identity, manager *pairing.Manager, options ...Option) (*Server, error) {
	if engine == nil || identity == nil || manager == nil {
		return nil, ErrConfig
	}
	if identity.DeviceID() != manager.DeviceID() {
		return nil, fmt.Errorf("%w: identity %q does not match manager %q", ErrConfig, identity.DeviceID(), manager.DeviceID())
	}
	api, err := httpapi.HandlerWithAuthenticator(engine, func(r *http.Request) (string, bool) {
		value, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			return "", false
		}
		grant, err := manager.Authenticate(value)
		if err != nil {
			return "", false
		}
		return grant.ID, true
	})
	if err != nil {
		return nil, err
	}
	s := &Server{engine: engine, identity: identity, manager: manager}
	for _, option := range options {
		if option == nil {
			return nil, ErrConfig
		}
		if err := option(s); err != nil {
			return nil, err
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/pairing", s.describe)
	mux.HandleFunc("POST /v1/pairing/begin", s.begin)
	mux.HandleFunc("POST /v1/pairing/complete", s.complete)
	mux.HandleFunc("POST /v1/pairing/admin-pair", s.adminPair)
	mux.HandleFunc("POST /v1/pairing/pin", s.setManagementPIN)
	mux.HandleFunc("GET /v1/pairing/status", s.status)
	mux.HandleFunc("DELETE /v1/pairing/tokens/{id}", s.revoke)
	mux.Handle("/", api)
	s.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		// Browsers have no business here. A native client must opt in explicitly.
		if r.Header.Get("Origin") != "" {
			writeProblem(w, 403, "browser origins are not enabled")
			return
		}
		mux.ServeHTTP(w, r)
	})
	s.http = &http.Server{
		Handler:           s.handler,
		TLSConfig:         identity.ServerConfig(),
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       5 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    maxHeaderBytes,
	}
	return s, nil
}

// Handler is the composed pairing plus API handler. It is safe to serve behind
// another TLS terminator, but Listen and Serve below always terminate TLS here.
func (s *Server) Handler() http.Handler { return s.handler }

// Fingerprint is the certificate digest a client pins.
func (s *Server) Fingerprint() string { return s.identity.Fingerprint() }

// Listen binds an explicit loopback address. It returns a plain listener, so it
// must be handed to Serve; nothing in this package serves plaintext.
func (s *Server) Listen(address string) (net.Listener, error) {
	if err := httpapi.ValidateListen(address); err != nil {
		return nil, err
	}
	return net.Listen("tcp", address)
}

// ListenLAN binds an explicit IP:port address for authenticated TLS 1.3
// pairing on a speaker LAN interface.
func (s *Server) ListenLAN(address string) (net.Listener, error) {
	if err := httpapi.ValidateLANListen(address); err != nil {
		return nil, err
	}
	return net.Listen("tcp", address)
}

// Serve terminates TLS with the device identity and serves the control plane.
// HTTP/2 is negotiated through ALPN when the client offers it.
func (s *Server) Serve(listener net.Listener) error {
	return s.http.ServeTLS(listener, "", "")
}

// Shutdown stops the HTTP server without closing the pairing state.
func (s *Server) Shutdown(ctx context.Context) error { return s.http.Shutdown(ctx) }

func (s *Server) describe(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{
		"device":             s.identity.DeviceID(),
		"fingerprint":        s.identity.Fingerprint(),
		"tls_minimum":        "1.3",
		"proof_format":       pairing.ProofFormat,
		"pin_set":            s.manager.Snapshot().PINSet,
		"admin_password_set": s.engine.AdminPasswordSet(),
	})
}

func (s *Server) begin(w http.ResponseWriter, r *http.Request) {
	challenge, err := s.manager.Begin()
	switch {
	case err == nil:
		writeJSON(w, 201, challenge)
	case errors.Is(err, pairing.ErrNoPIN):
		writeProblem(w, 503, "no pairing PIN has been set on this device")
	case errors.Is(err, pairing.ErrCooldown):
		s.retryAfter(w)
		writeProblem(w, 429, "pairing is in cooldown after repeated failures")
	case errors.Is(err, pairing.ErrBusy):
		s.retryAfter(w)
		writeProblem(w, 429, "too many pending pairing challenges")
	default:
		writeProblem(w, 500, "pairing challenge could not be created")
	}
}

func (s *Server) complete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SessionID   string `json:"session_id"`
		ClientNonce string `json:"client_nonce"`
		Proof       string `json:"proof"`
		Name        string `json:"name"`
	}
	if !decode(w, r, &body) {
		return
	}
	token, err := s.manager.CompleteAndSave(body.SessionID, body.ClientNonce, body.Proof, body.Name, s.save)
	switch {
	case err == nil:
		writeJSON(w, 201, token)
	case errors.Is(err, pairing.ErrRequest):
		writeProblem(w, 400, "the pairing request is malformed")
	case errors.Is(err, pairing.ErrNoPIN):
		writeProblem(w, 503, "no pairing PIN has been set on this device")
	case errors.Is(err, pairing.ErrChallenge):
		writeProblem(w, 404, "unknown, used or expired pairing challenge")
	case errors.Is(err, pairing.ErrProof):
		writeProblem(w, 403, "pairing proof rejected")
	case errors.Is(err, pairing.ErrCooldown):
		s.retryAfter(w)
		writeProblem(w, 429, "pairing is in cooldown after repeated failures")
	default:
		writeProblem(w, 500, "pairing could not be completed")
	}
}

func (s *Server) adminPair(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Password string `json:"password"`
		Name     string `json:"name"`
	}
	if !decode(w, r, &body) {
		return
	}
	if !pairing.ValidPairingName(body.Name) {
		writeProblem(w, 400, "the pairing request is malformed")
		return
	}
	if !s.engine.AdminPasswordSet() {
		writeProblem(w, 503, "no admin password has been configured on this device")
		return
	}
	adminTok, adminExp, err := s.engine.UnlockAdmin(body.Password)
	switch {
	case err == nil:
	case errors.Is(err, control.ErrAdminCooldown):
		w.Header().Set("Retry-After", "30")
		writeProblem(w, 429, "admin password verification in cooldown after repeated failures")
		return
	case errors.Is(err, control.ErrAdminUnauthorized):
		writeProblem(w, 403, "admin password rejected")
		return
	case errors.Is(err, control.ErrAdminNotConfigured):
		writeProblem(w, 503, "no admin password has been configured on this device")
		return
	default:
		writeProblem(w, 500, "admin pairing failed")
		return
	}
	token, err := s.manager.IssueDirectTokenAndSave(body.Name, s.save)
	if err != nil {
		s.engine.LockAdmin(adminTok)
		if errors.Is(err, pairing.ErrRequest) {
			writeProblem(w, 400, "the pairing request is malformed")
			return
		}
		writeProblem(w, 500, "pairing token could not be saved")
		return
	}
	writeJSON(w, 201, map[string]any{
		"token":            token.Value,
		"id":               token.ID,
		"name":             token.Name,
		"expires_at":       token.ExpiresAt,
		"admin_token":      adminTok,
		"admin_expires_at": adminExp,
	})
}

func (s *Server) setManagementPIN(w http.ResponseWriter, r *http.Request) {
	if !s.authorize(r) {
		writeProblem(w, 401, "authentication required")
		return
	}
	if !s.engine.AdminPasswordSet() {
		writeProblem(w, 403, "admin password must be configured before changing the management PIN")
		return
	}
	if !s.engine.VerifyAdminToken(r.Header.Get("X-Admin-Token")) {
		writeProblem(w, 403, "admin mode required")
		return
	}
	var body struct {
		Pin string `json:"pin"`
	}
	if !decode(w, r, &body) {
		return
	}
	if err := s.manager.SaveLocalPIN(s.pinPath, body.Pin); err != nil {
		if errors.Is(err, pairing.ErrRequest) {
			writeProblem(w, 400, "management PIN must be 8 digits")
			return
		}
		writeProblem(w, 500, "management PIN could not be saved")
		return
	}
	writeJSON(w, 200, map[string]any{"pin_set": true})
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	if !s.authorize(r) {
		writeProblem(w, 401, "authentication required")
		return
	}
	writeJSON(w, 200, s.manager.Snapshot())
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	if !s.authorize(r) {
		writeProblem(w, 401, "authentication required")
		return
	}
	id := r.PathValue("id")
	if len(id) != 16 || strings.Trim(id, "0123456789abcdef") != "" {
		writeProblem(w, 400, "token identifiers are 16 lowercase hex characters")
		return
	}
	removed, err := s.manager.RevokeAndSave(id, s.save)
	if err != nil {
		writeProblem(w, 500, "the revocation could not be saved")
		return
	}
	if !removed {
		writeProblem(w, 404, "unknown or already revoked token")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) authorize(r *http.Request) bool {
	value, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	_, err := s.manager.Authenticate(value)
	return err == nil
}

func (s *Server) retryAfter(w http.ResponseWriter) {
	if until := s.manager.Snapshot().CooldownTill; until != nil {
		seconds := int(time.Until(*until).Round(time.Second) / time.Second)
		if seconds < 1 {
			seconds = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		return
	}
	w.Header().Set("Retry-After", "30")
}

func decode(w http.ResponseWriter, r *http.Request, value any) bool {
	if r.Header.Get("Content-Type") != "application/json" {
		writeProblem(w, 415, "Content-Type must be application/json")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, requestBytes)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeProblem(w, 413, "request body exceeds the 2048-byte budget")
			return false
		}
		writeProblem(w, 400, "invalid JSON body")
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeProblem(w, 413, "request body exceeds the 2048-byte budget")
			return false
		}
		writeProblem(w, 400, "only one JSON object is accepted")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeProblem(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
