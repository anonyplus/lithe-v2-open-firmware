package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"speakerplatform/internal/control"
)

func registerSourceCommands(mux *http.ServeMux, engine *control.Engine, write func(http.ResponseWriter, int, any), problem func(http.ResponseWriter, int, string)) {
	mux.HandleFunc("POST /v1/source-commands", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/json" {
			problem(w, 415, "Content-Type must be application/json")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		var body struct {
			ID        string                  `json:"id"`
			Operation control.SourceOperation `json:"operation"`
			Source    json.RawMessage         `json:"source"`
			Session   json.RawMessage         `json:"session_id"`
			Takeover  json.RawMessage         `json:"takeover"`
			Lease     json.RawMessage         `json:"lease"`
			Timeout   json.RawMessage         `json:"timeout_ms"`
		}
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if decoder.Decode(&body) != nil {
			problem(w, 400, "invalid source command JSON")
			return
		}
		var extra any
		if decoder.Decode(&extra) != io.EOF {
			problem(w, 400, "only one JSON object is accepted")
			return
		}
		request := control.SourceRequest{ID: body.ID, Operation: body.Operation, Timeout: 5 * time.Second}
		timeout := 5000
		if len(body.Timeout) != 0 && (string(body.Timeout) == "null" || json.Unmarshal(body.Timeout, &timeout) != nil) {
			problem(w, 400, "timeout_ms requires an integer")
			return
		}
		if timeout < 50 || timeout > 15000 {
			problem(w, 400, "source timeout must be 50-15000 ms")
			return
		}
		request.Timeout = time.Duration(timeout) * time.Millisecond
		switch body.Operation {
		case control.SelectSource:
			if len(body.Source) == 0 || len(body.Session) == 0 || len(body.Lease) != 0 || string(body.Source) == "null" || string(body.Session) == "null" || json.Unmarshal(body.Source, &request.Source) != nil || json.Unmarshal(body.Session, &request.SessionID) != nil {
				problem(w, 400, "select requires source/session_id and no lease")
				return
			}
			if len(body.Takeover) != 0 && (string(body.Takeover) == "null" || json.Unmarshal(body.Takeover, &request.Takeover) != nil) {
				problem(w, 400, "takeover requires a Boolean")
				return
			}
		case control.ReleaseSource:
			if len(body.Lease) == 0 || len(body.Source) != 0 || len(body.Session) != 0 || len(body.Takeover) != 0 {
				problem(w, 400, "release requires only lease and optional timeout")
				return
			}
			leaseDecoder := json.NewDecoder(bytes.NewReader(body.Lease))
			leaseDecoder.DisallowUnknownFields()
			if leaseDecoder.Decode(&request.Lease) != nil {
				problem(w, 400, "invalid lease")
				return
			}
		case control.ReconcileSource:
			if len(body.Source) != 0 || len(body.Session) != 0 || len(body.Takeover) != 0 || len(body.Lease) != 0 {
				problem(w, 400, "reconcile accepts no source/session/takeover/lease")
				return
			}
		default:
			problem(w, 400, "unsupported source operation")
			return
		}
		command, replayed, err := engine.SubmitSource(request)
		if err != nil {
			status := 400
			switch {
			case errors.Is(err, control.ErrSourceUnavailable), errors.Is(err, control.ErrClosed):
				status = 503
			case errors.Is(err, control.ErrConflict):
				status = 409
			case errors.Is(err, control.ErrBusy):
				status = 429
			}
			problem(w, status, err.Error())
			return
		}
		status := 202
		if replayed {
			status = 200
		}
		write(w, status, map[string]any{"source_command": command, "replayed": replayed})
	})
	mux.HandleFunc("GET /v1/source-commands/{id}", func(w http.ResponseWriter, r *http.Request) {
		command, ok := engine.SourceCommand(r.PathValue("id"))
		if !ok {
			problem(w, 404, "unknown or evicted source request id")
			return
		}
		write(w, 200, command)
	})
}
