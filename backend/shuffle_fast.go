package main

import (
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"net/http"
	"slices"
	"time"
)

func (s *spotifyClient) shuffleFast(ctx context.Context, id string, report func(result) error) (result, error) {
	var progress result
	var err error
	for _, delay := range []time.Duration{0, 300 * time.Millisecond, time.Second} {
		if err := waitForSpotifyRead(ctx, delay); err != nil {
			return progress, err
		}
		progress, err = s.runFastShuffle(ctx, id, report)
		var network net.Error
		var spotify *spotifyError
		if ctx.Err() != nil || (!errors.As(err, &network) && (!errors.As(err, &spotify) || spotify.status < 500)) {
			return progress, err
		}
		update := progress
		update.Stage = "reconciling"
		if err := report(update); err != nil {
			return progress, err
		}
	}
	return progress, err
}

func (s *spotifyClient) runFastShuffle(ctx context.Context, id string, report func(result) error) (result, error) {
	state, err := s.loadFastState()
	if err != nil {
		return result{}, err
	}
	if state.Run == nil || state.Run.PlaylistID != id {
		return result{}, errors.New("fast shuffle is missing its saved job")
	}
	if plan := state.Run.Plan; plan != nil {
		if err := s.verifyRecoveryBackup(ctx, state); err != nil {
			progress := plan.Backup
			progress.backupVerified = progress.BackupPlaylistID != ""
			progress.sourceMayHaveChanged = plan.Next > 0 || plan.Pending
			return progress, err
		}
		return s.executeSourceShuffle(ctx, state, report)
	}

	path := "/playlists/" + id
	source, err := s.readPlaylistDetails(ctx, path)
	if err != nil {
		return result{}, copySourceError(err)
	}
	total := *source.Items.Total
	if total < 2 {
		return result{}, &shuffleError{http.StatusUnprocessableEntity, "playlist_too_short", "Choose a playlist with at least two items."}
	}
	entries, err := s.readInventory(ctx, state, id, source)
	if err != nil {
		return result{}, copySourceError(err)
	}

	// Source positions give duplicate entries separate identities.
	order := rand.Perm(total)
	target := playlistItemsAt(entries, order)

	var progress result
	var originalURIs []string
	for _, entry := range entries {
		if entry.copyable() {
			originalURIs = append(originalURIs, entry.URI)
		}
	}
	if len(originalURIs) > 0 {
		if err := s.backUpPlaylist(ctx, state, id, source, originalURIs, &progress, report); err != nil {
			return progress, err
		}
	}
	// Keep an independent, private catalog inventory and local entry manifest.
	// A repeat shuffle with the same items can reuse this record as well.
	if previous, ok := state.ServerBackups[id]; !ok || !sameInventory(previous.Items, entries) {
		state.ServerBackups[id] = cachedPlaylist{Snapshot: source.ID, Items: entries}
	}
	ops := planSourceShuffle(entries, order)
	simulated := entries
	for _, op := range ops {
		simulated, err = op.apply(simulated)
		if err != nil {
			return result{}, err
		}
	}
	if !slices.Equal(simulated, target) {
		return result{}, errors.New("shuffle plan did not preserve the target playlist")
	}
	state.Run.Plan = &fastPlan{sourceLoaded: true, Snapshot: source.ID, Current: entries, Target: target, Operations: ops, Backup: progress}
	if err := state.save(); err != nil {
		return progress, err
	}
	return s.executeSourceShuffle(ctx, state, report)
}

func (s *spotifyClient) verifyRecoveryBackup(ctx context.Context, state *fastState) error {
	plan := state.Run.Plan
	id := plan.Backup.BackupPlaylistID
	if id == "" {
		return nil
	}
	details, err := s.readPlaylistDetails(ctx, "/playlists/"+id)
	if err != nil {
		return err
	}
	items, err := s.readInventory(ctx, state, id, details)
	if err != nil {
		return err
	}
	var expected []playlistItem
	for _, item := range plan.Target {
		if item.copyable() {
			expected = append(expected, item)
		}
	}
	if !sameInventory(items, expected) {
		return &shuffleError{http.StatusConflict, "backup_changed", "The recovery backup changed. Restore its Spotify items before resuming this shuffle."}
	}
	return state.save()
}

func (s *spotifyClient) applyShuffleOperation(ctx context.Context, path, snapshot string, op shuffleOperation) (string, error) {
	switch op.Kind {
	case removeItems:
		return s.removePlaylistItems(ctx, path, op.URIs)
	case writeItems:
		return s.insertPlaylistItems(ctx, path, op.URIs, &op.Position)
	default:
		var updated playlistSnapshot
		move := playlistMove{RangeStart: op.From, InsertBefore: op.Position, RangeLength: op.Length, SnapshotID: snapshot}
		if err := s.api(ctx, http.MethodPut, path+"/items", move, &updated); err != nil {
			return "", err
		}
		if updated.ID == "" {
			return "", errors.New("Spotify returned a move without a new snapshot")
		}
		return updated.ID, nil
	}
}

func (s *spotifyClient) removePlaylistItems(ctx context.Context, path string, uris []string) (string, error) {
	type item struct {
		URI string `json:"uri"`
	}
	items := make([]item, 0, len(uris))
	for _, uri := range uris {
		items = append(items, item{URI: uri})
	}
	// Spotify accepted a supplied snapshot but left the items untouched in
	// live testing. The caller guards the live version and verifies the result.
	payload := struct {
		Items []item `json:"items"`
	}{Items: items}
	var updated playlistSnapshot
	if err := s.api(ctx, http.MethodDelete, path+"/items", payload, &updated); err != nil {
		return "", err
	}
	if updated.ID == "" {
		return "", errors.New("Spotify returned a removal without a new snapshot")
	}
	return updated.ID, nil
}

func playlistItemsAt(entries []playlistItem, positions []int) []playlistItem {
	items := make([]playlistItem, 0, len(positions))
	for _, position := range positions {
		items = append(items, entries[position])
	}
	return items
}

func (s *spotifyClient) verifyPlaylistOrder(ctx context.Context, path, snapshot string, expected []playlistItem) error {
	if snapshot == "" {
		return errors.New("Spotify did not provide a snapshot to verify the playlist")
	}
	actual, err := s.readPlaylistItems(ctx, path, len(expected), snapshot)
	if err != nil {
		return err
	}
	if !slices.Equal(actual, expected) {
		return &shuffleError{http.StatusConflict, "playlist_order_mismatch", "The order saved by Spotify did not match the expected order."}
	}
	return nil
}
