package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const playlistBatchSize = 100

var spotifyItemURI = regexp.MustCompile(`^spotify:(track|episode):[A-Za-z0-9]{22}$`)

type playlistDetails struct {
	playlistSnapshot
	Owner struct{ ID string }
	Name  string
	Items struct{ Total *int }
}

func (s *spotifyClient) readPlaylistDetails(ctx context.Context, path string) (playlistDetails, error) {
	var playlist playlistDetails
	fields := url.Values{"fields": {"name,snapshot_id,items(total),owner(id)"}}
	if err := s.api(ctx, http.MethodGet, path+"?"+fields.Encode(), nil, &playlist); err != nil {
		return playlist, err
	}
	user, err := s.playlistUser(ctx)
	if err != nil {
		return playlist, err
	}
	if playlist.Owner.ID != user {
		return playlist, &shuffleError{http.StatusForbidden, "playlist_not_owned", "Choose a playlist you own."}
	}
	if playlist.Items.Total == nil || playlist.ID == "" {
		return playlist, &shuffleError{http.StatusForbidden, "playlist_unavailable", "Spotify did not provide this playlist’s items."}
	}
	return playlist, nil
}

type playlistItem struct {
	URI   string `json:"uri,omitempty"`
	Local bool   `json:"local,omitempty"`
}

func (item playlistItem) localFile() bool {
	return item.Local && strings.HasPrefix(item.URI, "spotify:local:")
}

func (item playlistItem) copyable() bool {
	return !item.Local && spotifyItemURI.MatchString(item.URI)
}

func (s *spotifyClient) readPlaylistItems(ctx context.Context, path string, total int, snapshotID string) ([]playlistItem, error) {
	entries, err := s.readPlaylistPages(ctx, path, total)
	if err != nil {
		return nil, err
	}
	return entries, s.checkPlaylistSnapshot(ctx, path, snapshotID)
}

func (s *spotifyClient) readPlaylistPages(ctx context.Context, path string, total int) ([]playlistItem, error) {
	type playable struct {
		URI        string
		IsLocal    bool                 `json:"is_local"`
		LinkedFrom struct{ URI string } `json:"linked_from"`
	}
	var entries []playlistItem
	fields := url.Values{
		"limit":            {strconv.Itoa(playlistBatchSize)},
		"additional_types": {"track,episode"},
		"fields":           {"next,items(is_local,item(uri,is_local,linked_from(uri)),track(uri,is_local,linked_from(uri)))"},
	}
	for {
		fields.Set("offset", strconv.Itoa(len(entries)))
		var page struct {
			Next  string
			Items []struct {
				IsLocal bool `json:"is_local"`
				Item    *playable
				Track   *playable
			}
		}
		if err := s.api(ctx, http.MethodGet, path+"/items?"+fields.Encode(), nil, &page); err != nil {
			return nil, err
		}
		for _, entry := range page.Items {
			item := entry.Item
			if item == nil {
				item = entry.Track
			}
			if item == nil {
				entries = append(entries, playlistItem{Local: entry.IsLocal})
				continue
			}
			uri := item.URI
			if item.LinkedFrom.URI != "" {
				uri = item.LinkedFrom.URI
			}
			entries = append(entries, playlistItem{URI: uri, Local: entry.IsLocal || item.IsLocal || strings.HasPrefix(uri, "spotify:local:")})
		}
		if page.Next == "" && len(entries) == total {
			return entries, nil
		}
		if page.Next == "" || len(page.Items) == 0 || len(entries) >= total {
			return nil, &shuffleError{http.StatusConflict, "playlist_changed", "Spotify returned an unexpected playlist item count or page. Check the playlist before trying again."}
		}
	}
}

func (s *spotifyClient) readPlaylistSnapshot(ctx context.Context, path string) (string, error) {
	var current playlistSnapshot
	if err := s.api(ctx, http.MethodGet, path+"?fields=snapshot_id", nil, &current); err != nil {
		return "", err
	}
	if current.ID == "" {
		return "", &shuffleError{http.StatusConflict, "playlist_changed", "Spotify did not report the playlist version."}
	}
	return current.ID, nil
}

func (s *spotifyClient) checkPlaylistSnapshot(ctx context.Context, path, expected string) error {
	current, err := s.readPlaylistSnapshot(ctx, path)
	if err != nil {
		return err
	}
	if current != expected {
		return &shuffleError{http.StatusConflict, "playlist_changed", "Spotify reported a different playlist version. Check the playlist before trying again."}
	}
	return nil
}

func (s *spotifyClient) createPrivatePlaylist(ctx context.Context, sourceID, name string) (string, error) {
	create := struct {
		Name   string `json:"name"`
		Public bool   `json:"public"`
	}{Name: name}
	var destination struct{ ID string }
	if err := s.api(ctx, http.MethodPost, "/me/playlists", create, &destination); err != nil {
		return "", err
	}
	if !spotifyID.MatchString(destination.ID) || destination.ID == sourceID {
		return "", errors.New("Spotify returned an invalid ID for the new playlist")
	}
	return destination.ID, nil
}

func (s *spotifyClient) addPlaylistItems(ctx context.Context, path string, uris []string) (string, error) {
	return s.insertPlaylistItems(ctx, path, uris, nil)
}

func (s *spotifyClient) insertPlaylistItems(ctx context.Context, path string, uris []string, position *int) (string, error) {
	items := struct {
		URIs     []string `json:"uris"`
		Position *int     `json:"position,omitempty"`
	}{URIs: uris, Position: position}
	var snapshot playlistSnapshot
	if err := s.api(ctx, http.MethodPost, path+"/items", items, &snapshot); err != nil {
		return "", err
	}
	if snapshot.ID == "" {
		return "", errors.New("Spotify returned an add without a new snapshot")
	}
	return snapshot.ID, nil
}

func copySourceError(err error) error {
	if hasStatus(err, http.StatusForbidden) || hasStatus(err, http.StatusNotFound) {
		return &shuffleError{http.StatusForbidden, "playlist_unavailable", "Spotify did not allow this playlist’s items to be read. Choose a playlist you can access."}
	}
	return err
}
