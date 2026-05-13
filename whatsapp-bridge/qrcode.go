package main

// QR code state for browser-side WhatsApp linking.
//
// whatsmeow emits QR pairing codes on a channel. Historically the bridge
// rendered them as terminal output, which is fine when the user runs
// `go run .` but useless when the bridge runs in Docker. We mirror the
// latest code to an atomic var that the admin UI polls and renders as a
// PNG. This keeps Docker users from needing terminal access at all.
//
// Connection state (loggedIn) is also stored here so the admin UI knows
// whether to show the QR or hide it.

import (
	"image/png"
	"net/http"
	"sync"
	"time"

	"rsc.io/qr"
)

type qrState struct {
	mu        sync.RWMutex
	code      string
	updatedAt time.Time
	loggedIn  bool
}

var globalQR = &qrState{}

// SetQR records a fresh pairing code from whatsmeow's QR channel.
func (s *qrState) SetQR(code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.code = code
	s.updatedAt = time.Now()
	s.loggedIn = false
}

// MarkLoggedIn clears any pending QR and flips loggedIn to true.
func (s *qrState) MarkLoggedIn() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.code = ""
	s.loggedIn = true
	s.updatedAt = time.Now()
}

// MarkLoggedOut flips loggedIn to false. Used on events.LoggedOut.
func (s *qrState) MarkLoggedOut() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loggedIn = false
	s.updatedAt = time.Now()
}

func (s *qrState) Snapshot() (code string, loggedIn bool, updatedAt time.Time) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.code, s.loggedIn, s.updatedAt
}

// QRPNGHandler renders the latest QR as a PNG. Returns 204 if logged in,
// 404 if no QR available yet. Cached headers set short so the browser
// re-fetches when the code rotates.
func QRPNGHandler(w http.ResponseWriter, r *http.Request) {
	code, loggedIn, _ := globalQR.Snapshot()
	if loggedIn {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if code == "" {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNotFound)
		return
	}
	c, err := qr.Encode(code, qr.L)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	if err := png.Encode(w, c.Image()); err != nil {
		// Already partly written; nothing else we can do.
		return
	}
}

// QRStatusHandler returns JSON describing the current pairing state.
func QRStatusHandler(w http.ResponseWriter, r *http.Request) {
	code, loggedIn, updatedAt := globalQR.Snapshot()
	resp := map[string]interface{}{
		"logged_in": loggedIn,
		"has_qr":    code != "",
	}
	if !updatedAt.IsZero() {
		resp["updated_at"] = updatedAt.UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, resp)
}
