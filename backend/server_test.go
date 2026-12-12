package main

import (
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
	w := send(t, app, http.MethodPost, "/api/session", `{"owner_key":"`+app.cfg.ownerKey+`"}`, nil)
	if w.Code != http.StatusNoContent || len(w.Result().Cookies()) != 1 {
		t.Fatalf("sign in: %d %s", w.Code, w.Body)
	}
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
				if r.Form.Get("code") != "test-code" || r.Form.Get("redirect_uri") != "https://pi.example/spotify-shuffle/auth/callback" {
					t.Fatalf("unexpected token exchange: %v", r.Form)
				}
				return upstream(200, `{"access_token":"original","refresh_token":"saved","expires_in":3600}`)
			case "refresh_token":
				switch r.Form.Get("refresh_token") {
				case "saved":
					return upstream(200, `{"access_token":"new","refresh_token":"rotated","expires_in":3600}`)
				case "rotated":
					return upstream(200, `{"access_token":"replacement","expires_in":3600}`)
				}
				t.Fatalf("wrong refresh token: %v", r.Form)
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
	owner := ownerSession(t, app)
	login := send(t, app, http.MethodGet, "/auth/login", "", func(r *http.Request) { r.AddCookie(owner) })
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
	cookies := func(r *http.Request) { r.AddCookie(owner); r.AddCookie(stateCookie) }
	bad := send(t, app, http.MethodGet, "/auth/callback?code=test-code&state=wrong", "", cookies)
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("callback accepted wrong state: %d", bad.Code)
	}
	callback := send(t, app, http.MethodGet, "/auth/callback?code=test-code&state="+url.QueryEscape(state), "", cookies)
	if callback.Code != http.StatusSeeOther || callback.Header().Get("Location") != "/spotify-shuffle/" {
		t.Fatalf("callback: %d %s", callback.Code, callback.Body)
	}
	saved, err := readState(app.cfg.stateFile)
	if err != nil || saved.RefreshToken != "saved" {
		t.Fatalf("saved connection: %+v, %v", saved, err)
	}
	app.spotify = &spotifyClient{
		cfg: app.cfg, token: oauth2.Token{RefreshToken: saved.RefreshToken}, http: app.spotify.http,
	}
	session := send(t, app, http.MethodGet, "/api/session", "", func(r *http.Request) { r.AddCookie(owner) })
	if session.Code != http.StatusOK || !strings.Contains(session.Body.String(), `"connected":true`) {
		t.Fatalf("session after restart: %d %s", session.Code, session.Body)
	}
	saved, err = readState(app.cfg.stateFile)
	if err != nil || saved.RefreshToken != "rotated" {
		t.Fatalf("rotated token was not saved: %v", err)
	}
	playlists := send(t, app, http.MethodGet, "/api/playlists", "", func(r *http.Request) { r.AddCookie(owner) })
	if playlists.Code != http.StatusOK || playlists.Body.String() != "{\"playlists\":[]}\n" {
		t.Fatalf("playlist request after 401: %d %s", playlists.Code, playlists.Body)
	}
	saved, err = readState(app.cfg.stateFile)
	if err != nil || saved.RefreshToken != "rotated" {
		t.Fatalf("refresh token was lost when Spotify omitted its replacement: %v", err)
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
		switch progress.Stage {
		case "done":
			return
		case "error":
			t.Fatalf("background shuffle failed: %+v", progress)
		}
	}
	t.Fatal("background shuffle did not finish")
}
