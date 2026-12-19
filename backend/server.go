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
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"spotify-shuffler/frontend"
)

const (
	sessionCookie    = "shuffle_session"
	oauthCookie      = "shuffle_oauth_state"
	shuffleTimeout   = 30 * time.Minute
	playlistsTimeout = 18 * time.Second
)

var spotifyID = regexp.MustCompile(`^[A-Za-z0-9]{22}$`)

type appServer struct {
	accounts sync.Map // account key to *appServer, on the root server only
	prefix   string   // credential prefix, empty for the original account
	cfg      config
	spotify  *spotifyClient
	edit     sync.Mutex
	jobMu    sync.Mutex
	lastJob  shuffleJob
}

type result struct {
	Stage                string    `json:"stage"`
	Loaded               int       `json:"loaded"`
	Total                *int      `json:"total,omitempty"`
	Tracks               int       `json:"tracks,omitempty"`
	CopyPlaylistID       string    `json:"copy_playlist_id,omitempty"`
	BackupPlaylistID     string    `json:"backup_playlist_id,omitempty"`
	BackupReused         bool      `json:"backup_reused,omitempty"`
	BackupUpdated        bool      `json:"backup_updated,omitempty"`
	BackupCleanupPending bool      `json:"backup_cleanup_pending,omitempty"`
	RecoveryPending      bool      `json:"recovery_pending,omitempty"`
	StartedAt            time.Time `json:"started_at,omitzero"`
	CompletedAt          time.Time `json:"completed_at,omitzero"`
	Error                string    `json:"error,omitempty"`
	Code                 string    `json:"code,omitempty"`
	backupVerified       bool
	sourceMayHaveChanged bool
}

type shuffleMode int

const (
	reorderOriginal shuffleMode = iota
	makeShuffledCopy
	fastReorderOriginal
)

type shuffleJob struct {
	id, playlistID string
	startedAt      time.Time
	progress       result
	cancel         context.CancelFunc
	mode           shuffleMode
}

func (a *appServer) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+a.cfg.prefix+"/{$}", frontend.ServeApp)
	mux.HandleFunc("GET "+a.cfg.prefix+"/sw.js", frontend.ServeWorker)
	mux.HandleFunc("GET "+a.cfg.prefix+"/assets/{asset}", frontend.ServeAsset)
	mux.HandleFunc("GET "+a.cfg.prefix+"/auth/login", a.login)
	mux.HandleFunc("GET "+a.cfg.prefix+"/auth/ios", func(w http.ResponseWriter, r *http.Request) {
		jsonResponse(w, http.StatusOK, map[string]string{"client_id": a.cfg.clientID})
	})
	mux.HandleFunc("POST "+a.cfg.prefix+"/auth/ios", a.iosLogin)
	mux.HandleFunc("GET "+a.cfg.prefix+"/auth/callback", a.callback)
	mux.HandleFunc("POST "+a.cfg.prefix+"/auth/logout", a.logout)
	route := func(pattern string, sessionRequired bool, handle func(*appServer, http.ResponseWriter, *http.Request)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			worker := a.accountFor(r)
			if sessionRequired && !worker.signedIn(r) {
				fail(w, http.StatusUnauthorized, "owner_required", "Sign in with Spotify on the setup page.")
				return
			}
			handle(worker, w, r)
		})
	}
	route("GET "+a.cfg.prefix+"/api/session", false, (*appServer).session)
	route("GET "+a.cfg.prefix+"/api/playlists", true, (*appServer).playlists)
	route("POST "+a.cfg.prefix+"/api/shortcut", true, (*appServer).shortcut)
	route("POST "+a.cfg.prefix+"/shuffle", false, (*appServer).shuffle)
	route("POST "+a.cfg.prefix+"/shuffle/copy", true, playlistJob(makeShuffledCopy))
	route("POST "+a.cfg.prefix+"/shuffle/fast", true, playlistJob(fastReorderOriginal))
	route("GET "+a.cfg.prefix+"/shuffle/status/{job}", false, (*appServer).shuffleStatus)
	route("POST "+a.cfg.prefix+"/shuffle/status/{job}/cancel", false, (*appServer).cancelShuffle)
	route("POST "+a.cfg.prefix+"/shuffle/status/{job}/discard", true, (*appServer).discardFastJob)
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
	value, ok := strings.CutPrefix(cookie.Value, a.prefix)
	if !ok {
		return false
	}
	expiry, signature, ok := strings.Cut(value, ".")
	unix, err := strconv.ParseInt(expiry, 10, 64)
	return ok && err == nil && time.Now().Unix() < unix && sameSecret(signature, a.sign("spotify-session:"+expiry))
}

func (a *appServer) session(w http.ResponseWriter, r *http.Request) {
	response := struct {
		UserID      string       `json:"user_id,omitempty"`
		DisplayName *string      `json:"display_name,omitempty"`
		SignedIn    bool         `json:"signed_in"`
		Connected   bool         `json:"connected"`
		LoginURL    string       `json:"login_url"`
		FastJob     *fastJobLink `json:"fast_job,omitempty"`
	}{LoginURL: a.cfg.base + "/auth/login"}
	if !a.signedIn(r) {
		jsonResponse(w, http.StatusOK, response)
		return
	}
	access, err := a.spotify.accessToken(r.Context(), "")
	if err != nil && !errors.Is(err, errDisconnected) {
		writeUpstreamError(w, err)
		return
	}
	response.UserID, response.DisplayName = a.spotify.sessionIdentity(r.Context(), access)
	response.SignedIn = true
	response.Connected = err == nil
	a.jobMu.Lock()
	job := a.lastJob
	a.jobMu.Unlock()
	if job.id != "" && job.mode == fastReorderOriginal {
		response.FastJob = &fastJobLink{Path: a.cfg.base + "/shuffle/status/" + job.id, PlaylistID: job.playlistID, Mode: "fast"}
	}
	jsonResponse(w, http.StatusOK, response)
}

func (a *appServer) setSession(w http.ResponseWriter) {
	const lifetime = 30 * 24 * time.Hour
	expiry := strconv.FormatInt(time.Now().Add(lifetime).Unix(), 10)
	a.setCookie(w, sessionCookie, a.prefix+expiry+"."+a.sign("spotify-session:"+expiry), int(lifetime/time.Second))
}

func (a *appServer) login(w http.ResponseWriter, r *http.Request) {
	state := rand.Text()
	a.setCookie(w, oauthCookie, state, 600)
	http.Redirect(w, r, a.spotify.oauthConfig().AuthCodeURL(state, oauth2.SetAuthURLParam("show_dialog", "true")), http.StatusFound)
}

// Only accept the native client's JSON POST. Never trust an account ID or
// access token from the device. Verify the grant and look up its owner at Spotify.
func (a *appServer) iosLogin(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != "" || r.Header.Get("X-Shuffle-Client") != "ios" {
		fail(w, http.StatusForbidden, "invalid_request", "Use the iOS app to sign in.")
		return
	}
	var body struct {
		RefreshToken string `json:"refresh_token"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	if strings.TrimSpace(body.RefreshToken) == "" {
		fail(w, http.StatusBadRequest, "invalid_request", "Missing Spotify authorization.")
		return
	}
	access, err := a.spotify.refresh(r.Context(), body.RefreshToken, true)
	if err != nil {
		fail(w, http.StatusUnauthorized, "authorization_failed", "Could not verify Spotify authorization.")
		return
	}
	worker, err := a.connectToken(r.Context(), access, true)
	if err != nil {
		writeUpstreamError(w, err)
		return
	}
	worker.setSession(w)
	w.WriteHeader(http.StatusNoContent)
}

func (a *appServer) callback(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	state, err := r.Cookie(oauthCookie)
	if err != nil || query.Get("state") == "" || !sameSecret(state.Value, query.Get("state")) {
		http.Redirect(w, r, a.cfg.prefix+"/#spotify-sign-in-retry", http.StatusSeeOther)
		return
	}
	a.setCookie(w, oauthCookie, "", -1)
	if query.Get("error") != "" || query.Get("code") == "" {
		fail(w, http.StatusBadRequest, "authorization_declined", "Spotify connection was declined or expired.")
		return
	}
	worker, err := a.connectAccount(r.Context(), query.Get("code"))
	if hasStatus(err, http.StatusForbidden) {
		a.setCookie(w, sessionCookie, "", -1)
		http.Redirect(w, r, a.cfg.prefix+"/#spotify-access-denied", http.StatusSeeOther)
		return
	}
	if err != nil {
		writeUpstreamError(w, err)
		return
	}
	worker.setSession(w)
	http.Redirect(w, r, a.cfg.prefix+"/", http.StatusSeeOther)
}

func (a *appServer) playlists(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), playlistsTimeout)
	defer cancel()
	rows, err := a.spotify.library(ctx)
	if err != nil {
		var limit *spotifyError
		if errors.As(err, &limit) && limit.status == http.StatusTooManyRequests && limit.retryAfter > 0 {
			w.Header().Set("Retry-After", strconv.FormatInt(int64(limit.retryAfter/time.Second), 10))
		}
		writeUpstreamError(w, err)
		return
	}
	user, err := a.spotify.playlistUser(ctx)
	if err != nil {
		writeUpstreamError(w, err)
		return
	}
	// Filter only the picker. Backup discovery still needs the full library.
	backupIDs := make(map[string]bool)
	if state, err := a.spotify.loadFastState(); err == nil {
		for _, id := range state.Backups {
			backupIDs[id] = true
		}
		if state.Run != nil && state.Run.Staged != nil {
			backupIDs[state.Run.Staged.ID] = true
		}
	}
	rows = slices.DeleteFunc(rows, func(row libraryPlaylist) bool {
		return row.ownerID != user || backupIDs[row.ID] || strings.HasSuffix(strings.TrimSpace(row.Name), backupSuffix)
	})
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
		"authorization": "Bearer " + a.prefix + a.sign("reorder-shortcut:"+id),
		"prefer":        "respond-async",
	})
}

func (a *appServer) canShuffle(r *http.Request, id string) bool {
	if a.signedIn(r) {
		return true
	}
	scheme, key, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	return strings.EqualFold(scheme, "Bearer") && sameSecret(key, a.prefix+a.sign("reorder-shortcut:"+id))
}

func playlistJob(mode shuffleMode) func(*appServer, http.ResponseWriter, *http.Request) {
	return func(a *appServer, w http.ResponseWriter, r *http.Request) {
		id, ok := playlistID(w, r)
		if !ok || !a.lockShuffle(w) {
			return
		}
		if mode != fastReorderOriginal && !a.allowOtherShuffle(w, id) {
			a.edit.Unlock()
			return
		}
		a.startShuffleJob(w, id, mode)
	}
}

func (a *appServer) lockShuffle(w http.ResponseWriter) bool {
	if a.edit.TryLock() {
		return true
	}
	fail(w, http.StatusConflict, "shuffle_running", "A shuffle is already running. Try again when it finishes.")
	return false
}

func (a *appServer) shuffle(w http.ResponseWriter, r *http.Request) {
	id, ok := playlistID(w, r)
	if !ok {
		return
	}
	if !a.canShuffle(r, id) {
		fail(w, http.StatusUnauthorized, "unauthorized", "Sign in with Spotify or use this playlist’s shortcut key.")
		return
	}
	if !a.lockShuffle(w) {
		return
	}
	if !a.allowOtherShuffle(w, id) {
		a.edit.Unlock()
		return
	}
	if r.Header.Get("Prefer") == "respond-async" {
		a.startShuffleJob(w, id, reorderOriginal)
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
	status, response := a.runShuffle(r.Context(), id, reorderOriginal, report)
	if stream {
		_ = report(response)
		return
	}
	jsonResponse(w, status, response)
}

func (a *appServer) allowOtherShuffle(w http.ResponseWriter, id string) bool {
	state, err := a.spotify.loadFastState()
	if err != nil {
		writeUpstreamError(w, err)
		return false
	}
	if run := state.Run; run != nil && run.PlaylistID == id && run.Plan != nil && (run.Plan.Next > 0 || run.Plan.Pending) {
		fail(w, http.StatusConflict, "shuffle_recovery_pending", "This playlist has a saved fast shuffle. Resume it before editing the playlist again.")
		return false
	}
	return true
}

func (a *appServer) runShuffle(ctx context.Context, id string, mode shuffleMode, report func(result) error) (int, result) {
	execute := a.spotify.shuffle
	switch mode {
	case makeShuffledCopy:
		execute = a.spotify.shuffleCopy
	case fastReorderOriginal:
		execute = a.spotify.shuffleFast
	}
	progress, err := execute(ctx, id, report)
	if err == nil {
		progress.CompletedAt = time.Now().UTC()
		return http.StatusOK, progress
	}
	status, response := upstreamFailure(err)
	response.Loaded, response.Total = progress.Loaded, progress.Total
	response.CopyPlaylistID = progress.CopyPlaylistID
	response.BackupPlaylistID = progress.BackupPlaylistID
	response.BackupReused = progress.BackupReused
	response.BackupUpdated = progress.BackupUpdated
	response.BackupCleanupPending = progress.BackupCleanupPending
	if mode == fastReorderOriginal {
		response.Error += fastShuffleOutcome(progress)
		if errors.Is(ctx.Err(), context.Canceled) {
			response.Error = "Fast shuffle paused." + fastShuffleOutcome(progress)
		}
		if progress.BackupCleanupPending {
			response.Error += " The previous backup may still be in your library."
		}
	}
	switch {
	case progress.CopyPlaylistID != "":
		response.Error += " The new playlist may be incomplete."
	case mode == reorderOriginal && progress.Total != nil:
		response.Error += " Any moves Spotify saved before the interruption remain applied."
	}
	return status, response
}

func fastShuffleOutcome(progress result) string {
	switch {
	case progress.sourceMayHaveChanged && progress.backupVerified:
		return " The original may be incomplete. The checkpoint and backup are saved. Use Fast shuffle original to resume this playlist."
	case progress.sourceMayHaveChanged:
		return " Any moves Spotify saved remain applied. Use Fast shuffle original to resume this playlist."
	case progress.BackupPlaylistID != "" && !progress.backupVerified:
		return " The original was untouched. The backup could not be verified."
	default:
		return " The original was untouched."
	}
}

type fastJobLink struct {
	Path       string `json:"path"`
	PlaylistID string `json:"playlistId"`
	Mode       string `json:"mode"`
}

func (a *appServer) startShuffleJob(w http.ResponseWriter, playlistID string, mode shuffleMode) {
	job := shuffleJob{
		id: rand.Text(), playlistID: playlistID, startedAt: time.Now().UTC(),
		progress: result{Stage: "reading"}, mode: mode,
	}
	if mode == fastReorderOriginal {
		if err := a.prepareFastJob(&job); err != nil {
			a.edit.Unlock()
			writeUpstreamError(w, err)
			return
		}
	}
	a.launchShuffleJob(job)
	statusURL := a.cfg.base + "/shuffle/status/" + job.id
	w.Header().Set("Preference-Applied", "respond-async")
	w.Header().Set("Location", statusURL)
	jsonResponse(w, http.StatusAccepted, map[string]string{"stage": "accepted", "status_url": statusURL})
}

func (a *appServer) prepareFastJob(job *shuffleJob) error {
	state, err := a.spotify.loadFastState()
	if err != nil {
		return err
	}
	if previous := state.Run; previous != nil && (previous.Plan != nil || previous.Staged != nil || previous.Patch != nil) {
		if previous.PlaylistID != job.playlistID {
			return &shuffleError{http.StatusConflict, "shuffle_recovery_pending", "Resume the previous playlist’s fast shuffle before starting another one."}
		}
		previous.Terminal = nil
		job.id, job.startedAt = previous.ID, previous.StartedAt
	} else {
		state.Run = &fastRun{ID: job.id, PlaylistID: job.playlistID, StartedAt: job.startedAt}
	}
	return state.save()
}

func (a *appServer) restoreFastJob() {
	state, err := a.spotify.loadFastState()
	if err != nil {
		log.Printf("Fast shuffle recovery: %v", err)
		return
	}
	run := state.Run
	if run == nil {
		return
	}
	job := shuffleJob{
		id: run.ID, playlistID: run.PlaylistID, startedAt: run.StartedAt,
		mode: fastReorderOriginal, progress: result{Stage: "reading"},
	}
	if run.Terminal != nil {
		job.progress = *run.Terminal
		a.lastJob = job
		return
	}
	a.edit.Lock()
	a.launchShuffleJob(job)
}

func (a *appServer) launchShuffleJob(job shuffleJob) {
	ctx, cancel := context.WithTimeout(context.Background(), shuffleTimeout)
	job.cancel = cancel
	a.jobMu.Lock()
	a.lastJob = job
	a.jobMu.Unlock()
	go func() {
		defer cancel()
		publish := func(progress result) error {
			a.jobMu.Lock()
			a.lastJob.progress = progress
			a.jobMu.Unlock()
			return ctx.Err()
		}
		_, response := a.runShuffle(ctx, job.playlistID, job.mode, publish)
		if response.Stage != "done" && errors.Is(ctx.Err(), context.Canceled) {
			response.Stage, response.Code = "canceled", ""
			if job.mode != fastReorderOriginal {
				response.Error = ""
			}
		}
		if job.mode == fastReorderOriginal {
			if err := a.saveFastResult(job.id, &response); err != nil {
				log.Printf("Save fast shuffle result: %v", err)
				response.Stage = "error"
				response.Error = "Shuffler could not save its final job status. Check the saved job before starting another shuffle."
			}
		}
		a.jobMu.Lock()
		a.lastJob.progress = response
		a.lastJob.cancel = nil
		a.edit.Unlock()
		a.jobMu.Unlock()
	}()
}

func (a *appServer) saveFastResult(jobID string, response *result) error {
	state, err := a.spotify.loadFastState()
	if err != nil {
		return err
	}
	if state.Run == nil || state.Run.ID != jobID {
		return errors.New("fast shuffle result no longer matches the saved job")
	}
	state.Run.Terminal = response
	if response.Stage == "done" {
		state.Run.Plan = nil
		state.Run.Staged = nil
		state.Run.Patch = nil
	} else if plan := state.Run.Plan; plan != nil && plan.Next == 0 && !plan.Pending {
		// No source operation reached Spotify. A fresh plan can start safely.
		state.Run.Plan = nil
	}
	response.RecoveryPending = state.Run.Plan != nil || state.Run.Staged != nil || state.Run.Patch != nil
	return state.save()
}

func (a *appServer) discardFastJob(w http.ResponseWriter, r *http.Request) {
	if !a.lockShuffle(w) {
		return
	}
	defer a.edit.Unlock()
	state, err := a.spotify.loadFastState()
	if err != nil {
		writeUpstreamError(w, err)
		return
	}
	run := state.Run
	if run == nil || run.ID != r.PathValue("job") || run.Terminal == nil || !run.Terminal.RecoveryPending {
		fail(w, http.StatusNotFound, "shuffle_not_found", "There is no paused fast shuffle with this ID.")
		return
	}
	if run.Plan != nil {
		details, err := a.spotify.readPlaylistDetails(r.Context(), "/playlists/"+run.PlaylistID)
		if err != nil {
			writeUpstreamError(w, err)
			return
		}
		items, err := a.spotify.readInventory(r.Context(), state, run.PlaylistID, details)
		if err != nil {
			writeUpstreamError(w, err)
			return
		}
		remaining := countItems(items)
		for _, item := range run.Plan.Target {
			remaining[item]--
			if remaining[item] < 0 {
				fail(w, http.StatusConflict, "shuffle_recovery_pending", "The original is missing items. Resume the shuffle or restore the missing items before discarding its checkpoint.")
				return
			}
		}
	}
	state.Run = nil
	if err := state.save(); err != nil {
		writeUpstreamError(w, err)
		return
	}
	a.jobMu.Lock()
	if a.lastJob.id == run.ID {
		a.lastJob = shuffleJob{}
	}
	a.jobMu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (a *appServer) shuffleStatus(w http.ResponseWriter, r *http.Request) {
	job, ok := a.lookupShuffleJob(w, r)
	if !ok {
		return
	}
	job.progress.StartedAt = job.startedAt
	jsonResponse(w, http.StatusOK, job.progress)
}

func (a *appServer) cancelShuffle(w http.ResponseWriter, r *http.Request) {
	job, ok := a.lookupShuffleJob(w, r)
	if !ok {
		return
	}
	if job.cancel != nil {
		job.cancel()
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *appServer) lookupShuffleJob(w http.ResponseWriter, r *http.Request) (shuffleJob, bool) {
	a.jobMu.Lock()
	job := a.lastJob
	a.jobMu.Unlock()
	if job.id != "" && job.id == r.PathValue("job") {
		if a.signedIn(r) || (job.mode == reorderOriginal && a.canShuffle(r, job.playlistID)) {
			return job, true
		}
	}
	fail(w, http.StatusNotFound, "shuffle_not_found", "Shuffle status is available for the most recent background run.")
	return shuffleJob{}, false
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
	var limit *spotifyError
	switch {
	case errors.As(err, &known):
		status, response.Code, response.Error = known.status, known.code, known.message
	case errors.Is(err, errDisconnected) || hasStatus(err, http.StatusUnauthorized):
		status, response.Code, response.Error = http.StatusConflict, "spotify_disconnected", errDisconnected.Error()
	case errors.As(err, &limit) && limit.status == http.StatusTooManyRequests:
		status, response.Code, response.Error = http.StatusTooManyRequests, "spotify_rate_limit", "Spotify is rate limiting requests. Try again later."
		if limit.quotaExceeded {
			response.Code, response.Error = "spotify_quota_exceeded", "Spotify’s API quota is exhausted. Try again after it resets."
		}
	case errors.Is(err, context.DeadlineExceeded):
		status, response.Code, response.Error = http.StatusGatewayTimeout, "spotify_timeout", "Spotify took too long. Try again."
	case !errors.Is(err, context.Canceled):
		log.Printf("Spotify operation: %v", err)
	}
	return status, response
}
