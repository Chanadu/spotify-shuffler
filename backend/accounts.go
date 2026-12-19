package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

// Each account has an independent Spotify client, edit lock, jobs and
// checkpoint files. Only the original account uses the legacy state path.
func accountKey(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

func (a *appServer) accountFile(key string) string {
	return filepath.Join(a.cfg.stateFile+".accounts", key+".json")
}

func (a *appServer) newAccount(key string, state diskState) *appServer {
	cfg := a.cfg
	cfg.stateFile = a.accountFile(key)
	cfg.ownerKey = a.sign("account:" + key)
	return &appServer{cfg: cfg, prefix: key + ".", spotify: &spotifyClient{
		cfg: cfg, http: a.spotify.http, accountID: state.AccountID, userID: state.UserID, displayName: state.DisplayName,
		pkce: state.PKCE, token: oauth2.Token{RefreshToken: state.RefreshToken},
	}}
}

func (a *appServer) restoreAccounts() error {
	dir := a.cfg.stateFile + ".accounts"
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, file := range files {
		key, ok := strings.CutSuffix(file.Name(), ".json")
		if !ok || len(key) != 64 {
			continue
		}
		state, err := readState(a.accountFile(key))
		if err != nil {
			return err
		}
		if state.AccountID == "" || state.UserID == "" || key != accountKey(state.AccountID) {
			return errors.New("invalid saved Spotify account")
		}
		worker := a.newAccount(key, state)
		a.accounts.Store(key, worker)
		worker.restoreFastJob()
	}
	return nil
}

// The prefix selects a candidate only. Its session or playlist-specific
// shortcut must still validate under that account's signing key.
func (a *appServer) accountFor(r *http.Request) *appServer {
	var value string
	if cookie, err := r.Cookie(sessionCookie); err == nil {
		value = cookie.Value
	}
	if scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "Bearer") {
		value = token
	}
	if key, _, ok := strings.Cut(value, "."); ok && len(key) == 64 {
		if worker, found := a.accounts.Load(key); found {
			return worker.(*appServer)
		}
	}
	return a
}

func (a *appServer) connectAccount(ctx context.Context, code string) (*appServer, error) {
	s := a.spotify
	ctx = context.WithValue(ctx, oauth2.HTTPClient, s.http)
	access, err := s.oauthConfig().Exchange(ctx, code)
	if err != nil {
		return nil, safeTokenError(err)
	}
	return a.connectToken(ctx, access, false)
}

func (a *appServer) connectToken(ctx context.Context, access *oauth2.Token, pkce bool) (*appServer, error) {
	s := a.spotify
	profile, err := s.profile(ctx, access.AccessToken)
	if err != nil {
		return nil, err
	}

	key := accountKey(profile.AccountID)
	worker := a
	s.mu.Lock()
	legacyID, legacyToken := s.accountID, s.token.RefreshToken
	s.mu.Unlock()
	// Existing installations can prove ownership with the refresh token they already saved.
	if legacyID == "" && legacyToken != "" {
		token, err := s.accessToken(ctx, "")
		if err == nil {
			legacy, err := s.profile(ctx, token)
			if err != nil {
				return nil, err
			}
			legacyID = legacy.AccountID
		} else if !errors.Is(err, errDisconnected) {
			return nil, err
		}
	}
	if profile.AccountID != legacyID {
		if err := os.MkdirAll(a.cfg.stateFile+".accounts", 0700); err != nil {
			return nil, err
		}
		value, _ := a.accounts.LoadOrStore(key, a.newAccount(key, diskState{AccountID: profile.AccountID}))
		worker = value.(*appServer)
	}
	if !worker.edit.TryLock() {
		return nil, &shuffleError{http.StatusConflict, "shuffle_running", "Wait for your shuffle to finish before reconnecting."}
	}
	defer worker.edit.Unlock()
	client := worker.spotify
	client.mu.Lock()
	defer client.mu.Unlock()
	if err := client.storeToken(access, true, profile.AccountID, profile.ID, &profile.DisplayName, pkce); err != nil {
		return nil, err
	}
	return worker, nil
}

func (a *appServer) logout(w http.ResponseWriter, r *http.Request) {
	if !readJSON(w, r, &struct{}{}) {
		return
	}
	a.setCookie(w, sessionCookie, "", -1)
	a.setCookie(w, oauthCookie, "", -1)
	w.WriteHeader(http.StatusNoContent)
}

// Legacy state predates the public Spotify user ID used in playlist.owner.
func (s *spotifyClient) playlistUser(ctx context.Context) (string, error) {
	s.mu.Lock()
	id := s.userID
	s.mu.Unlock()
	if id != "" {
		return id, nil
	}
	var profile spotifyProfile
	if err := s.api(ctx, http.MethodGet, "/me", nil, &profile); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if profile.ID == "" || profile.AccountID == "" || (s.accountID != "" && profile.AccountID != s.accountID) {
		return "", errDisconnected
	}
	if err := s.storeToken(&s.token, true, profile.AccountID, profile.ID, &profile.DisplayName, s.pkce); err != nil {
		return "", err
	}
	return profile.ID, nil
}

// Older saved accounts have no display name field. Cache even an empty name
// so a Spotify profile without a name doesn't cost a request on every load.
func (s *spotifyClient) sessionIdentity(ctx context.Context, access string) (string, *string) {
	s.mu.Lock()
	if s.displayName != nil || access == "" {
		defer s.mu.Unlock()
		return s.userID, s.displayName
	}
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	profile, err := s.profile(ctx, access)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil && s.displayName == nil && s.token.AccessToken == access &&
		(s.accountID == "" || s.accountID == profile.AccountID) && (s.userID == "" || s.userID == profile.ID) {
		// A failed metadata write must not prevent an existing session from loading.
		if err := s.storeToken(&s.token, true, profile.AccountID, profile.ID, &profile.DisplayName, s.pkce); err != nil {
			return s.userID, &profile.DisplayName
		}
	}
	return s.userID, s.displayName
}
