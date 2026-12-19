package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

type config struct {
	base         string
	prefix       string
	secure       bool
	listen       string
	stateFile    string
	ownerKey     string
	clientID     string
	clientSecret string
}

func loadConfig() (config, error) {
	cfg := config{
		listen:       os.Getenv("SHUFFLE_LISTEN"),
		stateFile:    os.Getenv("SHUFFLE_STATE_FILE"),
		ownerKey:     os.Getenv("SHUFFLE_OWNER_KEY"),
		clientID:     os.Getenv("SPOTIFY_CLIENT_ID"),
		clientSecret: os.Getenv("SPOTIFY_CLIENT_SECRET"),
	}
	if cfg.listen == "" {
		cfg.listen = "127.0.0.1:8080"
	}
	if cfg.stateFile == "" {
		cfg.stateFile = "shuffle-state.json"
	}
	if cfg.clientID == "" || cfg.clientSecret == "" || len(cfg.ownerKey) < 32 {
		return cfg, errors.New("set SPOTIFY_CLIENT_ID, SPOTIFY_CLIENT_SECRET, and a random SHUFFLE_OWNER_KEY of at least 32 characters")
	}
	base, err := url.Parse(strings.TrimRight(os.Getenv("SHUFFLE_BASE_URL"), "/"))
	if err != nil || base.Host == "" || base.User != nil || base.RawQuery != "" || base.ForceQuery ||
		base.Fragment != "" || base.EscapedPath() != base.Path || strings.Contains(base.Path, "//") ||
		filepath.ToSlash(filepath.Clean(base.Path)) != base.Path && base.Path != "" {
		return cfg, errors.New("set SHUFFLE_BASE_URL to the public URL, including its path prefix")
	}
	cfg.secure = base.Scheme == "https"
	ip := net.ParseIP(base.Hostname())
	if !cfg.secure && (base.Scheme != "http" || ip == nil || !ip.IsLoopback()) {
		return cfg, errors.New("SHUFFLE_BASE_URL requires HTTPS or a literal loopback IP for HTTP")
	}
	cfg.base, cfg.prefix = base.String(), base.Path
	return cfg, nil
}

type diskState struct {
	DisplayName  *string `json:"display_name,omitempty"`
	PKCE         bool    `json:"pkce,omitempty"`
	UserID       string  `json:"user_id,omitempty"`
	RefreshToken string  `json:"refresh_token"`
	AccountID    string  `json:"account_id,omitempty"`
}

func readState(path string) (diskState, error) {
	var state diskState
	err := readPrivateJSON(path, &state)
	return state, err
}

func readPrivateJSON(path string, value any) error {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return errors.New("state file must be a private regular file (chmod 600)")
	}
	return json.NewDecoder(file).Decode(value)
}

func writeState(path string, state diskState) error {
	return writePrivateJSON(path, state)
}

func writePrivateJSON(path string, value any) error {
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, ".shuffle-state-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if err := json.NewEncoder(file).Encode(value); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}
	state, err := readState(cfg.stateFile)
	if err != nil {
		log.Fatal(fmt.Errorf("load Spotify state: %w", err))
	}
	app := appServer{
		cfg: cfg,
		spotify: &spotifyClient{
			cfg: cfg, pkce: state.PKCE, token: oauth2.Token{RefreshToken: state.RefreshToken}, accountID: state.AccountID, userID: state.UserID, displayName: state.DisplayName,
			http: &http.Client{
				Timeout: 15 * time.Second,
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
			},
		},
	}
	if err := app.restoreAccounts(); err != nil {
		log.Fatal(err)
	}
	app.restoreFastJob()
	server := &http.Server{
		Addr: cfg.listen, Handler: app.routes(),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 135 * time.Second, IdleTimeout: 60 * time.Second,
	}
	log.Printf("Spotify Shuffler listening on %s", cfg.listen)
	log.Fatal(server.ListenAndServe())
}
