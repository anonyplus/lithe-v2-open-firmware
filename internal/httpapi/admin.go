package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"speakerplatform/internal/control"
)

func requireAdmin(w http.ResponseWriter, r *http.Request, engine *control.Engine, problem func(http.ResponseWriter, int, string)) bool {
	if engine.VerifyAdminToken(r.Header.Get("X-Admin-Token")) {
		return true
	}
	problem(w, http.StatusForbidden, "admin mode required")
	return false
}

func decodeStrictObject(w http.ResponseWriter, r *http.Request, dst any, invalidMsg string, problem func(http.ResponseWriter, int, string)) bool {
	if r.Header.Get("Content-Type") != "application/json" {
		problem(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		problem(w, http.StatusBadRequest, invalidMsg)
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		problem(w, http.StatusBadRequest, "only one JSON object is accepted")
		return false
	}
	return true
}

func mapAdminErrorStatus(w http.ResponseWriter, err error) int {
	switch {
	case errors.Is(err, control.ErrClosed):
		return http.StatusServiceUnavailable
	case errors.Is(err, control.ErrAdminCooldown):
		w.Header().Set("Retry-After", "30")
		return http.StatusTooManyRequests
	case errors.Is(err, control.ErrAdminUnauthorized):
		return http.StatusForbidden
	case errors.Is(err, control.ErrAdminBadPassword), errors.Is(err, control.ErrAdminNotConfigured):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

func registerAdminHandlers(mux *http.ServeMux, engine *control.Engine, write func(http.ResponseWriter, int, any), problem func(http.ResponseWriter, int, string)) {
	mux.HandleFunc("GET /v1/admin/status", func(w http.ResponseWriter, r *http.Request) {
		write(w, http.StatusOK, engine.AdminStatus(r.Header.Get("X-Admin-Token")))
	})

	mux.HandleFunc("POST /v1/admin/password", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CurrentPassword string `json:"current_password"`
			NewPassword     string `json:"new_password"`
			DisableSSH      *bool  `json:"disable_ssh"`
		}
		if !decodeStrictObject(w, r, &body, "invalid admin password JSON", problem) {
			return
		}
		tok, exp, st, err := engine.SetAdminPassword(body.CurrentPassword, body.NewPassword, body.DisableSSH)
		if err != nil {
			problem(w, mapAdminErrorStatus(w, err), err.Error())
			return
		}
		write(w, http.StatusOK, map[string]any{
			"password_set":   true,
			"admin_token":    tok,
			"expires_at":     exp,
			"ssh_enabled":    st.SSHEnabled,
			"ssh_running":    st.SSHRunning,
			"admin_unlocked": true,
		})
	})

	mux.HandleFunc("POST /v1/admin/unlock", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Password string `json:"password"`
		}
		if !decodeStrictObject(w, r, &body, "invalid admin unlock JSON", problem) {
			return
		}
		tok, exp, err := engine.UnlockAdmin(body.Password)
		if err != nil {
			problem(w, mapAdminErrorStatus(w, err), err.Error())
			return
		}
		write(w, http.StatusOK, map[string]any{
			"admin_token":    tok,
			"expires_at":     exp,
			"admin_unlocked": true,
		})
	})

	mux.HandleFunc("POST /v1/admin/lock", func(w http.ResponseWriter, r *http.Request) {
		if !requireAdmin(w, r, engine, problem) {
			return
		}
		if r.ContentLength != 0 {
			var body struct{}
			if !decodeStrictObject(w, r, &body, "invalid admin lock JSON", problem) {
				return
			}
		}
		engine.LockAdmin(r.Header.Get("X-Admin-Token"))
		write(w, http.StatusOK, map[string]any{
			"admin_unlocked": false,
		})
	})

	mux.HandleFunc("POST /v1/admin/ssh", func(w http.ResponseWriter, r *http.Request) {
		if !requireAdmin(w, r, engine, problem) {
			return
		}
		var body struct {
			Enabled *bool `json:"enabled"`
		}
		if !decodeStrictObject(w, r, &body, "invalid ssh toggle JSON", problem) {
			return
		}
		if body.Enabled == nil {
			problem(w, http.StatusBadRequest, "enabled boolean is required")
			return
		}
		st, err := engine.SetSSHEnabled(*body.Enabled)
		if err != nil {
			problem(w, mapAdminErrorStatus(w, err), err.Error())
			return
		}
		write(w, http.StatusOK, st)
	})
}
