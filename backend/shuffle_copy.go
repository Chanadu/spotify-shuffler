package main

import (
	"context"
	"math/rand/v2"
	"net/http"
	"slices"
)

func (s *spotifyClient) shuffleCopy(ctx context.Context, id string, report func(result) error) (result, error) {
	path := "/playlists/" + id
	source, err := s.readPlaylistDetails(ctx, path)
	if err != nil {
		return result{}, copySourceError(err)
	}
	total := *source.Items.Total
	if total < 2 {
		return result{}, &shuffleError{http.StatusUnprocessableEntity, "playlist_too_short", "Choose a playlist with at least two items."}
	}
	entries, err := s.readPlaylistItems(ctx, path, total, source.ID)
	if err != nil {
		return result{}, copySourceError(err)
	}
	uris := make([]string, 0, total)
	for _, entry := range entries {
		if !entry.copyable() {
			return result{}, &shuffleError{http.StatusUnprocessableEntity, "playlist_contains_uncopyable_items", "This playlist contains local files or unavailable items Spotify can’t add to a shuffled copy."}
		}
		uris = append(uris, entry.URI)
	}

	original := slices.Clone(uris)
	if slices.ContainsFunc(uris[1:], func(uri string) bool { return uri != uris[0] }) {
		for slices.Equal(uris, original) {
			rand.Shuffle(len(uris), func(i, j int) { uris[i], uris[j] = uris[j], uris[i] })
		}
	}

	progress := result{Stage: "copying", Total: &total}
	if err := report(progress); err != nil {
		return progress, err
	}
	destination, err := s.createPrivatePlaylist(ctx, id, source.Name+" (Shuffled copy)")
	if err != nil {
		return progress, err
	}
	progress.CopyPlaylistID = destination
	if err := report(progress); err != nil {
		return progress, err
	}
	for batch := range slices.Chunk(uris, playlistBatchSize) {
		if _, err := s.addPlaylistItems(ctx, "/playlists/"+destination, batch); err != nil {
			return progress, err
		}
		progress.Loaded += len(batch)
		if progress.Loaded < total {
			if err := report(progress); err != nil {
				return progress, err
			}
		}
	}
	progress.Stage = "done"
	progress.Tracks = total
	return progress, nil
}
