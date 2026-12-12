package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"golang.org/x/oauth2"
)

var errDisconnected = errors.New("Connect Spotify again from the setup page.")

const (
	spotifyAPI      = "https://api.spotify.com/v1"
	spotifyAccounts = "https://accounts.spotify.com"
)

type spotifyClient struct {
	cfg  config
	http *http.Client

	mu    sync.Mutex
	token oauth2.Token
}

type spotifyError struct {
	status     int
	retryAfter time.Duration
}

func (e *spotifyError) Error() string {
	return fmt.Sprintf("Spotify returned HTTP %d", e.status)
}

func hasStatus(err error, status int) bool {
	var upstream *spotifyError
	return errors.As(err, &upstream) && upstream.status == status
}

func (s *spotifyClient) oauthConfig() *oauth2.Config {
	return &oauth2.Config{
		ClientID: s.cfg.clientID, ClientSecret: s.cfg.clientSecret,
		RedirectURL: s.cfg.base + "/auth/callback",
		Scopes: []string{
			"playlist-read-private", "playlist-read-collaborative", "playlist-modify-private",
			"playlist-modify-public",
		},
		Endpoint: oauth2.Endpoint{
			AuthURL: spotifyAccounts + "/authorize", TokenURL: spotifyAccounts + "/api/token",
			AuthStyle: oauth2.AuthStyleInHeader,
		},
	}
}

func safeTokenError(err error) error {
	var response *oauth2.RetrieveError
	if errors.As(err, &response) {
		// The provider's response body can contain credentials.
		return &spotifyError{status: response.Response.StatusCode}
	}
	return err
}

func (s *spotifyClient) connect(ctx context.Context, code string) error {
	ctx = context.WithValue(ctx, oauth2.HTTPClient, s.http)
	access, err := s.oauthConfig().Exchange(ctx, code)
	if err != nil {
		return safeTokenError(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.storeToken(access, true)
}

// The caller holds s.mu while replacing the cached token.
func (s *spotifyClient) storeToken(token *oauth2.Token, persist bool) error {
	if !token.Expiry.After(time.Now()) || token.RefreshToken == "" {
		return errors.New("Spotify returned an incomplete token")
	}
	if persist {
		if err := writeState(s.cfg.stateFile, diskState{RefreshToken: token.RefreshToken}); err != nil {
			return err
		}
	}
	s.token = *token
	return nil
}

func (s *spotifyClient) accessToken(ctx context.Context, rejected string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token.RefreshToken == "" {
		return "", errDisconnected
	}
	if s.token.AccessToken != rejected && time.Until(s.token.Expiry) > 30*time.Second {
		return s.token.AccessToken, nil
	}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, s.http)
	// A refresh-only seed forces a new access token after expiry or a 401.
	seed := &oauth2.Token{RefreshToken: s.token.RefreshToken}
	access, err := s.oauthConfig().TokenSource(ctx, seed).Token()
	if err != nil {
		var upstream *oauth2.RetrieveError
		if errors.As(err, &upstream) && upstream.ErrorCode == "invalid_grant" {
			return "", errDisconnected
		}
		return "", safeTokenError(err)
	}
	if err := s.storeToken(access, access.RefreshToken != s.token.RefreshToken); err != nil {
		return "", err
	}
	return access.AccessToken, nil
}

func (s *spotifyClient) apiRequest(ctx context.Context, access, method, path string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, spotifyAPI+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+access)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		seconds, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		return &spotifyError{status: resp.StatusCode, retryAfter: time.Duration(seconds) * time.Second}
	}
	if resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
}

func (s *spotifyClient) api(ctx context.Context, method, path string, payload, out any) error {
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return err
		}
	}
	rejected := ""
	canRefresh := true
	for {
		access, err := s.accessToken(ctx, rejected)
		if err != nil {
			return err
		}
		err = s.apiRequest(ctx, access, method, path, body, out)
		if canRefresh && hasStatus(err, http.StatusUnauthorized) {
			rejected, canRefresh = access, false
			continue
		}
		var limit *spotifyError
		if !errors.As(err, &limit) || limit.status != http.StatusTooManyRequests || limit.retryAfter <= 0 {
			return err
		}
		rejected, canRefresh = "", false
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(limit.retryAfter):
		}
	}
}

type libraryPlaylist struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ImageURL   string `json:"image_url,omitempty"`
	TrackCount *int   `json:"track_count"`
}

func (s *spotifyClient) library(ctx context.Context) ([]libraryPlaylist, error) {
	type playlist struct {
		ID     string
		Name   string
		Items  struct{ Total *int }
		Images []struct{ URL string }
	}
	rows := make([]libraryPlaylist, 0)
	for offset := 0; ; {
		var p struct {
			Items []playlist
			Next  string
		}
		path := "/me/playlists?limit=50&offset=" + strconv.Itoa(offset)
		if err := s.api(ctx, http.MethodGet, path, nil, &p); err != nil {
			return rows, err
		}
		for _, item := range p.Items {
			if !spotifyID.MatchString(item.ID) {
				continue
			}
			entry := libraryPlaylist{ID: item.ID, Name: item.Name, TrackCount: item.Items.Total}
			if len(item.Images) > 0 {
				entry.ImageURL = item.Images[0].URL
			}
			rows = append(rows, entry)
		}
		if p.Next == "" {
			return rows, nil
		}
		if len(p.Items) == 0 {
			return rows, errors.New("Spotify returned an empty page with a next page")
		}
		offset += len(p.Items)
	}
}
