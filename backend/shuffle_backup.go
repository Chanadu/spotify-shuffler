package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"time"
)

const backupSuffix = " — Backup"

type backupCandidate struct {
	id, snapshot string
	items        []playlistItem
}

type savedBackupPatch struct {
	ID   string
	Plan fastPlan
}

type stagedBackup struct {
	ID              string
	Items           []playlistItem
	Loaded          int
	PendingThrough  int
	PreviousID      string
	PreviousVersion string
}

func (s *spotifyClient) backUpPlaylist(ctx context.Context, state *fastState, id string, source playlistDetails, uris []string, progress *result, report func(result) error) error {
	name := source.Name + backupSuffix
	expected := make([]playlistItem, 0, len(uris))
	for _, uri := range uris {
		expected = append(expected, playlistItem{URI: uri})
	}
	progress.Stage = "checking_backup"
	if err := report(*progress); err != nil {
		return err
	}
	if state.Run.Patch != nil {
		return s.updateBackup(ctx, state, id, expected, progress, report)
	}
	staged := state.Run.Staged
	if staged == nil {
		previous, err := s.findBackup(ctx, state, id, source.Name, expected)
		if err != nil {
			return err
		}
		if previous.id != "" {
			if sameInventory(previous.items, expected) {
				state.Backups[id] = previous.id
				progress.BackupPlaylistID = previous.id
				progress.BackupReused, progress.backupVerified = true, true
				return state.save()
			}
			if patch, ok := planBackupPatch(previous.items, expected); ok {
				if err := s.checkPlaylistSnapshot(ctx, "/playlists/"+id, source.ID); err != nil {
					return err
				}
				if err := state.startBackupPatch(previous, patch, expected); err != nil {
					return err
				}
				return s.updateBackup(ctx, state, id, expected, progress, report)
			}
		}

		progress.Stage = "backing_up"
		if err := report(*progress); err != nil {
			return err
		}
		backupID, err := s.createPrivatePlaylist(ctx, id, name)
		if err != nil {
			return err
		}
		if backupID == previous.id {
			return errors.New("Spotify returned the previous backup's ID for the new playlist")
		}
		staged = &stagedBackup{ID: backupID, Items: expected, PreviousID: previous.id, PreviousVersion: previous.snapshot}
		state.Run.Staged = staged
		progress.BackupPlaylistID = backupID
		if err := state.save(); err != nil {
			return err
		}
	} else {
		progress.BackupPlaylistID = staged.ID
		if !sameInventory(staged.Items, expected) {
			return &shuffleError{http.StatusConflict, "backup_source_changed", "The source items changed while Shuffler was creating its backup. Restore the previous source items before resuming."}
		}
		observed, err := s.reconcileStagedBackup(ctx, state, staged)
		if err != nil {
			return err
		}
		staged.Loaded, staged.PendingThrough = len(observed.items), 0
		if err := state.save(); err != nil {
			return err
		}
	}

	progress.Stage = "backing_up"
	total := len(staged.Items)
	progress.Total = &total
	path := "/playlists/" + staged.ID
	for batch := range slices.Chunk(staged.Items[staged.Loaded:], playlistBatchSize) {
		progress.Loaded = staged.Loaded
		if err := report(*progress); err != nil {
			return err
		}
		staged.PendingThrough = staged.Loaded + len(batch)
		if err := state.save(); err != nil {
			return err
		}
		if _, err := s.addPlaylistItems(ctx, path, itemURIs(batch)); err != nil {
			if spotifyRejectedWrite(err) {
				staged.PendingThrough = 0
				if saveErr := state.save(); saveErr != nil {
					return saveErr
				}
			}
			return err
		}
		staged.Loaded, staged.PendingThrough = staged.PendingThrough, 0
		if err := state.save(); err != nil {
			return err
		}
	}
	previousID, previousVersion := staged.PreviousID, staged.PreviousVersion
	if err := s.finishBackup(ctx, state, id, expected, progress, report); err != nil {
		return err
	}
	if previousID == "" {
		return nil
	}
	progress.BackupCleanupPending = true
	if err := s.checkPlaylistSnapshot(ctx, "/playlists/"+id, source.ID); err != nil {
		return err
	}
	cleanupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	details, err := s.readPlaylistDetails(cleanupCtx, "/playlists/"+previousID)
	if err == nil && details.ID == previousVersion && details.Name == name {
		query := url.Values{"uris": {"spotify:playlist:" + previousID}}
		if err := s.api(cleanupCtx, http.MethodDelete, "/me/library?"+query.Encode(), nil, nil); err == nil {
			progress.BackupCleanupPending = false
			delete(state.Inventory, previousID)
		}
	}
	return nil
}

func (s *spotifyClient) reconcileStagedBackup(ctx context.Context, state *fastState, staged *stagedBackup) (backupCandidate, error) {
	for _, delay := range []time.Duration{0, 300 * time.Millisecond, time.Second} {
		if err := waitForSpotifyRead(ctx, delay); err != nil {
			return backupCandidate{}, err
		}
		observed, err := s.readBackupCandidate(ctx, state, staged.ID)
		if err != nil {
			return backupCandidate{}, err
		}
		if observed.id != "" && len(observed.items) >= max(staged.Loaded, staged.PendingThrough) &&
			len(observed.items) <= len(staged.Items) && slices.Equal(observed.items, staged.Items[:len(observed.items)]) {
			return observed, nil
		}
		delete(state.Inventory, staged.ID)
	}
	return backupCandidate{}, &shuffleError{http.StatusConflict, "backup_write_uncertain", "Shuffler could not confirm the last backup write. It paused before editing the original."}
}

func (s *spotifyClient) finishBackup(ctx context.Context, state *fastState, sourceID string, expected []playlistItem, progress *result, report func(result) error) error {
	progress.Stage, progress.Total = "verifying", nil
	if err := report(*progress); err != nil {
		return err
	}
	id := progress.BackupPlaylistID
	// A newly written backup can take time to appear on the read endpoints.
	for _, delay := range []time.Duration{0, 200 * time.Millisecond, 500 * time.Millisecond, time.Second} {
		if err := waitForSpotifyRead(ctx, delay); err != nil {
			return err
		}
		backup, err := s.readBackupCandidate(ctx, state, id)
		if err == nil && backup.id != "" && sameInventory(backup.items, expected) {
			progress.backupVerified = true
			state.Backups[sourceID] = id
			state.Run.Staged = nil
			state.Run.Patch = nil
			return state.save()
		}
		delete(state.Inventory, id)
		var mismatch *shuffleError
		if err != nil && (!errors.As(err, &mismatch) || mismatch.code != "playlist_changed") {
			return err
		}
	}
	return &shuffleError{http.StatusConflict, "backup_verification_failed", "Spotify did not return every expected backup item at a stable playlist version."}
}

func (s *spotifyClient) readBackupCandidate(ctx context.Context, state *fastState, id string) (backupCandidate, error) {
	details, err := s.readPlaylistDetails(ctx, "/playlists/"+id)
	if hasStatus(err, http.StatusNotFound) {
		return backupCandidate{}, nil
	}
	if err != nil {
		return backupCandidate{}, err
	}
	items, err := s.readInventory(ctx, state, id, details)
	if err != nil {
		return backupCandidate{}, err
	}
	if slices.ContainsFunc(items, func(item playlistItem) bool { return !item.copyable() }) {
		return backupCandidate{}, nil
	}
	return backupCandidate{id: id, snapshot: details.ID, items: items}, nil
}

func (s *spotifyClient) findBackup(ctx context.Context, state *fastState, sourceID, sourceName string, expected []playlistItem) (backupCandidate, error) {
	if id := state.Backups[sourceID]; id != "" && id != sourceID {
		candidate, err := s.readBackupCandidate(ctx, state, id)
		if err != nil || candidate.id != "" {
			return candidate, err
		}
		delete(state.Backups, sourceID)
	}
	library, err := s.library(ctx)
	if err != nil {
		return backupCandidate{}, err
	}
	name := sourceName + backupSuffix
	sharedSourceName := slices.ContainsFunc(library, func(playlist libraryPlaylist) bool {
		return playlist.ID != sourceID && playlist.Name == sourceName
	})
	var user struct{ ID string }
	var previous backupCandidate
	var eligible int
	seen := make(map[string]bool)
	for _, candidate := range library {
		if seen[candidate.ID] || candidate.ID == sourceID || candidate.Name != name || candidate.ownerID == "" {
			continue
		}
		seen[candidate.ID] = true
		if user.ID == "" {
			if err := s.api(ctx, http.MethodGet, "/me", nil, &user); err != nil {
				return backupCandidate{}, err
			}
			if user.ID == "" {
				return backupCandidate{}, errors.New("Spotify did not report the current user's ID")
			}
		}
		if candidate.ownerID != user.ID {
			continue
		}
		current, err := s.readBackupCandidate(ctx, state, candidate.ID)
		if err != nil {
			return backupCandidate{}, err
		}
		if current.id == "" {
			continue
		}
		if sameInventory(current.items, expected) {
			return current, nil
		}
		previous = current
		eligible++
	}
	// A shared source name or several outdated copies makes the predecessor ambiguous.
	if eligible == 1 && !sharedSourceName {
		return previous, nil
	}
	return backupCandidate{}, nil
}

func countItems(items []playlistItem) map[playlistItem]int {
	counts := make(map[playlistItem]int)
	for _, item := range items {
		counts[item]++
	}
	return counts
}

func sameInventory(left, right []playlistItem) bool {
	if len(left) != len(right) {
		return false
	}
	counts := countItems(left)
	for _, item := range right {
		counts[item]--
		if counts[item] < 0 {
			return false
		}
	}
	return true
}

func itemURIs(items []playlistItem) []string {
	uris := make([]string, 0, len(items))
	for _, item := range items {
		uris = append(uris, item.URI)
	}
	return uris
}

type backupPatch struct {
	remove, add []string
}

func planBackupPatch(current, target []playlistItem) (backupPatch, bool) {
	existing, desired := countItems(current), countItems(target)
	var patch backupPatch
	removed := 0
	for item, count := range existing {
		if count > desired[item] {
			// Spotify removes a URI's occurrences together. Re-add any copies
			// that still belong in the backup.
			patch.remove = append(patch.remove, item.URI)
			removed += count
			delete(existing, item)
		}
	}
	for _, item := range target {
		if existing[item] > 0 {
			existing[item]--
		} else {
			patch.add = append(patch.add, item.URI)
		}
	}
	batches := func(items int) int { return (items + playlistBatchSize - 1) / playlistBatchSize }
	// Patch writes each need a version check. A replacement needs creation,
	// filling, and three retirement calls. Both paths verify the final inventory.
	patchCalls := 1 + 2*(batches(len(patch.remove))+batches(len(patch.add)))
	replacementCalls := 4 + batches(len(target))
	return patch, removed < len(current) && patchCalls <= replacementCalls
}

func (state *fastState) startBackupPatch(previous backupCandidate, patch backupPatch, expected []playlistItem) error {
	plan := fastPlan{Snapshot: previous.snapshot, Current: previous.items, Target: expected}
	kept := previous.items
	for batch := range slices.Chunk(patch.remove, playlistBatchSize) {
		op := shuffleOperation{Kind: removeItems, URIs: batch}
		var err error
		kept, err = op.apply(kept)
		if err != nil {
			return err
		}
		plan.Operations = append(plan.Operations, op)
	}
	position := len(kept)
	for batch := range slices.Chunk(patch.add, playlistBatchSize) {
		plan.Operations = append(plan.Operations, shuffleOperation{Kind: writeItems, Position: position, URIs: batch})
		position += len(batch)
	}
	state.Run.Patch = &savedBackupPatch{ID: previous.id, Plan: plan}
	return state.save()
}

func (s *spotifyClient) updateBackup(ctx context.Context, state *fastState, sourceID string, expected []playlistItem, progress *result, report func(result) error) error {
	patch := state.Run.Patch
	plan := &patch.Plan
	progress.BackupPlaylistID = patch.ID
	path := "/playlists/" + patch.ID
	if !sameInventory(plan.Target, expected) {
		return &shuffleError{http.StatusConflict, "backup_source_changed", "The source items changed during the backup update. Shuffler paused before editing the original."}
	}
	if plan.Next < 0 || plan.Next > len(plan.Operations) || (plan.Pending && plan.Next == len(plan.Operations)) {
		return errors.New("invalid backup update checkpoint")
	}
	for plan.Next < len(plan.Operations) {
		progress.Stage = "updating_backup"
		if err := report(*progress); err != nil {
			return err
		}
		if err := s.advanceShufflePlan(ctx, state, path, plan, false, func() error {
			progress.Stage = "reconciling"
			return report(*progress)
		}); err != nil {
			return err
		}
	}
	if err := s.finishBackup(ctx, state, sourceID, expected, progress, report); err != nil {
		return err
	}
	progress.BackupUpdated = true
	return nil
}
