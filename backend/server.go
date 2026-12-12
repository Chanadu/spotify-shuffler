package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"spotify-shuffler/frontend"
)

const (
	sessionCookie  = "shuffle_session"
	oauthCookie    = "shuffle_oauth_state"
	shuffleTimeout = 30 * time.Minute
)

var spotifyID = regexp.MustCompile(`^[A-Za-z0-9]{22}$`)

type appServer struct {
	cfg     config
	spotify *spotifyClient
	edit    sync.Mutex
	jobMu   sync.Mutex
	lastJob shuffleJob
}

type result struct {
	Stage  string `json:"stage"`
	Loaded int    `json:"loaded"`
	Total  *int   `json:"total,omitempty"`
	Tracks int    `json:"tracks,omitempty"`
	Error  string `json:"error,omitempty"`
	Code   string `json:"code,omitempty"`
}

type shuffleJob struct {
	id, playlistID string
	progress       result
}

func (a *appServer) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+a.cfg.prefix+"/{$}", frontend.ServeApp)
	mux.HandleFunc("GET "+a.cfg.prefix+"/assets/{asset}", frontend.ServeAsset)
	mux.HandleFunc("GET "+a.cfg.prefix+"/api/session", a.session)
	mux.HandleFunc("POST "+a.cfg.prefix+"/api/session", a.signIn)
	mux.HandleFunc("GET "+a.cfg.prefix+"/auth/login", a.ownerOnly(a.login))
	mux.HandleFunc("GET "+a.cfg.prefix+"/auth/callback", a.ownerOnly(a.callback))
	mux.HandleFunc("GET "+a.cfg.prefix+"/api/playlists", a.ownerOnly(a.playlists))
	mux.HandleFunc("POST "+a.cfg.prefix+"/api/shortcut", a.ownerOnly(a.shortcut))
	mux.HandleFunc("POST "+a.cfg.prefix+"/shuffle", a.shuffle)
	mux.HandleFunc("GET "+a.cfg.prefix+"/shuffle/status/{job}", a.shuffleStatus)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		timeout := 2 * time.Minute
		if r.Method == http.MethodPost && r.URL.Path == a.cfg.prefix+"/shuffle" {
			timeout = shuffleTimeout
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
}

func jsonResponse(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func fail(w http.ResponseWriter, status int, code, message string) {
	jsonResponse(w, status, result{Stage: "error", Code: code, Error: message})
}

func writeUpstreamError(w http.ResponseWriter, err error) {
	status, response := upstreamFailure(err)
	jsonResponse(w, status, response)
}

func readJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "application/json" {
		fail(w, http.StatusUnsupportedMediaType, "invalid_request", "Use Content-Type: application/json.")
		return false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if decoder.Decode(dst) != nil || decoder.Decode(new(any)) != io.EOF {
		fail(w, http.StatusBadRequest, "invalid_request", "Invalid JSON request.")
		return false
	}
	return true
}

func (a *appServer) sign(value string) string {
	mac := hmac.New(sha256.New, []byte(a.cfg.ownerKey))
	_, _ = mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil))
}

func sameSecret(left, right string) bool {
	l, r := sha256.Sum256([]byte(left)), sha256.Sum256([]byte(right))
	return hmac.Equal(l[:], r[:])
}

func (a *appServer) setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: a.cfg.prefix + "/", HttpOnly: true,
		Secure: a.cfg.secure, SameSite: http.SameSiteLaxMode, MaxAge: maxAge,
	})
}

func (a *appServer) signedIn(r *http.Request) bool {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	expiry, signature, ok := strings.Cut(cookie.Value, ".")
	unix, err := strconv.ParseInt(expiry, 10, 64)
	return ok && err == nil && time.Now().Unix() < unix && sameSecret(signature, a.sign("session:"+expiry))
}

func (a *appServer) ownerOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.signedIn(r) {
			fail(w, http.StatusUnauthorized, "owner_required", "Enter the owner key on the setup page.")
			return
		}
		next(w, r)
	}
}

func (a *appServer) session(w http.ResponseWriter, r *http.Request) {
	if !a.signedIn(r) {
		jsonResponse(w, http.StatusOK, map[string]bool{"signed_in": false, "connected": false})
		return
	}
	_, err := a.spotify.accessToken(r.Context(), "")
	if err != nil && !errors.Is(err, errDisconnected) {
		writeUpstreamError(w, err)
		return
	}
	jsonResponse(w, http.StatusOK, map[string]bool{"signed_in": true, "connected": err == nil})
}

func (a *appServer) signIn(w http.ResponseWriter, r *http.Request) {
	var body struct {
		OwnerKey string `json:"owner_key"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	if !sameSecret(body.OwnerKey, a.cfg.ownerKey) {
		fail(w, http.StatusUnauthorized, "invalid_owner_key", "Owner key is incorrect.")
		return
	}
	const lifetime = 30 * 24 * time.Hour
	expiry := strconv.FormatInt(time.Now().Add(lifetime).Unix(), 10)
	a.setCookie(w, sessionCookie, expiry+"."+a.sign("session:"+expiry), int(lifetime/time.Second))
	w.WriteHeader(http.StatusNoContent)
}

func (a *appServer) login(w http.ResponseWriter, r *http.Request) {
	state := rand.Text()
	a.setCookie(w, oauthCookie, state, 600)
	http.Redirect(w, r, a.spotify.oauthConfig().AuthCodeURL(state), http.StatusFound)
}

func (a *appServer) callback(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	state, err := r.Cookie(oauthCookie)
	if err != nil || query.Get("state") == "" || !sameSecret(state.Value, query.Get("state")) {
		fail(w, http.StatusBadRequest, "invalid_oauth_state", "Start Spotify connection again from the setup page.")
		return
	}
	a.setCookie(w, oauthCookie, "", -1)
	if query.Get("error") != "" || query.Get("code") == "" {
		fail(w, http.StatusBadRequest, "authorization_declined", "Spotify connection was declined or expired.")
		return
	}
	if !a.edit.TryLock() {
		fail(w, http.StatusConflict, "shuffle_running", "Wait for the current shuffle, then reconnect Spotify.")
		return
	}
	defer a.edit.Unlock()
	if err := a.spotify.connect(r.Context(), query.Get("code")); err != nil {
		writeUpstreamError(w, err)
		return
	}
	http.Redirect(w, r, a.cfg.prefix+"/", http.StatusSeeOther)
}

func (a *appServer) playlists(w http.ResponseWriter, r *http.Request) {
	rows, err := a.spotify.library(r.Context())
	if err != nil {
		writeUpstreamError(w, err)
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"playlists": rows})
}

func playlistID(w http.ResponseWriter, r *http.Request) (string, bool) {
	var body struct {
		PlaylistID string `json:"playlist_id"`
	}
	if !readJSON(w, r, &body) {
		return "", false
	}
	if !spotifyID.MatchString(body.PlaylistID) {
		fail(w, http.StatusBadRequest, "invalid_playlist_id", "Select a valid Spotify playlist.")
		return "", false
	}
	return body.PlaylistID, true
}

func (a *appServer) shortcut(w http.ResponseWriter, r *http.Request) {
	id, ok := playlistID(w, r)
	if !ok {
		return
	}
	jsonResponse(w, http.StatusOK, map[string]string{
		"url": a.cfg.base + "/shuffle", "method": http.MethodPost, "playlist_id": id,
		"authorization": "Bearer " + a.sign("reorder-shortcut:"+id),
		"prefer":        "respond-async",
	})
}

func (a *appServer) canShuffle(r *http.Request, id string) bool {
	if a.signedIn(r) {
		return true
	}
	scheme, key, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	return strings.EqualFold(scheme, "Bearer") && sameSecret(key, a.sign("reorder-shortcut:"+id))
}

func (a *appServer) shuffle(w http.ResponseWriter, r *http.Request) {
	id, ok := playlistID(w, r)
	if !ok {
		return
	}
	if !a.canShuffle(r, id) {
		fail(w, http.StatusUnauthorized, "unauthorized", "Sign in on the setup page or use this playlist’s shortcut key.")
		return
	}
	if !a.edit.TryLock() {
		fail(w, http.StatusConflict, "shuffle_running", "A shuffle is already running. Try again when it finishes.")
		return
	}
	if r.Header.Get("Prefer") == "respond-async" {
		a.startShuffleJob(w, id)
		return
	}
	defer a.edit.Unlock()

	stream := r.Header.Get("Accept") == "application/x-ndjson"
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Now().Add(shuffleTimeout + 5*time.Second))
	report := func(result) error { return nil }
	if stream {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("X-Accel-Buffering", "no")
		encoder := json.NewEncoder(w)
		report = func(update result) error {
			if err := encoder.Encode(update); err != nil {
				return err
			}
			return controller.Flush()
		}
		if err := report(result{Stage: "reading"}); err != nil {
			return
		}
	}
	status, response := a.runShuffle(r.Context(), id, report)
	if stream {
		_ = report(response)
		return
	}
	jsonResponse(w, status, response)
}

func (a *appServer) runShuffle(ctx context.Context, id string, report func(result) error) (int, result) {
	progress, err := a.spotify.shuffle(ctx, id, report)
	if err == nil {
		return http.StatusOK, progress
	}
	status, response := upstreamFailure(err)
	response.Loaded, response.Total = progress.Loaded, progress.Total
	if progress.Total != nil {
		response.Error += " Any moves Spotify saved before the interruption remain applied."
	}
	return status, response
}

func (a *appServer) startShuffleJob(w http.ResponseWriter, playlistID string) {
	job := shuffleJob{id: rand.Text(), playlistID: playlistID, progress: result{Stage: "reading"}}
	a.jobMu.Lock()
	a.lastJob = job
	a.jobMu.Unlock()
	go func() {
		defer a.edit.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), shuffleTimeout)
		defer cancel()
		publish := func(progress result) error {
			a.jobMu.Lock()
			a.lastJob.progress = progress
			a.jobMu.Unlock()
			return nil
		}
		_, response := a.runShuffle(ctx, playlistID, publish)
		_ = publish(response)
	}()
	statusURL := a.cfg.base + "/shuffle/status/" + job.id
	w.Header().Set("Preference-Applied", "respond-async")
	w.Header().Set("Location", statusURL)
	jsonResponse(w, http.StatusAccepted, map[string]string{"stage": "accepted", "status_url": statusURL})
}

func (a *appServer) shuffleStatus(w http.ResponseWriter, r *http.Request) {
	a.jobMu.Lock()
	job := a.lastJob
	a.jobMu.Unlock()
	if job.id == "" || job.id != r.PathValue("job") || !a.canShuffle(r, job.playlistID) {
		fail(w, http.StatusNotFound, "shuffle_not_found", "Shuffle status is available for the most recent background run.")
		return
	}
	jsonResponse(w, http.StatusOK, job.progress)
}

type shuffleError struct {
	status  int
	code    string
	message string
}

func (e *shuffleError) Error() string { return e.message }

func upstreamFailure(err error) (int, result) {
	status := http.StatusBadGateway
	response := result{Stage: "error", Code: "spotify_error", Error: "Spotify request failed. Try again."}
	var known *shuffleError
	switch {
	case errors.As(err, &known):
		status, response.Code, response.Error = known.status, known.code, known.message
	case errors.Is(err, errDisconnected) || hasStatus(err, http.StatusUnauthorized):
		status, response.Code, response.Error = http.StatusConflict, "spotify_disconnected", errDisconnected.Error()
	case hasStatus(err, http.StatusTooManyRequests):
		status, response.Code, response.Error = http.StatusTooManyRequests, "spotify_rate_limit", "Spotify is rate limiting requests. Try again shortly."
	case errors.Is(err, context.DeadlineExceeded):
		status, response.Code, response.Error = http.StatusGatewayTimeout, "spotify_timeout", "Spotify took too long. Try again."
	case !errors.Is(err, context.Canceled):
		log.Printf("Spotify operation: %v", err)
	}
	return status, response
}
