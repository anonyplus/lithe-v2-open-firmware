package httpapi

import (
	"errors"
	"io"
	"net/http"
	"time"

	"speakerplatform/internal/control"
)

// registerAnnouncementAssets serves the notification-audio route.
//
// The control plane resolves one notification's audio (a stored chime, uploaded
// bytes or a fetched URL) and registers exactly those bytes under an opaque
// token. A later source select names that token in its session id, so the daemon
// plays the audio that was chosen instead of guessing from a sound name.
func registerAnnouncementAssets(mux *http.ServeMux, engine *control.Engine, write func(http.ResponseWriter, int, any), problem func(http.ResponseWriter, int, string)) {
	mux.HandleFunc("PUT /v1/announcements/assets/{token}", func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(30 * time.Second))
		mediaType := r.Header.Get("Content-Type")
		if mediaType != "audio/wav" && mediaType != "audio/x-wav" && mediaType != "application/octet-stream" {
			problem(w, 415, "Content-Type must be audio/wav")
			return
		}
		body := http.MaxBytesReader(w, r.Body, control.MaxAnnouncementAssetBytes)
		data, err := io.ReadAll(body)
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				problem(w, 413, "announcement audio exceeds the size limit")
				return
			}
			problem(w, 400, "announcement audio could not be read")
			return
		}
		if err := engine.PutAnnouncementAsset(r.PathValue("token"), data); err != nil {
			status := 400
			switch {
			case errors.Is(err, control.ErrAnnouncementUnavailable), errors.Is(err, control.ErrClosed):
				status = 503
			case errors.Is(err, control.ErrAnnouncementAsset):
				status = 400
			}
			problem(w, status, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
