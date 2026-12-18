package main

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"
)

type cachedPlaylist struct {
	Snapshot string         `json:"snapshot"`
	Items    []playlistItem `json:"items"`
}

type fastState struct {
	AccountID     string                    `json:"account_id"`
	Inventory     map[string]cachedPlaylist `json:"inventory"`
	Backups       map[string]string         `json:"backups"`
	ServerBackups map[string]cachedPlaylist `json:"server_backups,omitempty"`
	Run           *fastRun                  `json:"run,omitempty"`
	path          string
}

type fastRun struct {
	ID         string            `json:"id"`
	PlaylistID string            `json:"playlist_id"`
	StartedAt  time.Time         `json:"started_at"`
	Plan       *fastPlan         `json:"plan,omitempty"`
	Staged     *stagedBackup     `json:"staged,omitempty"`
	Patch      *savedBackupPatch `json:"patch,omitempty"`
	Terminal   *result           `json:"terminal,omitempty"`
}

type fastPlan struct {
	// Intentionally not persisted. A restored plan must recheck the source
	// even if the job stopped before its first write.
	sourceLoaded bool
	Snapshot     string             `json:"snapshot"`
	Current      []playlistItem     `json:"current"`
	Target       []playlistItem     `json:"target"`
	Operations   []shuffleOperation `json:"operations"`
	Next         int                `json:"next"`
	Pending      bool               `json:"pending,omitempty"`
	Backup       result             `json:"backup"`
}

func (s *spotifyClient) loadFastState() (*fastState, error) {
	state := &fastState{path: s.cfg.stateFile + ".fast-shuffle.json"}
	if err := readPrivateJSON(state.path, state); err != nil {
		return nil, err
	}
	s.mu.Lock()
	accountID := s.accountID
	s.mu.Unlock()
	if state.AccountID != "" && state.AccountID != accountID {
		return nil, errors.New("fast shuffle state belongs to another Spotify account")
	}
	state.AccountID = accountID
	if state.Inventory == nil {
		state.Inventory = make(map[string]cachedPlaylist)
	}
	if state.Backups == nil {
		state.Backups = make(map[string]string)
	}
	if state.ServerBackups == nil {
		state.ServerBackups = make(map[string]cachedPlaylist)
	}
	return state, nil
}

func (state *fastState) save() error {
	return writePrivateJSON(state.path, state)
}

func (s *spotifyClient) readInventory(ctx context.Context, state *fastState, id string, details playlistDetails) ([]playlistItem, error) {
	total := *details.Items.Total
	cached, ok := state.Inventory[id]
	if ok && cached.Snapshot == details.ID && len(cached.Items) == total {
		return cached.Items, nil
	}
	items, err := s.readPlaylistItems(ctx, "/playlists/"+id, total, details.ID)
	if err != nil {
		return nil, err
	}
	state.Inventory[id] = cachedPlaylist{Snapshot: details.ID, Items: items}
	return items, nil
}

func (s *spotifyClient) reconcileShuffleWrite(ctx context.Context, path string, plan *fastPlan, after []playlistItem) error {
	// Only a stable read showing the entire post-write state proves a request
	// with a lost response took effect. Retrying an append could duplicate it.
	details, err := s.readPlaylistDetails(ctx, path)
	if err != nil {
		return err
	}
	if *details.Items.Total == len(after) && !slices.Equal(after, plan.Current) {
		actual, err := s.readPlaylistItems(ctx, path, len(after), details.ID)
		if err != nil {
			return err
		}
		if slices.Equal(actual, after) {
			plan.Snapshot = details.ID
			return nil
		}
	}
	return &shuffleError{http.StatusConflict, "shuffle_write_uncertain", "Spotify may still be applying a playlist change, or the playlist was edited elsewhere. Shuffler paused to avoid applying the same change twice."}
}

func spotifyRejectedWrite(err error) bool {
	var rejected *spotifyError
	return errors.As(err, &rejected) && rejected.status >= 400 && rejected.status < 500 && rejected.status != http.StatusRequestTimeout
}

func (s *spotifyClient) executeSourceShuffle(ctx context.Context, state *fastState, report func(result) error) (result, error) {
	run := state.Run
	plan := run.Plan
	path := "/playlists/" + run.PlaylistID
	progress := plan.Backup
	progress.backupVerified = progress.BackupPlaylistID != ""
	progress.sourceMayHaveChanged = plan.Next > 0 || plan.Pending
	total := len(plan.Operations)
	if plan.Next < 0 || plan.Next > total || (plan.Pending && plan.Next == total) {
		return progress, errors.New("invalid fast shuffle checkpoint")
	}
	// A saved successful response does not prove the interrupted job's
	// intermediate order. Check it before continuing. Pending writes instead
	// reconcile against their expected post-write order below.
	if plan.Next > 0 && plan.Next < total && !plan.Pending {
		if err := s.confirmObservedInventory(ctx, path, plan, plan.Current, nil); err != nil {
			return progress, err
		}
	}
	for plan.Next < total {
		op := plan.Operations[plan.Next]
		progress.Stage, progress.Loaded, progress.Total = op.Kind, plan.Next, &total
		if plan.Pending {
			progress.Stage = "reconciling"
		}
		if err := report(progress); err != nil {
			return progress, err
		}
		err := s.advanceShufflePlan(ctx, state, path, plan, true, func() error {
			progress.Stage = "reconciling"
			return report(progress)
		})
		progress.sourceMayHaveChanged = plan.Next > 0 || plan.Pending
		if err != nil {
			return progress, err
		}
	}
	progress.Stage, progress.Total = "verifying_shuffle", nil
	if err := report(progress); err != nil {
		return progress, err
	}
	// Compare every entry directly. Only a mismatch needs the slower
	// snapshot-checked retry path for potentially delayed writes.
	actual, err := s.readPlaylistPages(ctx, path, len(plan.Target))
	if err != nil && !playlistReadMismatch(err) {
		return progress, err
	}
	if err != nil || !slices.Equal(actual, plan.Target) {
		if err := s.confirmObservedInventory(ctx, path, plan, plan.Target, nil); err != nil {
			return progress, err
		}
	}
	// readInventory reuses this order only if the next read reports the
	// same version and item count as the completed shuffle.
	state.Inventory[run.PlaylistID] = cachedPlaylist{Snapshot: plan.Snapshot, Items: plan.Target}
	if err := state.save(); err != nil {
		return progress, err
	}
	tracks := len(plan.Target)
	progress.Stage, progress.Loaded, progress.Total, progress.Tracks = "done", tracks, &tracks, tracks
	return progress, nil
}

func (s *spotifyClient) advanceShufflePlan(ctx context.Context, state *fastState, path string, plan *fastPlan, source bool, reconciling func() error) error {
	op := plan.Operations[plan.Next]
	after, err := op.apply(plan.Current)
	if err != nil {
		return err
	}
	if plan.Pending {
		if err := s.reconcileWithRetry(ctx, path, plan, after); err != nil {
			return err
		}
	} else {
		if !source || (plan.Next == 0 && !plan.sourceLoaded) {
			// Guard a restored first write and every backup edit.
			var observed playlistDetails
			observed, err = s.readPlaylistDetails(ctx, path)
			if err == nil && (observed.ID != plan.Snapshot || *observed.Items.Total != len(plan.Current)) {
				if plan.Next > 0 {
					err = s.confirmObservedInventory(ctx, path, plan, plan.Current, &observed)
				} else {
					err = &shuffleError{http.StatusConflict, "playlist_changed", "Spotify reported a different playlist version or item count. Check the playlist before trying again."}
				}
			}
		}
		if err != nil {
			return err
		}
		plan.Pending = true
		if err := state.save(); err != nil {
			return err
		}
		// Fast source moves use current positions. A previous write's snapshot
		// can differ from the playlist version returned by a read.
		version := plan.Snapshot
		if source {
			version = ""
		}
		snapshot, err := s.applyShuffleOperation(ctx, path, version, op)
		if err == nil {
			plan.Snapshot = snapshot
		} else {
			if spotifyRejectedWrite(err) {
				plan.Pending = false
				if saveErr := state.save(); saveErr != nil {
					return saveErr
				}
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := reconciling(); err != nil {
				return err
			}
			if err := s.reconcileWithRetry(ctx, path, plan, after); err != nil {
				return err
			}
		}
	}
	plan.Current, plan.Next, plan.Pending = after, plan.Next+1, false
	return state.save()
}

func playlistReadMismatch(err error) bool {
	var mismatch *shuffleError
	return errors.As(err, &mismatch) && (mismatch.code == "playlist_changed" || mismatch.code == "playlist_order_mismatch")
}

func (s *spotifyClient) confirmObservedInventory(ctx context.Context, path string, plan *fastPlan, expected []playlistItem, observed *playlistDetails) error {
	// Spotify's write response and playlist reads can briefly disagree. Adopt
	// the read version only when its complete item sequence matches the plan.
	for _, delay := range []time.Duration{0, 200 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second} {
		if err := waitForSpotifyRead(ctx, delay); err != nil {
			return err
		}
		var details playlistDetails
		var err error
		if observed != nil {
			details = *observed
			observed = nil
		} else {
			details, err = s.readPlaylistDetails(ctx, path)
		}
		if err == nil && *details.Items.Total == len(expected) {
			err = s.verifyPlaylistOrder(ctx, path, details.ID, expected)
			if err == nil {
				plan.Snapshot = details.ID
				return nil
			}
		}
		if err != nil && !playlistReadMismatch(err) {
			return err
		}
	}
	return &shuffleError{http.StatusConflict, "playlist_changed", "Spotify’s saved playlist differs from the last confirmed shuffle step. Shuffler paused before making another change."}
}

func (s *spotifyClient) reconcileWithRetry(ctx context.Context, path string, plan *fastPlan, after []playlistItem) error {
	var err error
	for _, delay := range []time.Duration{0, 300 * time.Millisecond, time.Second} {
		if err = waitForSpotifyRead(ctx, delay); err != nil {
			return err
		}
		err = s.reconcileShuffleWrite(ctx, path, plan, after)
		var uncertain *shuffleError
		if !errors.As(err, &uncertain) || uncertain.code != "shuffle_write_uncertain" {
			return err
		}
	}
	return err
}

func waitForSpotifyRead(ctx context.Context, delay time.Duration) error {
	if delay == 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
