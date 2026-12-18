package main

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"net/url"
)

type playlistSnapshot struct {
	ID string `json:"snapshot_id"`
}

type playlistMove struct {
	RangeStart   int    `json:"range_start"`
	InsertBefore int    `json:"insert_before"`
	RangeLength  int    `json:"range_length,omitempty"`
	SnapshotID   string `json:"snapshot_id,omitempty"`
}

func (s *spotifyClient) shuffle(ctx context.Context, id string, report func(result) error) (result, error) {
	path := "/playlists/" + id
	fields := url.Values{"fields": {"snapshot_id,items(total)"}}
	var playlist struct {
		playlistSnapshot
		Items struct{ Total *int }
	}
	if err := s.api(ctx, http.MethodGet, path+"?"+fields.Encode(), nil, &playlist); err != nil {
		return result{}, playlistEditError(err)
	}
	if playlist.Items.Total == nil {
		return result{}, &shuffleError{http.StatusForbidden, "playlist_unavailable", "Spotify did not provide this playlist’s items. Choose a playlist you can edit."}
	}
	total := *playlist.Items.Total
	if total < 2 {
		return result{}, &shuffleError{http.StatusUnprocessableEntity, "playlist_too_short", "Choose a playlist with at least two items."}
	}
	if playlist.ID == "" {
		return result{}, errors.New("Spotify returned a playlist without a snapshot")
	}

	progress := result{Stage: "reordering", Total: &total}
	if err := report(progress); err != nil {
		return progress, err
	}
	moved := false
	// Select one remaining entry at random and move it into the next position.
	// A move preserves the original entry even when its URI is missing or duplicated.
	for position := 0; position < total-1; position++ {
		from := position + rand.IntN(total-position)
		if !moved && position == total-2 {
			from = position + 1
		}
		if from != position {
			move := playlistMove{RangeStart: from, InsertBefore: position, SnapshotID: playlist.ID}
			var updated playlistSnapshot
			if err := s.api(ctx, http.MethodPut, path+"/items", move, &updated); err != nil {
				return progress, playlistEditError(err)
			}
			if updated.ID == "" {
				return progress, errors.New("Spotify returned a move without a new snapshot")
			}
			playlist.ID = updated.ID
			moved = true
		}
		progress.Loaded = position + 1
		if err := report(progress); err != nil {
			return progress, err
		}
	}
	return result{Stage: "done", Loaded: total, Total: &total, Tracks: total}, nil
}

func playlistEditError(err error) error {
	switch {
	case hasStatus(err, http.StatusForbidden), hasStatus(err, http.StatusNotFound):
		return &shuffleError{http.StatusForbidden, "playlist_unavailable", "Spotify did not allow this playlist to be edited. Choose a playlist you can edit or reconnect Spotify to grant editing access."}
	case hasStatus(err, http.StatusBadRequest), hasStatus(err, http.StatusConflict):
		return &shuffleError{http.StatusConflict, "playlist_changed", "Spotify could not move an item. Check the playlist before trying again."}
	default:
		return err
	}
}
