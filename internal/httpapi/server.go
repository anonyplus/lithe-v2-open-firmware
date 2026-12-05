// Package httpapi exposes a loopback-only foundation API and SSE event stream.
package httpapi

import (
	"crypto/subtle"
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
	"speakerplatform/internal/legacy"
	"speakerplatform/internal/releaseinfo"
)

func ValidateListen(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return errors.New("this prototype only binds an explicit loopback IP")
	}
	return nil
}

// ValidateLANListen restricts TLS pairing to an explicit private or loopback IP.
func ValidateLANListen(address string) error {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsPrivate() && !ip.IsLoopback() {
		return errors.New("LAN pairing requires an explicit private or loopback IP; wildcard and public addresses are refused")
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return errors.New("LAN pairing requires a numeric port between 0 and 65535")
	}
	return nil
}

// Authenticate decides whether a request may use the API. Returning false
// refuses the request with 401. Implementations must not trust identity claims
// supplied by the client; both the development token and pairing tokens compare
// a presented secret against local state instead.
type Authenticate func(r *http.Request) (principal string, ok bool)

// Handler serves the foundation API with one static development bearer token.
func Handler(engine *control.Engine, token string) (http.Handler, error) {
	if len(token) < 32 {
		return nil, errors.New("a bearer token of at least 32 characters is required")
	}
	return HandlerWithAuthenticator(engine, func(r *http.Request) (string, bool) {
		provided, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(provided), []byte(token)) != 1 {
			return "", false
		}
		return "development-token", true
	})
}

// HandlerWithAuthenticator serves the same API with a caller-supplied admission
// function, so a pairing token store can replace the single development token.
// Every path except /healthz requires admission.
func HandlerWithAuthenticator(engine *control.Engine, authenticate Authenticate) (http.Handler, error) {
	if engine == nil {
		return nil, errors.New("a control engine is required")
	}
	if authenticate == nil {
		return nil, errors.New("an authenticate function is required")
	}
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, status int, value any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(value)
	}
	problem := func(w http.ResponseWriter, status int, message string) {
		write(w, status, map[string]string{"error": message})
	}
	registerSourceCommands(mux, engine, write, problem)
	registerAnnouncementAssets(mux, engine, write, problem)
	registerNetworkHandlers(mux, engine, write, problem)
	registerAdminHandlers(mux, engine, write, problem)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		state := engine.Snapshot()
		write(w, 200, map[string]any{"backend": state.Backend, "hardware_connected": state.HardwareConnected})
	})
	mux.HandleFunc("GET /v1/state", func(w http.ResponseWriter, r *http.Request) { write(w, 200, engine.Snapshot()) })
	mux.HandleFunc("GET /v1/schema", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/schema+json")
		_, _ = w.Write(schemaJSON)
	})
	mux.HandleFunc("GET /v1/capabilities", func(w http.ResponseWriter, r *http.Request) {
		state := engine.Snapshot()
		fingerprint := ""
		if state.Backend == "uart" {
			fingerprint = releaseinfo.InstalledFingerprint()
		}
		write(w, 200, map[string]any{"api_version": control.APIVersion, "schema_version": control.SchemaVersion, "schema_url": "/v1/schema", "backend": state.Backend, "hardware_connected": state.HardwareConnected, "fields": legacy.Fields(), "software_fields": control.SoftwareFields(), "runtime_fingerprint": fingerprint, "recovery_actions": []string{}, "event_transport": "sse", "source_control": engine.SourceCapability()})
	})
	mux.HandleFunc("POST /v1/commands", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/json" {
			problem(w, 415, "Content-Type must be application/json")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		var body struct {
			ID        string          `json:"id"`
			Field     string          `json:"field"`
			Value     json.RawMessage `json:"value"`
			TimeoutMS json.RawMessage `json:"timeout_ms"`
		}
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil {
			problem(w, 400, "invalid command JSON")
			return
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			problem(w, 400, "only one JSON object is accepted")
			return
		}
		if (body.Field == "airplay_auth_enabled" || body.Field == "bluetooth_pin_enabled") &&
			!requireAdmin(w, r, engine, problem) {
			return
		}
		value := 0
		if control.IsSoftwareField(body.Field) {
			if len(body.Value) == 0 || string(body.Value) == "null" {
				problem(w, 400, "this field requires a Boolean")
				return
			}
			var b bool
			if json.Unmarshal(body.Value, &b) == nil {
				if b {
					value = 1
				}
			} else {
				var n int
				if json.Unmarshal(body.Value, &n) != nil || (n != 0 && n != 1) {
					problem(w, 400, "this field requires a Boolean")
					return
				}
				value = n
			}
		} else if control.IsSoftwareNumberField(body.Field) {
			spec := control.SoftwareFields()[body.Field]
			if len(body.Value) == 0 || string(body.Value) == "null" || json.Unmarshal(body.Value, &value) != nil || value < spec.Minimum || value > spec.Maximum {
				problem(w, 400, fmt.Sprintf("%s requires an integer %d to %d", body.Field, spec.Minimum, spec.Maximum))
				return
			}
		} else {
			spec, ok := legacy.Fields()[body.Field]
			if !ok {
				problem(w, 400, "unsupported field")
				return
			}
			if spec.Kind == "bool" {
				var b bool
				if len(body.Value) == 0 || string(body.Value) == "null" || json.Unmarshal(body.Value, &b) != nil {
					problem(w, 400, "this field requires a Boolean")
					return
				}
				if b {
					value = 1
				}
			} else {
				if len(body.Value) == 0 || string(body.Value) == "null" || json.Unmarshal(body.Value, &value) != nil {
					problem(w, 400, "this field requires an integer")
					return
				}
			}
		}
		timeoutMS := 1000
		if len(body.TimeoutMS) != 0 {
			if string(body.TimeoutMS) == "null" || json.Unmarshal(body.TimeoutMS, &timeoutMS) != nil {
				problem(w, 400, "timeout_ms requires an integer")
				return
			}
		}
		if timeoutMS < 50 || timeoutMS > 5000 {
			problem(w, 400, "timeout_ms must be between 50 and 5000")
			return
		}
		command, replayed, err := engine.Submit(body.ID, body.Field, value, time.Duration(timeoutMS)*time.Millisecond)
		if err != nil {
			status := 400
			if errors.Is(err, control.ErrConflict) {
				status = 409
			}
			if errors.Is(err, control.ErrBusy) {
				status = 429
			}
			if errors.Is(err, control.ErrClosed) {
				status = 503
			}
			problem(w, status, err.Error())
			return
		}
		status := 202
		if replayed {
			status = 200
		}
		write(w, status, map[string]any{"command": command, "replayed": replayed})
	})
	mux.HandleFunc("GET /v1/commands/{id}", func(w http.ResponseWriter, r *http.Request) {
		c, ok := engine.Command(r.PathValue("id"))
		if !ok {
			problem(w, 404, "unknown or evicted request id")
			return
		}
		write(w, 200, c)
	})
	mux.HandleFunc("POST /v1/airplay/password", func(w http.ResponseWriter, r *http.Request) {
		if !requireAdmin(w, r, engine, problem) {
			return
		}
		if r.Header.Get("Content-Type") != "application/json" {
			problem(w, 415, "Content-Type must be application/json")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1024)
		var body struct {
			Password string `json:"password"`
		}
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil {
			problem(w, 400, "invalid airplay password JSON")
			return
		}
		var extra any
		if decoder.Decode(&extra) != io.EOF {
			problem(w, 400, "only one JSON object is accepted")
			return
		}
		if err := engine.SetAirPlayPassword(body.Password); err != nil {
			status := 400
			if errors.Is(err, control.ErrClosed) {
				status = 503
			}
			problem(w, status, err.Error())
			return
		}
		write(w, 200, map[string]any{"airplay_password_set": true})
	})
	mux.HandleFunc("POST /v1/bluetooth/pin", func(w http.ResponseWriter, r *http.Request) {
		if !requireAdmin(w, r, engine, problem) {
			return
		}
		if r.Header.Get("Content-Type") != "application/json" {
			problem(w, 415, "Content-Type must be application/json")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1024)
		var body struct {
			Pin string `json:"pin"`
		}
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil {
			problem(w, 400, "invalid bluetooth PIN JSON")
			return
		}
		var extra any
		if decoder.Decode(&extra) != io.EOF {
			problem(w, 400, "only one JSON object is accepted")
			return
		}
		if err := engine.SetBluetoothPIN(body.Pin); err != nil {
			status := 400
			if errors.Is(err, control.ErrClosed) {
				status = 503
			}
			problem(w, status, err.Error())
			return
		}
		write(w, 200, map[string]any{"bluetooth_pin_set": true})
	})
	mux.HandleFunc("GET /v1/events", func(w http.ResponseWriter, r *http.Request) {
		events, cancel, err := engine.Subscribe()
		if err != nil {
			problem(w, 503, "event capacity unavailable")
			return
		}
		defer cancel()
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Accel-Buffering", "no")
		rc := http.NewResponseController(w)
		ping := time.NewTicker(15 * time.Second)
		defer ping.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case event, ok := <-events:
				if !ok {
					return
				}
				if _, ok := authenticate(r); !ok {
					return // revocation/expiry also applies to established streams
				}
				data, err := json.Marshal(event)
				if err != nil {
					return
				}
				_ = rc.SetWriteDeadline(time.Now().Add(5 * time.Second))
				if _, err = fmt.Fprintf(w, "id: %s:%d\nevent: %s\ndata: %s\n\n", event.Snapshot.BootID, event.Snapshot.Revision, event.Type, data); err != nil {
					return
				}
				if rc.Flush() != nil {
					return
				}
			case <-ping.C:
				if _, ok := authenticate(r); !ok {
					return
				}
				_ = rc.SetWriteDeadline(time.Now().Add(5 * time.Second))
				if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
					return
				}
				if rc.Flush() != nil {
					return
				}
			}
		}
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		// Native local clients only. No browser cross-origin trust is implied.
		if r.Header.Get("Origin") != "" {
			problem(w, 403, "browser origins are not enabled in this prototype")
			return
		}
		if r.URL.Path != "/healthz" {
			if _, ok := authenticate(r); !ok {
				w.Header().Set("WWW-Authenticate", "Bearer")
				problem(w, 401, "authentication required")
				return
			}
		}
		// Consume a bounded unknown-route body before returning 404/405. On
		// Windows, closing an unread body can reset the connection before a
		// client receives the error. Preserve the mux's routing/method status.
		if _, pattern := mux.Handler(r); pattern == "" && r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, 4096)
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				status := http.StatusBadRequest
				var tooLarge *http.MaxBytesError
				if errors.As(err, &tooLarge) {
					status = http.StatusRequestEntityTooLarge
				}
				problem(w, status, "unsupported request body exceeds the input budget or is incomplete")
				return
			}
		}
		mux.ServeHTTP(w, r)
	}), nil
}
