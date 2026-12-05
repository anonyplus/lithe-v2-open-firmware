// Package webcontrol provides a loopback-only multi-room local web UI and JSON
// gateway backed by fingerprint-pinned TLS 1.3 pairingclient.Client instances.
//
// Bearer tokens remain strictly inside the Go gateway process and are never
// exposed to browser JavaScript. Mutating POST routes enforce constant-time
// X-CSRF-Token verification, same-origin checks, and the lithe_v2 Normal EQ
// preset lock before dispatching to speakerd.
package webcontrol

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"speakerplatform/internal/control"
	"speakerplatform/internal/httpapi"
	"speakerplatform/internal/legacy"
	"speakerplatform/internal/pairingclient"
	"speakerplatform/internal/source"
)

const (
	maxBodyBytes = 4096
	// maxNotifyBodyBytes bounds one notification request. It must fit the base64
	// form of a maximum-size announcement asset (2 MiB of audio plus JSON).
	maxNotifyBodyBytes = 4 << 20
	maxRooms           = 16
	requestBudget      = 8 * time.Second
)

var (
	ErrConfig = errors.New("invalid webcontrol configuration")
	idPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// RoomConfig binds one paired speaker room to the local web gateway.
type RoomConfig struct {
	DeviceID string
	Name     string
	Client   *pairingclient.Client
}

// Config configures a multi-room local web control gateway.
type Config struct {
	Rooms  []RoomConfig
	Random io.Reader
}

// RoomSummary is the browser-safe representation of one room and its live state.
type RoomSummary struct {
	DeviceID    string           `json:"device_id"`
	Name        string           `json:"name"`
	Fingerprint string           `json:"fingerprint"`
	State       control.Snapshot `json:"state,omitzero"`
	Error       *RoomError       `json:"error,omitempty"`
}

// RoomError preserves the stage and submission uncertainty without exposing
// upstream errors or credentials. A failed POST is never automatically retried.
type RoomError struct {
	Code    string `json:"code"`
	Stage   string `json:"stage"`
	Outcome string `json:"outcome"`
}

// RoomsResponse is returned by GET /api/rooms.
type RoomsResponse struct {
	Backend           string        `json:"backend"`
	HardwareConnected bool          `json:"hardware_connected"`
	CSRFToken         string        `json:"csrf_token"`
	Rooms             []RoomSummary `json:"rooms"`
	Partial           bool          `json:"partial"`
}

// SetResponse is returned by POST /api/rooms/{device}/set.
type SetResponse struct {
	DeviceID  string           `json:"device_id"`
	RequestID string           `json:"request_id"`
	Command   control.Command  `json:"command,omitzero"`
	Replayed  bool             `json:"replayed"`
	State     control.Snapshot `json:"state,omitzero"`
	Error     *RoomError       `json:"error,omitempty"`
}

// GroupSetResponse is returned by POST /api/group/set for multi-room control.
type GroupSetResponse struct {
	Field   string        `json:"field"`
	Value   any           `json:"value"`
	Results []SetResponse `json:"results"`
	Partial bool          `json:"partial"`
}

// SourceResponse is returned by POST /api/rooms/{device}/source.
type SourceResponse struct {
	DeviceID      string                `json:"device_id"`
	RequestID     string                `json:"request_id"`
	SourceCommand control.SourceCommand `json:"source_command,omitzero"`
	Replayed      bool                  `json:"replayed"`
	State         control.Snapshot      `json:"state,omitzero"`
	Error         *RoomError            `json:"error,omitempty"`
}

// GroupSourceResponse reports independent per-room source operations. This
// control-plane fan-out does not itself establish synchronized audio playback.
type GroupSourceResponse struct {
	Operation control.SourceOperation `json:"operation"`
	Source    source.Source           `json:"source,omitempty"`
	SessionID string                  `json:"session_id,omitempty"`
	Results   []SourceResponse        `json:"results"`
	Partial   bool                    `json:"partial"`
}

type roomSoftwareState struct {
	AirPlayAvailable bool
	CastAvailable    bool
	AuxExclusive     bool
}

// Server serves the loopback-only multi-room web UI and CSRF-guarded JSON API.
type Server struct {
	mu             sync.RWMutex
	rooms          []RoomConfig
	byID           map[string]RoomConfig
	sounds         *SoundRegistry
	fetchAudio     func(ctx context.Context, url string) ([]byte, error)
	swSettings     map[string]*roomSoftwareState
	csrfToken      string
	requestTimeout time.Duration
	handler        http.Handler
	httpSrv        *http.Server
}

// New constructs a validated multi-room webcontrol Server.
func New(cfg Config) (*Server, error) {
	if len(cfg.Rooms) == 0 || len(cfg.Rooms) > maxRooms {
		return nil, fmt.Errorf("%w: must configure between 1 and 16 rooms", ErrConfig)
	}
	byID := make(map[string]RoomConfig, len(cfg.Rooms))
	rooms := make([]RoomConfig, 0, len(cfg.Rooms))
	swSettings := make(map[string]*roomSoftwareState, len(cfg.Rooms))
	for _, r := range cfg.Rooms {
		if r.Client == nil || r.DeviceID == "" || r.Client.DeviceID() != r.DeviceID {
			return nil, fmt.Errorf("%w: room %q client is nil or mismatches device ID", ErrConfig, r.DeviceID)
		}
		if r.Client.Token() == "" {
			return nil, fmt.Errorf("%w: room %q client has no bearer token configured", ErrConfig, r.DeviceID)
		}
		if _, dup := byID[r.DeviceID]; dup {
			return nil, fmt.Errorf("%w: duplicate room device ID %q", ErrConfig, r.DeviceID)
		}
		if strings.TrimSpace(r.Name) == "" {
			r.Name = r.DeviceID
		}
		byID[r.DeviceID] = r
		rooms = append(rooms, r)
		swSettings[r.DeviceID] = &roomSoftwareState{
			AirPlayAvailable: true,
			CastAvailable:    true,
			AuxExclusive:     false,
		}
	}
	rng := cfg.Random
	if rng == nil {
		rng = rand.Reader
	}
	var tokenBytes [32]byte
	if _, err := io.ReadFull(rng, tokenBytes[:]); err != nil {
		return nil, err
	}
	s := &Server{
		rooms:          rooms,
		byID:           byID,
		sounds:         newSoundRegistry(),
		fetchAudio:     fetchAudio,
		swSettings:     swSettings,
		csrfToken:      hex.EncodeToString(tokenBytes[:]),
		requestTimeout: requestBudget,
	}
	s.handler = s.buildHandler()
	s.httpSrv = &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    8192,
	}
	return s, nil
}

// CSRFToken returns the per-instance 64-hex CSRF token required on POST requests.
func (s *Server) CSRFToken() string { return s.csrfToken }

// Handler returns the HTTP handler for testing or custom loopback listeners.
func (s *Server) Handler() http.Handler { return s.handler }

// Listen opens a validated loopback-only TCP listener.
func (s *Server) Listen(address string) (net.Listener, error) {
	if err := httpapi.ValidateListen(address); err != nil {
		return nil, err
	}
	return net.Listen("tcp", address)
}

// Serve serves HTTP on listener.
func (s *Server) Serve(listener net.Listener) error {
	return s.httpSrv.Serve(listener)
}

// Shutdown gracefully stops the HTTP server.
func (s *Server) Shutdown(ctx context.Context) error {
	return s.httpSrv.Shutdown(ctx)
}

func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /api/rooms", s.handleListRooms)
	mux.HandleFunc("GET /api/rooms/{device}/state", s.handleRoomState)
	mux.HandleFunc("POST /api/rooms/{device}/set", s.handleRoomSet)
	mux.HandleFunc("POST /api/rooms/{device}/source", s.handleRoomSource)
	mux.HandleFunc("POST /api/group/set", s.handleGroupSet)
	mux.HandleFunc("POST /api/group/source", s.handleGroupSource)
	mux.HandleFunc("GET /api/sounds", s.handleListSounds)
	mux.HandleFunc("POST /api/sounds/upload", s.handleUploadSound)
	mux.HandleFunc("POST /api/notify", s.handleNotify)
	mux.HandleFunc("POST /api/notify/interrupt", s.handleNotifyInterrupt)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'")

		if !validSameOrigin(r) {
			writeProblem(w, http.StatusForbidden, "cross-origin requests are refused")
			return
		}
		if r.Method == http.MethodPost {
			if r.Header.Get("Content-Type") != "application/json" {
				writeProblem(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
				return
			}
			provided := r.Header.Get("X-CSRF-Token")
			if subtle.ConstantTimeCompare([]byte(provided), []byte(s.csrfToken)) != 1 {
				writeProblem(w, http.StatusForbidden, "missing or invalid X-CSRF-Token")
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func validSameOrigin(r *http.Request) bool {
	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" && sfs != "same-origin" && sfs != "none" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	if r.Host == "" {
		return false
	}
	return origin == "http://"+r.Host || origin == "https://"+r.Host
}

func (s *Server) handleIndex(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	body := strings.ReplaceAll(indexHTML, "{{CSRF_TOKEN}}", s.csrfToken)
	_, _ = io.WriteString(w, body)
}

func (s *Server) handleListRooms(w http.ResponseWriter, r *http.Request) {
	summaries := parallelRooms(r.Context(), s.requestTimeout, s.rooms, s.roomState)
	partial := false
	for _, room := range summaries {
		partial = partial || room.Error != nil
	}
	writeJSON(w, http.StatusOK, RoomsResponse{
		Backend:           "simulated",
		HardwareConnected: false,
		CSRFToken:         s.csrfToken,
		Rooms:             summaries,
		Partial:           partial,
	})
}

// Each request launches at most maxRooms independent operations. Results retain
// configuration/request order, and share an overall deadline shorter than the
// HTTP write timeout. The pinned client propagates cancellation to its requests.
func parallelRooms[T any](ctx context.Context, timeout time.Duration, rooms []RoomConfig, apply func(context.Context, RoomConfig) T) []T {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	results := make([]T, len(rooms))
	var wg sync.WaitGroup
	for i, room := range rooms {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = apply(ctx, room)
		}()
	}
	wg.Wait()
	return results
}

func roomFailure(err error, stage, outcome string) *RoomError {
	code := "room_unavailable"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		code = "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		code = "request_cancelled"
	case errors.Is(err, pairingclient.ErrUnauthorized):
		code = "authorization_failed"
	case errors.Is(err, pairingclient.ErrConflict):
		code = "command_conflict"
	case errors.Is(err, pairingclient.ErrBusy):
		code = "room_busy"
	case errors.Is(err, pairingclient.ErrSourceUnavailable):
		code = "source_unavailable"
	case errors.Is(err, pairingclient.ErrIdentityMismatch):
		code = "identity_mismatch"
	}
	return &RoomError{Code: code, Stage: stage, Outcome: outcome}
}

func roomErrorStatus(failure *RoomError) int {
	switch failure.Code {
	case "preset_locked":
		return http.StatusBadRequest
	case "command_conflict", "no_active_lease":
		return http.StatusConflict
	case "deadline_exceeded":
		return http.StatusGatewayTimeout
	case "room_busy":
		return http.StatusTooManyRequests
	default:
		return http.StatusBadGateway
	}
}

func (s *Server) getSoftwareState(deviceID string) (roomSoftwareState, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st, ok := s.swSettings[deviceID]
	if !ok || st == nil {
		return roomSoftwareState{AirPlayAvailable: true, CastAvailable: true}, false
	}
	return *st, true
}

func (s *Server) updateSoftwareState(deviceID string, mutate func(*roomSoftwareState)) roomSoftwareState {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.swSettings[deviceID]
	if !ok || st == nil {
		st = &roomSoftwareState{AirPlayAvailable: true, CastAvailable: true}
		s.swSettings[deviceID] = st
	}
	mutate(st)
	return *st
}

func (s *Server) injectSoftwareSettings(deviceID string, snap control.Snapshot) control.Snapshot {
	if snap.Settings == nil {
		snap.Settings = make(map[string]control.Setting)
	}
	st, ok := s.getSoftwareState(deviceID)
	now := time.Now().UTC()

	for _, f := range []string{"airplay_available", "cast_available", "spotify_available", "aux_exclusive"} {
		if daemonSet, exists := snap.Settings[f]; exists && daemonSet.Fresh {
			if bVal, isBool := daemonSet.Reported.(bool); isBool {
				s.updateSoftwareState(deviceID, func(s *roomSoftwareState) {
					switch f {
					case "airplay_available":
						s.AirPlayAvailable = bVal
					case "cast_available":
						s.CastAvailable = bVal
					case "aux_exclusive":
						s.AuxExclusive = bVal
					}
				})
			}
			continue
		}
		if ok {
			var val bool
			switch f {
			case "airplay_available":
				val = st.AirPlayAvailable
			case "cast_available":
				val = st.CastAvailable
			case "aux_exclusive":
				val = st.AuxExclusive
			}
			snap.Settings[f] = control.Setting{
				Desired:    val,
				Reported:   val,
				Fresh:      true,
				ObservedAt: now,
				Provenance: "software_receiver_state",
			}
		}
	}
	return snap
}

func (s *Server) roomState(ctx context.Context, room RoomConfig) RoomSummary {
	ctx, cancel := context.WithTimeout(ctx, s.requestTimeout)
	defer cancel()
	result := RoomSummary{DeviceID: room.DeviceID, Name: room.Name, Fingerprint: room.Client.Fingerprint()}
	state, err := room.Client.State(ctx)
	if err != nil {
		result.Error = roomFailure(err, "state", "not_submitted")
	} else {
		result.State = s.injectSoftwareSettings(room.DeviceID, state)
	}
	return result
}

func (s *Server) handleRoomState(w http.ResponseWriter, r *http.Request) {
	room, ok := s.byID[r.PathValue("device")]
	if !ok {
		writeProblem(w, http.StatusNotFound, "unknown room device_id")
		return
	}
	result := s.roomState(r.Context(), room)
	status := http.StatusOK
	if result.Error != nil {
		status = http.StatusBadGateway
	}
	writeJSON(w, status, result)
}

type setRequest struct {
	ID        string          `json:"id"`
	Field     string          `json:"field"`
	Value     json.RawMessage `json:"value"`
	TimeoutMS int             `json:"timeout_ms,omitempty"`
	Wait      bool            `json:"wait,omitempty"`
}

func parseFieldValue(field string, raw json.RawMessage) (any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, errors.New("value is required")
	}

	// Software-only receiver settings (not legacy MCU fields)
	if field == "airplay_available" || field == "cast_available" {
		return parseBoolOrInt(raw)
	}

	spec, ok := legacy.Fields()[field]
	if !ok {
		return nil, errors.New("unsupported setting field")
	}
	if spec.Kind == "bool" {
		return parseBoolOrInt(raw)
	}
	var v int
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, errors.New("field requires an integer value")
	}
	if _, err := legacy.Encode(field, v); err != nil {
		return nil, err
	}
	return v, nil
}

func parseBoolOrInt(raw json.RawMessage) (bool, error) {
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		return b, nil
	}
	var v int
	if err := json.Unmarshal(raw, &v); err == nil {
		if v == 0 {
			return false, nil
		} else if v == 1 {
			return true, nil
		}
		return false, errors.New("boolean field integer value must be 0 or 1")
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		s = strings.TrimSpace(strings.ToLower(s))
		if s == "true" || s == "1" || s == "on" {
			return true, nil
		} else if s == "false" || s == "0" || s == "off" {
			return false, nil
		}
	}
	return false, errors.New("field requires a Boolean value")
}

func checkPresetLock(field string, state control.Snapshot) error {
	if field != "bass" && field != "mid" && field != "treble" {
		return nil
	}
	preset, ok := state.Settings["preset_index"]
	if !ok {
		return nil
	}
	switch v := preset.Reported.(type) {
	case int:
		if v != 0 {
			return errors.New("select the Normal EQ preset before adjusting individual EQ bands")
		}
	case float64:
		if v != 0 {
			return errors.New("select the Normal EQ preset before adjusting individual EQ bands")
		}
	}
	return nil
}

func (s *Server) applyRoomSet(ctx context.Context, room RoomConfig, id, field string, val any, timeoutMS int, wait bool) (SetResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, s.requestTimeout)
	defer cancel()
	result := SetResponse{DeviceID: room.DeviceID, RequestID: id}

	// 1. Handle Software Receiver Controls and Daemon Policy
	if field == "airplay_available" || field == "cast_available" || field == "spotify_available" || field == "aux_exclusive" {
		bVal := false
		switch v := val.(type) {
		case bool:
			bVal = v
		case int:
			bVal = (v == 1)
		case float64:
			bVal = (v == 1)
		default:
			return result, errors.New("field requires a Boolean value")
		}

		submitted, err := room.Client.SubmitCommand(ctx, id, field, bVal, timeoutMS)
		if err != nil {
			result.Error = roomFailure(err, "submit", "submission_unknown")
			return result, err
		}
		result.Command, result.Replayed = submitted.Command, submitted.Replayed
		if wait {
			cmd, err := room.Client.WaitCommand(ctx, result.Command.ID, 15*time.Millisecond)
			if cmd.ID != "" {
				result.Command = cmd
			}
			if err != nil {
				result.Error = roomFailure(err, "wait", "command_known")
				return result, err
			}
			if cmd.Status == "failed" {
				result.Error = &RoomError{Code: "command_failed", Stage: "execution", Outcome: "command_failed"}
				return result, fmt.Errorf("daemon command %s failed: %s", field, cmd.Error)
			}
		}

		s.updateSoftwareState(room.DeviceID, func(st *roomSoftwareState) {
			switch field {
			case "airplay_available":
				st.AirPlayAvailable = bVal
			case "cast_available":
				st.CastAvailable = bVal
			case "aux_exclusive":
				st.AuxExclusive = bVal
			}
		})

		after, err := room.Client.State(ctx)
		if err != nil {
			result.Error = roomFailure(err, "after_submit", "command_known")
			return result, err
		}
		result.State = s.injectSoftwareSettings(room.DeviceID, after)
		return result, nil
	}

	// 2. Hardware MCU settings
	before, err := room.Client.State(ctx)
	if err != nil {
		result.Error = roomFailure(err, "before_submit", "not_submitted")
		return result, err
	}
	if err := checkPresetLock(field, before); err != nil {
		result.Error = &RoomError{Code: "preset_locked", Stage: "before_submit", Outcome: "not_submitted"}
		return result, err
	}
	if err := ctx.Err(); err != nil {
		result.Error = roomFailure(err, "before_submit", "not_submitted")
		return result, err
	}

	submitVal := val
	if spec, ok := legacy.Fields()[field]; ok && spec.Kind == "bool" {
		switch v := val.(type) {
		case bool:
			submitVal = v
		case int:
			submitVal = (v == 1)
		}
	}

	submitted, err := room.Client.SubmitCommand(ctx, id, field, submitVal, timeoutMS)
	if err != nil {
		result.Error = roomFailure(err, "submit", "submission_unknown")
		return result, err
	}
	result.Command, result.Replayed = submitted.Command, submitted.Replayed
	if wait {
		var cmd control.Command
		cmd, err = room.Client.WaitCommand(ctx, result.Command.ID, 15*time.Millisecond)
		if cmd.ID != "" {
			result.Command = cmd
		}
		if err != nil {
			result.Error = roomFailure(err, "wait", "command_known")
			return result, err
		}
	}

	// Handle AUX exclusive mode switching with strict error propagation
	if field == "aux_available" {
		isAux := false
		switch v := val.(type) {
		case bool:
			isAux = v
		case int:
			isAux = (v == 1)
		}
		s.updateSoftwareState(room.DeviceID, func(st *roomSoftwareState) {
			st.AuxExclusive = isAux
		})
		// The routing policy is a separate command from the MCU availability flag.
		// Its id carries the target state so an enable and a disable cannot be
		// mistaken for a replay of each other, and a failure is reported instead
		// of leaving wireless playback blocked behind a silent error.
		suffix := "-excl-off"
		rbSuffix := "-rb-on"
		if isAux {
			suffix = "-excl-on"
			rbSuffix = "-rb-off"
		}
		exclID := id
		if len(exclID)+len(suffix) > 64 {
			exclID = exclID[:64-len(suffix)]
		}
		exclID += suffix
		rbID := id
		if len(rbID)+len(rbSuffix) > 64 {
			rbID = rbID[:64-len(rbSuffix)]
		}
		rbID += rbSuffix
		exclSub, err := room.Client.SubmitCommand(ctx, exclID, "aux_exclusive", isAux, timeoutMS)
		if err != nil {
			s.updateSoftwareState(room.DeviceID, func(st *roomSoftwareState) {
				st.AuxExclusive = !isAux
			})
			_, _ = room.Client.SubmitCommand(ctx, rbID, "aux_available", !isAux, timeoutMS)
			result.Error = roomFailure(err, "aux_policy_submit", "submission_unknown")
			return result, fmt.Errorf("AUX exclusive policy was not applied: %w", err)
		}
		if wait {
			exclCmd, waitErr := room.Client.WaitCommand(ctx, exclSub.Command.ID, 15*time.Millisecond)
			if waitErr != nil || exclCmd.Status == "failed" {
				s.updateSoftwareState(room.DeviceID, func(st *roomSoftwareState) {
					st.AuxExclusive = !isAux
				})
				_, _ = room.Client.SubmitCommand(ctx, rbID, "aux_available", !isAux, timeoutMS)
				if waitErr != nil {
					result.Error = roomFailure(waitErr, "aux_policy_wait", "command_known")
					return result, fmt.Errorf("AUX exclusive policy wait failed: %w", waitErr)
				}
				result.Error = &RoomError{Code: "command_failed", Stage: "aux_policy", Outcome: "command_failed"}
				return result, fmt.Errorf("AUX exclusive policy failed: %s", exclCmd.Error)
			}
		}

		if isAux {
			takeover := true
			srcRes, err := s.applyRoomSource(ctx, room, id+"-aux-src", control.SelectSource, source.AUX, "aux-exclusive", &takeover, nil, 2000, wait)
			if err != nil {
				result.Error = srcRes.Error
				return result, fmt.Errorf("failed to engage exclusive AUX source: %w", err)
			}
		} else {
			srcRes, err := s.applyRoomSource(ctx, room, id+"-aux-rel", control.ReleaseSource, "", "", nil, nil, 2000, wait)
			if err != nil && srcRes.Error != nil && srcRes.Error.Code != "no_active_lease" {
				result.Error = srcRes.Error
				return result, fmt.Errorf("failed to release exclusive AUX source: %w", err)
			}
		}
	}

	after, err := room.Client.State(ctx)
	if err != nil {
		result.Error = roomFailure(err, "after_submit", "command_known")
		return result, err
	}
	result.State = s.injectSoftwareSettings(room.DeviceID, after)
	return result, nil
}

func (s *Server) handleRoomSet(w http.ResponseWriter, r *http.Request) {
	room, ok := s.byID[r.PathValue("device")]
	if !ok {
		writeProblem(w, http.StatusNotFound, "unknown room device_id")
		return
	}
	var req setRequest
	if err := decodeStrictBody(w, r, &req); err != nil {
		writeProblem(w, http.StatusBadRequest, err.Error())
		return
	}
	if !idPattern.MatchString(req.ID) {
		writeProblem(w, http.StatusBadRequest, "invalid command id")
		return
	}
	if !validTimeout(req.TimeoutMS, 5000) {
		writeProblem(w, http.StatusBadRequest, "invalid setting timeout")
		return
	}
	val, err := parseFieldValue(req.Field, req.Value)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.applyRoomSet(r.Context(), room, req.ID, req.Field, val, req.TimeoutMS, req.Wait)
	if err != nil {
		writeJSON(w, roomErrorStatus(res.Error), res)
		return
	}
	status := http.StatusAccepted
	if req.Wait || res.Replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, res)
}

type groupSetRequest struct {
	IDPrefix  string          `json:"id_prefix"`
	Devices   []string        `json:"devices"`
	Field     string          `json:"field"`
	Value     json.RawMessage `json:"value"`
	TimeoutMS int             `json:"timeout_ms,omitempty"`
	Wait      bool            `json:"wait,omitempty"`
}

func validTimeout(ms, maximum int) bool {
	return ms == 0 || (ms >= 50 && ms <= maximum)
}

func (s *Server) groupRooms(devices []string, prefix string) ([]RoomConfig, int, error) {
	if !idPattern.MatchString(prefix) || len(devices) == 0 || len(devices) > len(s.rooms) {
		return nil, http.StatusBadRequest, errors.New("invalid id_prefix or devices list")
	}
	seen := make(map[string]bool, len(devices))
	rooms := make([]RoomConfig, 0, len(devices))
	for _, device := range devices {
		room, ok := s.byID[device]
		if !ok {
			return nil, http.StatusNotFound, errors.New("unknown room device_id")
		}
		if seen[device] || !idPattern.MatchString(prefix+"-"+device) {
			return nil, http.StatusBadRequest, errors.New("duplicate device or invalid combined command ID")
		}
		seen[device] = true
		rooms = append(rooms, room)
	}
	return rooms, http.StatusOK, nil
}

func (s *Server) handleGroupSet(w http.ResponseWriter, r *http.Request) {
	var req groupSetRequest
	if err := decodeStrictBody(w, r, &req); err != nil {
		writeProblem(w, http.StatusBadRequest, err.Error())
		return
	}
	if !validTimeout(req.TimeoutMS, 5000) {
		writeProblem(w, http.StatusBadRequest, "invalid setting timeout")
		return
	}
	val, err := parseFieldValue(req.Field, req.Value)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, err.Error())
		return
	}
	targetRooms, status, err := s.groupRooms(req.Devices, req.IDPrefix)
	if err != nil {
		writeProblem(w, status, err.Error())
		return
	}
	results := parallelRooms(r.Context(), s.requestTimeout, targetRooms, func(ctx context.Context, room RoomConfig) SetResponse {
		res, _ := s.applyRoomSet(ctx, room, req.IDPrefix+"-"+room.DeviceID, req.Field, val, req.TimeoutMS, req.Wait)
		return res
	})
	partial := false
	for _, res := range results {
		partial = partial || res.Error != nil
	}
	writeJSON(w, http.StatusOK, GroupSetResponse{
		Field:   req.Field,
		Value:   val,
		Results: results,
		Partial: partial,
	})
}

type sourceRequest struct {
	ID        string                  `json:"id"`
	Operation control.SourceOperation `json:"operation"`
	Source    source.Source           `json:"source,omitempty"`
	SessionID string                  `json:"session_id,omitempty"`
	Takeover  *bool                   `json:"takeover,omitempty"`
	Lease     *source.Ticket          `json:"lease,omitempty"`
	TimeoutMS int                     `json:"timeout_ms,omitempty"`
	Wait      bool                    `json:"wait,omitempty"`
}

func validateSource(op control.SourceOperation, src source.Source, session string, takeover *bool, lease *source.Ticket, timeout int) error {
	if !validTimeout(timeout, 15000) {
		return errors.New("invalid source timeout")
	}
	switch op {
	case control.SelectSource:
		if !idPattern.MatchString(session) || lease != nil {
			return errors.New("select requires a session and no lease")
		}
		switch src {
		case source.AirPlay, source.Cast, source.Spotify, source.Bluetooth, source.AUX, source.Announcement:
			return nil
		}
	case control.ReleaseSource:
		if src == "" && session == "" && takeover == nil && (lease == nil || (idPattern.MatchString(lease.BootID) && lease.Sequence > 0)) {
			return nil
		}
	case control.ReconcileSource:
		if src == "" && session == "" && takeover == nil && lease == nil {
			return nil
		}
	}
	return errors.New("invalid source operation or fields")
}

func (s *Server) applyRoomSource(
	ctx context.Context,
	room RoomConfig,
	id string,
	op control.SourceOperation,
	src source.Source,
	sessionID string,
	takeover *bool,
	lease *source.Ticket,
	timeoutMS int,
	wait bool,
) (SourceResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, s.requestTimeout)
	defer cancel()
	result := SourceResponse{DeviceID: room.DeviceID, RequestID: id}
	// 1. Enforce exclusive AUX admission: when AUX is active as exclusive,
	// reject any attempts to select wireless sources (AirPlay, Cast, Spotify, Bluetooth).
	if op == control.SelectSource && src != source.AUX && src != source.Announcement {
		st, _ := s.getSoftwareState(room.DeviceID)
		if st.AuxExclusive {
			result.Error = &RoomError{Code: "exclusive_aux_active", Stage: "admission", Outcome: "rejected"}
			return result, errors.New("room is locked to exclusive analog AUX input")
		}
	}

	// 2. Enforce software receiver availability
	if op == control.SelectSource {
		st, _ := s.getSoftwareState(room.DeviceID)
		if src == source.AirPlay && !st.AirPlayAvailable {
			result.Error = &RoomError{Code: "source_disabled", Stage: "admission", Outcome: "rejected"}
			return result, errors.New("airplay receiver is disabled")
		}
		if src == source.Cast && !st.CastAvailable {
			result.Error = &RoomError{Code: "source_disabled", Stage: "admission", Outcome: "rejected"}
			return result, errors.New("cast receiver is disabled")
		}
	}

	resolvedLease := lease
	if op == "release" && resolvedLease == nil {
		before, err := room.Client.State(ctx)
		if err != nil {
			result.Error = roomFailure(err, "before_submit", "not_submitted")
			return result, err
		}
		if before.Source.Policy != nil && before.Source.Policy.Active != nil {
			ticket := before.Source.Policy.Active.Ticket
			resolvedLease = &ticket
		}
		if resolvedLease == nil {
			result.Error = &RoomError{Code: "no_active_lease", Stage: "before_submit", Outcome: "not_submitted"}
			return result, errors.New("no active source lease")
		}
	}
	if err := ctx.Err(); err != nil {
		result.Error = roomFailure(err, "before_submit", "not_submitted")
		return result, err
	}
	submitted, err := room.Client.SubmitSource(ctx, pairingclient.SourceCommandRequest{
		ID:        id,
		Operation: op,
		Source:    src,
		SessionID: sessionID,
		Takeover:  takeover,
		Lease:     resolvedLease,
		TimeoutMS: timeoutMS,
	})
	if err != nil {
		result.Error = roomFailure(err, "submit", "submission_unknown")
		return result, err
	}
	result.SourceCommand, result.Replayed = submitted.SourceCommand, submitted.Replayed
	if wait {
		var cmd control.SourceCommand
		cmd, err = room.Client.WaitSourceCommand(ctx, result.SourceCommand.ID, 15*time.Millisecond)
		if cmd.ID != "" {
			result.SourceCommand = cmd
		}
		if err != nil {
			result.Error = roomFailure(err, "wait", "command_known")
			return result, err
		}
	}
	after, err := room.Client.State(ctx)
	if err != nil {
		result.Error = roomFailure(err, "after_submit", "command_known")
		return result, err
	}
	result.State = s.injectSoftwareSettings(room.DeviceID, after)
	return result, nil
}

func (s *Server) handleRoomSource(w http.ResponseWriter, r *http.Request) {
	room, ok := s.byID[r.PathValue("device")]
	if !ok {
		writeProblem(w, http.StatusNotFound, "unknown room device_id")
		return
	}
	var req sourceRequest
	if err := decodeStrictBody(w, r, &req); err != nil {
		writeProblem(w, http.StatusBadRequest, err.Error())
		return
	}
	if !idPattern.MatchString(req.ID) {
		writeProblem(w, http.StatusBadRequest, "invalid source command id")
		return
	}
	if err := validateSource(req.Operation, req.Source, req.SessionID, req.Takeover, req.Lease, req.TimeoutMS); err != nil {
		writeProblem(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.applyRoomSource(r.Context(), room, req.ID, req.Operation, req.Source, req.SessionID, req.Takeover, req.Lease, req.TimeoutMS, req.Wait)
	if err != nil {
		writeJSON(w, roomErrorStatus(res.Error), res)
		return
	}
	status := http.StatusAccepted
	if req.Wait || res.Replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, res)
}

type groupSourceRequest struct {
	IDPrefix  string                  `json:"id_prefix"`
	Devices   []string                `json:"devices"`
	Operation control.SourceOperation `json:"operation"`
	Source    source.Source           `json:"source,omitempty"`
	SessionID string                  `json:"session_id,omitempty"`
	Takeover  *bool                   `json:"takeover,omitempty"`
	TimeoutMS int                     `json:"timeout_ms,omitempty"`
	Wait      bool                    `json:"wait,omitempty"`
}

func (s *Server) handleGroupSource(w http.ResponseWriter, r *http.Request) {
	var req groupSourceRequest
	if err := decodeStrictBody(w, r, &req); err != nil {
		writeProblem(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateSource(req.Operation, req.Source, req.SessionID, req.Takeover, nil, req.TimeoutMS); err != nil {
		writeProblem(w, http.StatusBadRequest, err.Error())
		return
	}
	targetRooms, status, err := s.groupRooms(req.Devices, req.IDPrefix)
	if err != nil {
		writeProblem(w, status, err.Error())
		return
	}
	results := parallelRooms(r.Context(), s.requestTimeout, targetRooms, func(ctx context.Context, room RoomConfig) SourceResponse {
		res, _ := s.applyRoomSource(ctx, room, req.IDPrefix+"-"+room.DeviceID, req.Operation, req.Source, req.SessionID, req.Takeover, nil, req.TimeoutMS, req.Wait)
		return res
	})
	partial := false
	for _, res := range results {
		partial = partial || res.Error != nil
	}
	writeJSON(w, http.StatusOK, GroupSourceResponse{
		Operation: req.Operation,
		Source:    req.Source,
		SessionID: req.SessionID,
		Results:   results,
		Partial:   partial,
	})
}

func decodeStrictBody(w http.ResponseWriter, r *http.Request, out any) error {
	return decodeStrictBodyLimit(w, r, out, maxBodyBytes)
}

// decodeStrictBodyLimit reads one bounded JSON object. Notification requests
// carry base64 audio, so they need a larger ceiling than a settings POST.
func decodeStrictBodyLimit(w http.ResponseWriter, r *http.Request, out any, limit int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return fmt.Errorf("request body exceeds the %d byte limit", limit)
		}
		return errors.New("request body exceeds limit or is unreadable")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return errors.New("invalid JSON request body")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("only one JSON object is accepted")
	}
	return nil
}

func writeProblem(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func (s *Server) handleListSounds(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"sounds": s.sounds.List(),
	})
}

func (s *Server) handleUploadSound(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxSoundFileSize+8192)
	if err := r.ParseMultipartForm(maxSoundFileSize); err != nil {
		writeProblem(w, http.StatusBadRequest, "file exceeds 2 MiB limit or malformed form")
		return
	}
	file, header, err := r.FormFile("sound")
	if err != nil {
		writeProblem(w, http.StatusBadRequest, "missing 'sound' form file field")
		return
	}
	defer file.Close()

	data, err := io.ReadAll(file)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, "failed reading upload body")
		return
	}
	format := header.Header.Get("Content-Type")
	if format == "" {
		format = "audio/wav"
	}
	if err := s.sounds.Save(header.Filename, format, data); err != nil {
		writeProblem(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"saved":  header.Filename,
		"size":   len(data),
		"format": format,
	})
}

func (s *Server) handleNotify(w http.ResponseWriter, r *http.Request) {
	var req NotifyRequest
	// Base64 audio for one notification is roughly 4/3 of the audio size, so the
	// body ceiling must cover maxSoundFileSize rather than the settings budget.
	if err := decodeStrictBodyLimit(w, r, &req, maxNotifyBodyBytes); err != nil {
		writeProblem(w, http.StatusBadRequest, err.Error())
		return
	}
	resolvedSound, resolvedAudio, audio, err := s.sounds.ResolveAudioPayload(&req, s.fetchAudio)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Event == "" {
		if req.Priority == 1 {
			req.Event = "siren"
		} else {
			req.Event = "doorbell"
		}
	}

	var tokenBytes [8]byte
	if _, err := io.ReadFull(rand.Reader, tokenBytes[:]); err != nil {
		writeProblem(w, http.StatusInternalServerError, "failed to allocate notification token")
		return
	}
	assetToken := hex.EncodeToString(tokenBytes[:])
	sessionID := fmt.Sprintf("notify-%s-%d", assetToken, req.Priority)

	targets := req.Devices
	if len(targets) == 0 {
		targets = make([]string, 0, len(s.rooms))
		for _, room := range s.rooms {
			targets = append(targets, room.DeviceID)
		}
	}

	results := make([]SourceResponse, 0, len(targets))
	for _, devID := range targets {
		room, ok := s.byID[devID]
		if !ok {
			results = append(results, SourceResponse{
				DeviceID: devID,
				Error:    &RoomError{Code: "device_not_found", Stage: "lookup", Outcome: "not_submitted"},
			})
			continue
		}
		// Upload the resolved audio first: the daemon plays what the notification
		// actually selected, so an unknown or custom sound cannot fall back to a
		// different chime.
		upCtx, upCancel := context.WithTimeout(r.Context(), s.requestTimeout)
		uploadErr := room.Client.PutAnnouncementAsset(upCtx, assetToken, audio)
		upCancel()
		if uploadErr != nil {
			results = append(results, SourceResponse{
				DeviceID: devID,
				Error:    &RoomError{Code: "announcement_asset_failed", Stage: "upload", Outcome: "not_submitted"},
			})
			continue
		}

		var randBytes [4]byte
		_, _ = io.ReadFull(rand.Reader, randBytes[:])
		reqID := fmt.Sprintf("notify-%s", hex.EncodeToString(randBytes[:]))

		ctx, cancel := context.WithTimeout(r.Context(), s.requestTimeout)
		// If the room has unobserved output state, reconcile it to verified idle first
		// so priority notifications and emergency sirens are admitted.
		curState, err := room.Client.State(ctx)
		if err == nil && (curState.Source.Policy == nil || !curState.Source.Policy.OutputKnown) {
			_, _ = s.applyRoomSource(ctx, room, reqID+"-rec", control.ReconcileSource, "", "", nil, nil, 2000, true)
		}

		takeover := true
		res, _ := s.applyRoomSource(ctx, room, reqID, control.SelectSource, source.Announcement, sessionID, &takeover, nil, 2000, true)
		cancel()
		results = append(results, res)
	}

	writeJSON(w, http.StatusOK, NotifyResponse{
		Event:         req.Event,
		Sound:         resolvedSound,
		Priority:      req.Priority,
		ResolvedAudio: resolvedAudio,
		Results:       results,
	})
}

type interruptRequest struct {
	Devices []string `json:"devices,omitempty"`
	All     bool     `json:"all,omitempty"`
}

func (s *Server) handleNotifyInterrupt(w http.ResponseWriter, r *http.Request) {
	var req interruptRequest
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		data, err := io.ReadAll(r.Body)
		if err != nil {
			writeProblem(w, http.StatusBadRequest, "request body exceeds limit or is unreadable")
			return
		}
		if len(data) > 0 {
			dec := json.NewDecoder(bytes.NewReader(data))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				writeProblem(w, http.StatusBadRequest, "malformed interrupt request payload")
				return
			}
			var extra any
			if err := dec.Decode(&extra); err != io.EOF {
				writeProblem(w, http.StatusBadRequest, "only one JSON object is accepted")
				return
			}
		}
	}

	var candidateRooms []RoomConfig
	if req.All || (len(req.Devices) == 1 && req.Devices[0] == "*") {
		candidateRooms = s.rooms
	} else if len(req.Devices) > 0 {
		for _, devID := range req.Devices {
			if room, ok := s.byID[devID]; ok {
				candidateRooms = append(candidateRooms, room)
			}
		}
	} else {
		writeProblem(w, http.StatusBadRequest, "target devices must be explicitly specified (or all: true)")
		return
	}

	results := make([]SourceResponse, 0, len(candidateRooms))
	for _, room := range candidateRooms {
		ctx, cancel := context.WithTimeout(r.Context(), s.requestTimeout)
		state, err := room.Client.State(ctx)
		cancel()
		if err != nil {
			continue
		}
		// Strictly only release rooms that currently have an active announcement or emergency notification!
		// Normal music playback in other rooms is never disturbed.
		hasActiveAnnouncement := (state.Source.Reported == string(source.Announcement)) ||
			(state.Source.Policy != nil && state.Source.Policy.Active != nil && state.Source.Policy.Active.Session.Source == source.Announcement)
		if !hasActiveAnnouncement {
			continue
		}

		var randBytes [4]byte
		_, _ = io.ReadFull(rand.Reader, randBytes[:])
		reqID := fmt.Sprintf("override-%s", hex.EncodeToString(randBytes[:]))

		ctx2, cancel2 := context.WithTimeout(r.Context(), s.requestTimeout)
		res, _ := s.applyRoomSource(ctx2, room, reqID, control.ReleaseSource, "", "", nil, nil, 2000, true)
		cancel2()
		results = append(results, res)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"interrupted": len(results) > 0,
		"results":     results,
	})
}
