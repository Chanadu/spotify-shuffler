package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func upstream(status int, body string) (*http.Response, error) {
	return &http.Response{
		StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(body)),
	}, nil
}

func testApp(t *testing.T, transport testTransport) *appServer {
	t.Helper()
	cfg := config{
		base: "https://pi.example/spotify-shuffle", prefix: "/spotify-shuffle", secure: true,
		ownerKey: strings.Repeat("k", 64), stateFile: filepath.Join(t.TempDir(), "state.json"),
		clientID: "test-client", clientSecret: "test-secret",
	}
	return &appServer{cfg: cfg, spotify: &spotifyClient{
		cfg:  cfg,
		http: &http.Client{Transport: transport},
	}}
}

func send(t *testing.T, app *appServer, method, path, body string, setup func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, app.cfg.base+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if setup != nil {
		setup(r)
	}
	w := httptest.NewRecorder()
	app.routes().ServeHTTP(w, r)
	return w
}

func ownerSession(t *testing.T, app *appServer) *http.Cookie {
	t.Helper()
	w := httptest.NewRecorder()
	app.setSession(w)
	return w.Result().Cookies()[0]
}

func TestOAuthConnectionSurvivesRestart(t *testing.T) {
	app := testApp(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/api/token":
			if id, secret, ok := r.BasicAuth(); !ok || id != "test-client" || secret != "test-secret" {
				t.Fatal("token request is missing client credentials")
			}
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			switch r.Form.Get("grant_type") {
			case "authorization_code":
				if r.Form.Get("code") == "wrong-account-code" {
					return upstream(200, `{"access_token":"wrong-account","refresh_token":"wrong-refresh","expires_in":3600}`)
				}
				if r.Form.Get("code") != "test-code" || r.Form.Get("redirect_uri") != "https://pi.example/spotify-shuffle/auth/callback" {
					t.Fatalf("unexpected token exchange: %v", r.Form)
				}
				return upstream(200, `{"access_token":"original","refresh_token":"saved","expires_in":3600}`)
			case "refresh_token":
				switch r.Form.Get("refresh_token") {
				case "legacy":
					return upstream(200, `{"access_token":"legacy-access","expires_in":3600}`)
				case "saved":
					return upstream(200, `{"access_token":"new","refresh_token":"rotated","expires_in":3600}`)
				case "rotated":
					return upstream(200, `{"access_token":"replacement","expires_in":3600}`)
				}
				t.Fatalf("wrong refresh token: %v", r.Form)
			}
		case "/v1/me":
			switch r.Header.Get("Authorization") {
			case "Bearer original", "Bearer legacy-access":
				return upstream(200, `{"account_id":"owner-account","id":"owner-user"}`)
			case "Bearer wrong-account":
				return upstream(200, `{"account_id":"other-account","id":"owner-user"}`)
			}
		case "/v1/me/playlists":
			switch r.Header.Get("Authorization") {
			case "Bearer new":
				return upstream(401, `{"error":{"status":401}}`)
			case "Bearer replacement":
				return upstream(200, `{"items":[]}`)
			}
		}
		t.Fatalf("unexpected Spotify request: %s", r.URL.Path)
		return nil, nil
	})
	if err := writeState(app.cfg.stateFile, diskState{RefreshToken: "legacy"}); err != nil {
		t.Fatal(err)
	}
	app.spotify.token.RefreshToken = "legacy"
	login := send(t, app, http.MethodGet, "/auth/login", "", nil)
	if login.Code != http.StatusFound || len(login.Result().Cookies()) != 1 {
		t.Fatalf("login: %d %s", login.Code, login.Body)
	}
	stateCookie := login.Result().Cookies()[0]
	redirect, err := url.Parse(login.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	scope := redirect.Query().Get("scope")
	if strings.Contains(scope, "playback") || !strings.Contains(scope, "playlist-modify-public") ||
		!strings.Contains(scope, "playlist-modify-private") {
		t.Fatalf("unexpected OAuth scopes: %q", scope)
	}
	state := redirect.Query().Get("state")
	if state == "" || state != stateCookie.Value {
		t.Fatal("OAuth redirect and cookie must use matching state")
	}
	cookies := func(r *http.Request) { r.AddCookie(stateCookie) }
	bad := send(t, app, http.MethodGet, "/auth/callback?code=test-code&state=wrong", "", cookies)
	if bad.Code != http.StatusSeeOther || bad.Header().Get("Location") != "/spotify-shuffle/#spotify-sign-in-retry" ||
		len(bad.Result().Cookies()) != 0 {
		t.Fatalf("callback did not safely recover from wrong state: %d %s", bad.Code, bad.Body)
	}
	bad = send(t, app, http.MethodGet, "/auth/callback?code=wrong-account-code&state="+url.QueryEscape(state), "", cookies)
	if bad.Code != http.StatusForbidden || len(bad.Result().Cookies()) != 1 {
		t.Fatalf("callback accepted a different account: %d %s", bad.Code, bad.Body)
	}
	if saved, err := readState(app.cfg.stateFile); err != nil || saved.RefreshToken != "legacy" || saved.AccountID != "" {
		t.Fatal("refusing another account changed the existing connection")
	}
	login = send(t, app, http.MethodGet, "/auth/login", "", nil)
	stateCookie = login.Result().Cookies()[0]
	state = stateCookie.Value
	callback := send(t, app, http.MethodGet, "/auth/callback?code=test-code&state="+url.QueryEscape(state), "", cookies)
	if callback.Code != http.StatusSeeOther || callback.Header().Get("Location") != "/spotify-shuffle/" {
		t.Fatalf("callback: %d %s", callback.Code, callback.Body)
	}
	var owner *http.Cookie
	for _, cookie := range callback.Result().Cookies() {
		if cookie.Name == sessionCookie {
			owner = cookie
		}
	}
	if owner == nil {
		t.Fatal("successful Spotify sign-in did not create a browser session")
	}
	saved, err := readState(app.cfg.stateFile)
	if err != nil || saved.RefreshToken != "saved" || saved.AccountID != "owner-account" {
		t.Fatalf("saved connection: %+v, %v", saved, err)
	}
	app.spotify = &spotifyClient{
		cfg: app.cfg, token: oauth2.Token{RefreshToken: saved.RefreshToken}, accountID: saved.AccountID, http: app.spotify.http,
	}
	session := send(t, app, http.MethodGet, "/api/session", "", func(r *http.Request) { r.AddCookie(owner) })
	if session.Code != http.StatusOK || !strings.Contains(session.Body.String(), `"connected":true`) {
		t.Fatalf("session after restart: %d %s", session.Code, session.Body)
	}
	saved, err = readState(app.cfg.stateFile)
	if err != nil || saved.RefreshToken != "rotated" || saved.AccountID != "owner-account" {
		t.Fatalf("rotated token was not saved: %v", err)
	}
	playlists := send(t, app, http.MethodGet, "/api/playlists", "", func(r *http.Request) { r.AddCookie(owner) })
	if playlists.Code != http.StatusOK || playlists.Body.String() != "{\"playlists\":[]}\n" {
		t.Fatalf("playlist request after 401: %d %s", playlists.Code, playlists.Body)
	}
	saved, err = readState(app.cfg.stateFile)
	if err != nil || saved.RefreshToken != "rotated" || saved.AccountID != "owner-account" {
		t.Fatalf("refresh token was lost when Spotify omitted its replacement: %v", err)
	}
}

func TestSpotifySignInRequiresTrustedAccountForFirstSetup(t *testing.T) {
	for _, tc := range []struct {
		name, accountID string
		status          int
	}{
		{"unconfigured", "", http.StatusServiceUnavailable},
		{"configured owner", "owner-account", http.StatusSeeOther},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := testApp(t, func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/api/token":
					return upstream(200, `{"access_token":"access","refresh_token":"saved","expires_in":3600}`)
				case "/v1/me":
					return upstream(200, `{"account_id":"owner-account"}`)
				default:
					t.Fatalf("unexpected Spotify request: %s", r.URL.Path)
					return nil, nil
				}
			})
			app.spotify.cfg.ownerAccountID = tc.accountID
			login := send(t, app, http.MethodGet, "/auth/login", "", nil)
			state := login.Result().Cookies()[0]
			callback := send(t, app, http.MethodGet, "/auth/callback?code=test-code&state="+state.Value, "",
				func(r *http.Request) { r.AddCookie(state) })
			if callback.Code != tc.status {
				t.Fatalf("callback: %d %s", callback.Code, callback.Body)
			}
			saved, err := readState(app.cfg.stateFile)
			if err != nil || saved.AccountID != tc.accountID || (saved.RefreshToken != "") != (tc.accountID != "") {
				t.Fatalf("unexpected persisted connection for %s: %v", tc.name, err)
			}
		})
	}
}

func TestPlaylistLibraryReportsRateLimitBeforeDeadline(t *testing.T) {
	app := testApp(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/me/playlists" {
			t.Fatalf("unexpected Spotify request: %s", r.URL.Path)
		}
		response, err := upstream(http.StatusTooManyRequests, `{}`)
		response.Header.Set("Retry-After", "60")
		return response, err
	})
	app.spotify.token = oauth2.Token{AccessToken: "access", RefreshToken: "saved", Expiry: time.Now().Add(time.Hour)}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := app.spotify.library(ctx)
	if !hasStatus(err, http.StatusTooManyRequests) {
		t.Fatalf("expected Spotify rate limit, got %v", err)
	}
}

func TestPlaylistsReportsSpotifyLimits(t *testing.T) {
	for _, tc := range []struct{ retryAfter, body, code string }{
		{"60", `{}`, "spotify_rate_limit"},
		{"1", `{"error":{"reason":"QUOTA_EXCEEDED"}}`, "spotify_quota_exceeded"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			calls := 0
			app := testApp(t, func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Path != "/v1/me/playlists" || calls != 1 {
					t.Fatalf("unexpected Spotify request #%d: %s", calls, r.URL.Path)
				}
				response, err := upstream(http.StatusTooManyRequests, tc.body)
				response.Header.Set("Retry-After", tc.retryAfter)
				return response, err
			})
			app.spotify.token = oauth2.Token{AccessToken: "access", RefreshToken: "saved", Expiry: time.Now().Add(time.Hour)}
			owner := ownerSession(t, app)
			reply := send(t, app, http.MethodGet, "/api/playlists", "", func(r *http.Request) { r.AddCookie(owner) })
			if reply.Code != http.StatusTooManyRequests || reply.Header().Get("Retry-After") != tc.retryAfter ||
				!strings.Contains(reply.Body.String(), `"code":"`+tc.code+`"`) {
				t.Fatalf("unexpected playlist response: %d %s", reply.Code, reply.Body)
			}
		})
	}
}

func TestLargeShuffleReordersOriginalPlaylist(t *testing.T) {
	const total = 2500
	id := strings.Repeat("s", 22)
	path := "/v1/playlists/" + id
	items := make([]int, total)
	for i := range items {
		// Track entries by position, regardless of URI, including duplicates and local files.
		items[i] = i
	}
	var writes int
	snapshot := "original"
	app := testApp(t, func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == "/api/token":
			return upstream(200, `{"access_token":"access","expires_in":3600}`)
		case r.URL.Path == path && r.Method == http.MethodGet:
			return upstream(200, fmt.Sprintf(`{"snapshot_id":%q,"items":{"total":%d}}`, snapshot, total))
		case r.URL.Path == path+"/items" && r.Method == http.MethodPut:
			var move struct {
				From       int    `json:"range_start"`
				To         int    `json:"insert_before"`
				SnapshotID string `json:"snapshot_id"`
			}
			decoder := json.NewDecoder(r.Body)
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&move); err != nil || move.SnapshotID != snapshot ||
				move.To < 0 || move.From <= move.To || move.From >= total {
				t.Fatalf("invalid range move: %+v (%v)", move, err)
			}
			item := items[move.From]
			copy(items[move.To+1:move.From+1], items[move.To:move.From])
			items[move.To] = item
			writes++
			snapshot = fmt.Sprintf("snapshot-%d", writes)
			return upstream(200, fmt.Sprintf(`{"snapshot_id":%q}`, snapshot))
		default:
			t.Fatalf("unexpected Spotify request: %s %s", r.Method, r.URL.Path)
			return nil, nil
		}
	})
	app.spotify.token.RefreshToken = "saved"
	owner := ownerSession(t, app)
	body := `{"playlist_id":"` + id + `"}`
	shortcutResponse := send(t, app, http.MethodPost, "/api/shortcut", body, func(r *http.Request) { r.AddCookie(owner) })
	var shortcut map[string]string
	if shortcutResponse.Code != http.StatusOK || json.Unmarshal(shortcutResponse.Body.Bytes(), &shortcut) != nil ||
		shortcut["authorization"] == "" {
		t.Fatalf("shortcut: %d %s", shortcutResponse.Code, shortcutResponse.Body)
	}
	headers := func(r *http.Request) {
		r.Header.Set("Accept", "application/x-ndjson")
		r.Header.Set("Authorization", shortcut["authorization"])
	}
	for name, credential := range map[string]string{
		"other playlist":   shortcut["authorization"],
		"old playback key": "Bearer " + app.sign("shortcut:"+id),
	} {
		requestBody := body
		if name == "other playlist" {
			requestBody = `{"playlist_id":"` + strings.Repeat("x", 22) + `"}`
		}
		reply := send(t, app, http.MethodPost, "/shuffle", requestBody, func(r *http.Request) {
			r.Header.Set("Authorization", credential)
		})
		if reply.Code != http.StatusUnauthorized {
			t.Fatalf("accepted %s: %d", name, reply.Code)
		}
	}
	stream := send(t, app, http.MethodPost, "/shuffle", body, headers)
	if stream.Code != http.StatusOK || !stream.Flushed || writes == 0 {
		t.Fatalf("shuffle: %d, %d moves", stream.Code, writes)
	}
	progress := 0
	decoder := json.NewDecoder(stream.Body)
	for {
		var event result
		switch err := decoder.Decode(&event); err {
		case nil:
		case io.EOF:
			t.Fatal("stream ended without a terminal result")
		default:
			t.Fatal(err)
		}
		if event.Stage == "done" {
			if event.Tracks != total || event.Loaded != total || progress != total {
				t.Fatalf("incorrect terminal result: %+v", event)
			}
			break
		}
		if event.Stage == "reordering" {
			if event.Loaded != progress || event.Total == nil || *event.Total != total {
				t.Fatalf("incorrect progress: %+v", event)
			}
			progress++
		}
	}
	if slices.IsSorted(items) {
		t.Fatal("playlist is still in original order")
	}
	slices.Sort(items)
	for index, item := range items {
		if index != item {
			t.Fatalf("lost or duplicated item %d", index)
		}
	}
}

func TestShortcutReorderRunsInBackground(t *testing.T) {
	id := strings.Repeat("s", 22)
	app := testApp(t, func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == "/api/token":
			return upstream(200, `{"access_token":"access","expires_in":3600}`)
		case r.URL.Path == "/v1/playlists/"+id && r.Method == http.MethodGet:
			return upstream(200, `{"snapshot_id":"original","items":{"total":2}}`)
		case r.URL.Path == "/v1/playlists/"+id+"/items" && r.Method == http.MethodPut:
			return upstream(200, `{"snapshot_id":"updated"}`)
		default:
			return upstream(500, `{}`)
		}
	})
	app.spotify.token.RefreshToken = "saved"
	authorize := func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+app.sign("reorder-shortcut:"+id))
	}
	startedAt := time.Now()
	response := send(t, app, http.MethodPost, "/shuffle", `{"playlist_id":"`+id+`"}`, func(r *http.Request) {
		authorize(r)
		r.Header.Set("Prefer", "respond-async")
	})
	location := strings.TrimPrefix(response.Header().Get("Location"), app.cfg.base)
	if response.Code != http.StatusAccepted || !strings.HasPrefix(location, "/shuffle/status/") {
		t.Fatalf("async request: %d %s", response.Code, response.Body)
	}
	if status := send(t, app, http.MethodGet, location, "", nil); status.Code != http.StatusNotFound {
		t.Fatalf("unauthenticated job status returned %d", status.Code)
	}
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		status := send(t, app, http.MethodGet, location, "", authorize)
		var progress result
		if status.Code != http.StatusOK || json.Unmarshal(status.Body.Bytes(), &progress) != nil {
			t.Fatalf("job status: %d %s", status.Code, status.Body)
		}
		if progress.StartedAt.Before(startedAt) || progress.StartedAt.After(time.Now()) {
			t.Fatalf("unexpected shuffle start time: %v", progress.StartedAt)
		}
		switch progress.Stage {
		case "done":
			if progress.CompletedAt.Before(progress.StartedAt) || progress.CompletedAt.After(time.Now()) {
				t.Fatalf("unexpected shuffle completion time: %v", progress.CompletedAt)
			}
			return
		case "error":
			t.Fatalf("background shuffle failed: %+v", progress)
		}
	}
	t.Fatal("background shuffle did not finish")
}

func TestCancelBackgroundShuffle(t *testing.T) {
	id := strings.Repeat("s", 22)
	path := "/v1/playlists/" + id
	moveStarted := make(chan struct{}, 10)
	unblock := make(chan struct{})
	defer close(unblock)
	app := testApp(t, func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == path && r.Method == http.MethodGet:
			return upstream(200, `{"snapshot_id":"original","items":{"total":10}}`)
		case r.URL.Path == path+"/items" && r.Method == http.MethodPut:
			moveStarted <- struct{}{}
			select {
			case <-r.Context().Done():
				return nil, r.Context().Err()
			case <-unblock:
				return upstream(500, `{}`)
			}
		default:
			return upstream(500, `{}`)
		}
	})
	app.spotify.token = oauth2.Token{AccessToken: "access", RefreshToken: "saved", Expiry: time.Now().Add(time.Hour)}
	owner := ownerSession(t, app)
	authorize := func(r *http.Request) { r.AddCookie(owner) }
	response := send(t, app, http.MethodPost, "/shuffle", `{"playlist_id":"`+id+`"}`, func(r *http.Request) {
		authorize(r)
		r.Header.Set("Prefer", "respond-async")
	})
	location := strings.TrimPrefix(response.Header().Get("Location"), app.cfg.base)
	if response.Code != http.StatusAccepted || !strings.HasPrefix(location, "/shuffle/status/") {
		t.Fatalf("async request: %d %s", response.Code, response.Body)
	}
	select {
	case <-moveStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("Spotify move did not start")
	}
	if denied := send(t, app, http.MethodPost, location+"/cancel", "{}", nil); denied.Code != http.StatusNotFound {
		t.Fatalf("unauthenticated cancellation returned %d", denied.Code)
	}
	canceled := send(t, app, http.MethodPost, location+"/cancel", "{}", authorize)
	if canceled.Code != http.StatusNoContent {
		t.Fatalf("cancel request: %d %s", canceled.Code, canceled.Body)
	}
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		status := send(t, app, http.MethodGet, location, "", authorize)
		var progress result
		if status.Code != http.StatusOK || json.Unmarshal(status.Body.Bytes(), &progress) != nil {
			t.Fatalf("job status: %d %s", status.Code, status.Body)
		}
		if progress.Stage == "canceled" {
			if !progress.CompletedAt.IsZero() || len(moveStarted) != 0 {
				t.Fatalf("unexpected canceled result: %+v, %d extra moves", progress, len(moveStarted))
			}
			if !app.edit.TryLock() {
				t.Fatal("canceled shuffle still holds the edit lock")
			}
			app.edit.Unlock()
			if again := send(t, app, http.MethodPost, location+"/cancel", "{}", authorize); again.Code != http.StatusNoContent {
				t.Fatalf("repeat cancellation returned %d", again.Code)
			}
			return
		}
	}
	t.Fatal("background shuffle did not cancel")
}

func TestPickerHidesBackupsWithoutChangingDiscovery(t *testing.T) {
	app := testApp(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/me/playlists" {
			t.Fatalf("unexpected request %s", r.URL.Path)
		}
		return upstream(200, `{"items":[
			{"id":"aaaaaaaaaaaaaaaaaaaaaa","name":"Library — Backup"},
			{"id":"bbbbbbbbbbbbbbbbbbbbbb","name":"Renamed"},
			{"id":"cccccccccccccccccccccc","name":"Backup vocals"},
			{"id":"dddddddddddddddddddddd","name":"Library"}]}`)
	})
	app.spotify.token = oauth2.Token{AccessToken: "fake", RefreshToken: "fake", Expiry: time.Now().Add(time.Hour)}
	state, err := app.spotify.loadFastState()
	if err != nil {
		t.Fatal(err)
	}
	state.Backups["dddddddddddddddddddddd"] = "bbbbbbbbbbbbbbbbbbbbbb"
	if err := state.save(); err != nil {
		t.Fatal(err)
	}
	owner := ownerSession(t, app)
	response := send(t, app, http.MethodGet, "/api/playlists", "", func(r *http.Request) { r.AddCookie(owner) })
	var payload struct{ Playlists []libraryPlaylist }
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &payload) != nil || len(payload.Playlists) != 2 || payload.Playlists[0].Name != "Backup vocals" || payload.Playlists[1].Name != "Library" {
		t.Fatalf("unexpected picker: %s", response.Body)
	}
	if rows, err := app.spotify.library(context.Background()); err != nil || len(rows) != 4 {
		t.Fatalf("backup discovery lost entries: %v %v", rows, err)
	}
}
