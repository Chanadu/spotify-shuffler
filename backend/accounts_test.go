package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func signInTestAccount(t *testing.T, app *appServer, code string) *http.Cookie {
	t.Helper()
	login := send(t, app, "GET", "/auth/login", "", nil)
	state := login.Result().Cookies()[0]
	reply := send(t, app, "GET", "/auth/callback?code="+code+"&state="+state.Value, "", func(r *http.Request) { r.AddCookie(state) })
	if reply.Code != 303 {
		t.Fatalf("sign-in failed: %d %s", reply.Code, reply.Body)
	}
	for _, c := range reply.Result().Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			return c
		}
	}
	t.Fatalf("missing session for %s", code)
	return nil
}

func TestSeparateSpotifyAccounts(t *testing.T) {
	const aliceID = "aaaaaaaaaaaaaaaaaaaaaa"
	const bobID = "bbbbbbbbbbbbbbbbbbbbbb"
	playlist := func(id string) string { return `{"playlist_id":"` + id + `"}` }
	var writes []string
	transport := func(r *http.Request) (*http.Response, error) {
		user := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch r.URL.Path {
		case "/api/token":
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			name := r.Form.Get("code")
			if name == "" {
				name = strings.TrimPrefix(r.Form.Get("refresh_token"), "refresh-")
			}
			return upstream(200, fmt.Sprintf(`{"access_token":%q,"refresh_token":"refresh-%s","expires_in":3600}`, name, name))
		case "/v1/me":
			return upstream(200, fmt.Sprintf(`{"account_id":"account-%s","id":%q}`, user, user))
		case "/v1/me/playlists":
			return upstream(200, `{"items":[{"id":"`+aliceID+`","name":"Alice","owner":{"id":"alice"}},{"id":"`+bobID+`","name":"Bob","owner":{"id":"bob"}}]}`)
		case "/v1/playlists/" + aliceID, "/v1/playlists/" + bobID:
			owner := "alice"
			if strings.HasSuffix(r.URL.Path, bobID) {
				owner = "bob"
			}
			return upstream(200, fmt.Sprintf(`{"owner":{"id":%q},"snapshot_id":"one","items":{"total":2}}`, owner))
		case "/v1/playlists/" + aliceID + "/items", "/v1/playlists/" + bobID + "/items":
			if r.Method != "PUT" {
				t.Fatalf("unexpected method %s", r.Method)
			}
			writes = append(writes, user)
			return upstream(200, `{"snapshot_id":"two"}`)
		default:
			t.Fatalf("unexpected request %s", r.URL.Path)
			return nil, nil
		}
	}
	app := testApp(t, transport)
	alice := signInTestAccount(t, app, "alice")
	bob := signInTestAccount(t, app, "bob")
	auth := func(c *http.Cookie) func(*http.Request) { return func(r *http.Request) { r.AddCookie(c) } }
	for cookie, name := range map[*http.Cookie]string{alice: "Alice", bob: "Bob"} {
		resp := send(t, app, "GET", "/api/playlists", "", auth(cookie))
		var data struct{ Playlists []libraryPlaylist }
		if json.Unmarshal(resp.Body.Bytes(), &data) != nil || len(data.Playlists) != 1 || data.Playlists[0].Name != name {
			t.Fatalf("wrong library: %s", resp.Body)
		}
	}
	worker := func(c *http.Cookie) *appServer {
		r := &http.Request{Header: http.Header{}}
		r.AddCookie(c)
		return app.accountFor(r)
	}
	a, b := worker(alice), worker(bob)
	if a == b || a == app || b == app || a.cfg.stateFile == b.cfg.stateFile {
		t.Fatal("accounts shared a worker or state file")
	}
	a.edit.Lock()
	reply := send(t, app, "POST", "/shuffle", playlist(bobID), auth(bob))
	a.edit.Unlock()
	if reply.Code != 200 || len(writes) != 1 || writes[0] != "bob" {
		t.Fatalf("Bob's shuffle blocked or used wrong token: %s", reply.Body)
	}
	if denied := send(t, app, "POST", "/shuffle", playlist(bobID), auth(alice)); denied.Code != 403 || len(writes) != 1 {
		t.Fatal("foreign playlist accepted")
	}
	a.lastJob = shuffleJob{id: "aliceJob", playlistID: aliceID, mode: fastReorderOriginal}
	for _, test := range []struct{ method, extra string }{{"GET", ""}, {"POST", "/cancel"}, {"POST", "/discard"}} {
		if resp := send(t, app, test.method, "/shuffle/status/aliceJob"+test.extra, "{}", auth(bob)); resp.Code != 404 {
			t.Fatalf("exposed another user's job: %s", resp.Body)
		}
	}
	forged := *alice
	forged.Value = strings.Replace(alice.Value, a.prefix, b.prefix, 1)
	if resp := send(t, app, "GET", "/api/playlists", "", auth(&forged)); resp.Code != 401 {
		t.Fatal("accepted forged session")
	}
	resp := send(t, app, "POST", "/api/shortcut", playlist(aliceID), auth(alice))
	var shortcut struct{ Authorization string }
	if err := json.Unmarshal(resp.Body.Bytes(), &shortcut); err != nil {
		t.Fatal(err)
	}
	state, err := a.spotify.loadFastState()
	if err != nil {
		t.Fatal(err)
	}
	state.Backups[aliceID] = "private-backup"
	state.Run = &fastRun{ID: "aliceJob", PlaylistID: aliceID, Terminal: &result{Stage: "done"}}
	if err := state.save(); err != nil {
		t.Fatal(err)
	}
	restarted := testApp(t, transport)
	restarted.cfg = app.cfg
	restarted.spotify.cfg = app.cfg
	if err := restarted.restoreAccounts(); err != nil {
		t.Fatal(err)
	}
	app = restarted
	for _, c := range []*http.Cookie{alice, bob} {
		resp := send(t, app, "GET", "/api/session", "", auth(c))
		if !strings.Contains(resp.Body.String(), `"connected":true`) || strings.Contains(resp.Body.String(), "aliceJob") != (c == alice) {
			t.Fatalf("wrong session after restart: %s", resp.Body)
		}
	}
	other, err := worker(bob).spotify.loadFastState()
	if err != nil || len(other.Backups) != 0 || other.Run != nil {
		t.Fatal("backup or job leaked across accounts")
	}
	resp = send(t, app, "POST", "/shuffle", playlist(aliceID), func(r *http.Request) { r.Header.Set("Authorization", shortcut.Authorization) })
	if resp.Code != 200 || len(writes) != 2 || writes[1] != "alice" {
		t.Fatalf("wrong shortcut user: %s", resp.Body)
	}
	resp = send(t, app, "POST", "/auth/logout", "{}", auth(alice))
	if resp.Code != 204 || resp.Result().Cookies()[0].MaxAge >= 0 {
		t.Fatal("cookie not cleared")
	}
	if resp := send(t, app, "GET", "/api/playlists", "", auth(bob)); resp.Code != 200 {
		t.Fatal("logout affected another user")
	}
}

func TestSpotifyAccessDenied(t *testing.T) {
	app := testApp(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/token" {
			return upstream(200, `{"access_token":"blocked","refresh_token":"unused","expires_in":3600}`)
		}
		return upstream(403, "not registered")
	})
	login := send(t, app, "GET", "/auth/login", "", nil)
	state := login.Result().Cookies()[0]
	reply := send(t, app, "GET", "/auth/callback?code=blocked&state="+state.Value, "", func(r *http.Request) { r.AddCookie(state) })
	if reply.Code != 303 || !strings.HasSuffix(reply.Header().Get("Location"), "#spotify-access-denied") {
		t.Fatal("missing Spotify access explanation")
	}
	for _, cookie := range reply.Result().Cookies() {
		if cookie.Name == sessionCookie && cookie.Value != "" {
			t.Fatal("created a session for a denied account")
		}
	}
}

func TestIOSLoginAndRefreshAfterRestart(t *testing.T) {
	refreshes := 0
	transport := func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/api/token":
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if r.Header.Get("Authorization") != "" || r.Form.Has("client_secret") || r.Form.Get("client_id") != "test-client" || r.Form.Get("grant_type") != "refresh_token" {
				t.Fatal("incorrect PKCE refresh credentials")
			}
			refreshes++
			switch r.Form.Get("refresh_token") {
			case "device":
				return upstream(200, `{"access_token":"first","refresh_token":"rotated","expires_in":3600}`)
			case "rotated":
				return upstream(200, `{"access_token":"second","expires_in":3600}`)
			}
		case "/v1/me":
			if r.Header.Get("Authorization") == "Bearer first" {
				return upstream(200, `{"account_id":"native","id":"listener","display_name":"Music Fan"}`)
			}
		}
		t.Fatalf("unexpected upstream request %s", r.URL.Path)
		return nil, nil
	}
	app := testApp(t, transport)
	cfg := send(t, app, "GET", "/auth/ios", "", nil)
	if cfg.Code != 200 || strings.TrimSpace(cfg.Body.String()) != `{"client_id":"test-client"}` {
		t.Fatal("invalid public client configuration")
	}
	login := send(t, app, "POST", "/auth/ios", `{"refresh_token":"device"}`, func(r *http.Request) { r.Header.Set("X-Shuffle-Client", "ios") })
	cookies := login.Result().Cookies()
	if login.Code != 204 || login.Body.Len() != 0 || len(cookies) != 1 || cookies[0].Name != sessionCookie || !cookies[0].Secure || !cookies[0].HttpOnly {
		t.Fatalf("invalid session response %d", login.Code)
	}
	restarted := testApp(t, transport)
	restarted.cfg.stateFile = app.cfg.stateFile
	if err := restarted.restoreAccounts(); err != nil {
		t.Fatal(err)
	}
	session := send(t, restarted, "GET", "/api/session", "", func(r *http.Request) { r.AddCookie(cookies[0]) })
	if session.Code != 200 || !strings.Contains(session.Body.String(), `"connected":true`) || !strings.Contains(session.Body.String(), `"user_id":"listener"`) || !strings.Contains(session.Body.String(), `"display_name":"Music Fan"`) || refreshes != 2 {
		t.Fatalf("session not restored: %s", session.Body.String())
	}
}

func TestIOSLoginRejectsUnverifiedRequests(t *testing.T) {
	calls := 0
	app := testApp(t, func(r *http.Request) (*http.Response, error) {
		calls++
		return upstream(400, `{"error":"invalid_grant"}`)
	})
	for _, tc := range []struct {
		client, origin, body string
		status               int
	}{
		{"", "", `{"refresh_token":"bad"}`, 403},
		{"ios", "https://example.org", `{"refresh_token":"bad"}`, 403},
		{"ios", "", `{"account_id":"forged","refresh_token":"bad"}`, 400},
		{"ios", "", `{}`, 400},
		{"ios", "", `{"refresh_token":"bad"}`, 401},
	} {
		reply := send(t, app, "POST", "/auth/ios", tc.body, func(r *http.Request) { r.Header.Set("X-Shuffle-Client", tc.client); r.Header.Set("Origin", tc.origin) })
		if reply.Code != tc.status || len(reply.Result().Cookies()) != 0 {
			t.Fatalf("expected %d without cookies, got %d", tc.status, reply.Code)
		}
	}
	if calls != 1 {
		t.Fatalf("unexpected grant attempts: %d", calls)
	}
}

func TestExistingSessionDisplayName(t *testing.T) {
	for _, tc := range []struct{ name, profile, want string }{
		{"named", `{"id":"me","account_id":"mine","display_name":"A Listener"}`, "A Listener"},
		{"unnamed", `{"id":"me","account_id":"mine","display_name":null}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			app := testApp(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/v1/me" {
					t.Fatalf("unexpected request %s", r.URL.Path)
				}
				calls++
				return upstream(200, tc.profile)
			})
			app.spotify.accountID = "mine"
			app.spotify.token.AccessToken = "access"
			app.spotify.token.RefreshToken = "refresh"
			app.spotify.token.Expiry = time.Now().Add(time.Hour)
			cookie := ownerSession(t, app)
			for range 2 {
				reply := send(t, app, "GET", "/api/session", "", func(r *http.Request) { r.AddCookie(cookie) })
				var got diskState
				if json.Unmarshal(reply.Body.Bytes(), &got) != nil || got.UserID != "me" || got.DisplayName == nil || *got.DisplayName != tc.want {
					t.Fatalf("wrong identity: %s", reply.Body.String())
				}
			}
			saved, err := readState(app.cfg.stateFile)
			if err != nil || saved.DisplayName == nil || *saved.DisplayName != tc.want || saved.RefreshToken != "refresh" || calls != 1 {
				t.Fatalf("profile not cached: %v, %d calls", err, calls)
			}
		})
	}
}
