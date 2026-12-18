package main

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func TestFastShuffleJob(t *testing.T) {
	id, backupID := strings.Repeat("s", 22), strings.Repeat("b", 22)
	oldID := strings.Repeat("o", 22)
	oldPath := "/v1/playlists/" + oldID
	sourcePath, backupPath := "/v1/playlists/"+id, "/v1/playlists/"+backupID
	local := "spotify:local:Artist:Album:Track:123"
	original := make([]string, 209)
	for i := range original {
		original[i] = fmt.Sprintf("spotify:track:%022d", i)
	}
	original[0], original[104], original[208] = local, local+":2", local
	original[1] = original[207]
	original[2] = "spotify:episode:" + strings.Repeat("e", 22)

	for _, scenario := range []string{"complete", "reuse backup", "update small changes", "replace stale backup", "ambiguous source", "replacement mismatch", "cleanup failed", "public backup", "lookup failed", "backup delayed", "backup response lost", "backup mismatch", "version changed during backup", "write failed", "write response lost", "write snapshot differs", "unavailable", "local only"} {
		t.Run(scenario, func(t *testing.T) {
			source := slices.Clone(original)
			switch scenario {
			case "unavailable":
				source[1] = ""
			case "local only":
				source = []string{local, local + ":2", local + ":3"}
			}
			localFile := func(uri string) bool { return strings.HasPrefix(uri, "spotify:local:") }
			before := slices.Clone(source)
			copyable := slices.DeleteFunc(slices.Clone(source), func(uri string) bool { return uri == "" || localFile(uri) })
			var backup []string
			var creates, deletes, adds, moves, existingReads, cleanup, backupEdits int
			var sourcePages, backupPages, libraryPages int
			ambiguous := scenario == "ambiguous source"
			replace := scenario == "replace stale backup" || scenario == "replacement mismatch" || scenario == "cleanup failed" || ambiguous
			update := scenario == "update small changes"
			if scenario == "reuse backup" || update {
				backup = slices.Clone(copyable)
			}
			if scenario == "reuse backup" {
				slices.Reverse(backup)
			}
			if update {
				backup = slices.Delete(backup, 10, 13)
				backup = slices.Insert(backup, 20, "spotify:track:"+strings.Repeat("z", 22))
			}
			old := make([]string, len(copyable))
			for index := range old {
				old[index] = fmt.Sprintf("spotify:track:%022d", 10_000+index)
			}
			sourceVersion, backupVersion := 1, 0
			verified, backupReadComplete, delayed := false, false, false
			app := testApp(t, func(r *http.Request) (*http.Response, error) {
				reply := func(status int, value any) (*http.Response, error) {
					body, err := json.Marshal(value)
					if err != nil {
						return nil, err
					}
					return upstream(status, string(body))
				}
				sourceSnapshot := strconv.Itoa(sourceVersion)
				backupSnapshot := strconv.Itoa(backupVersion)
				switch {
				case r.Method == http.MethodGet && r.URL.Path == sourcePath:
					return reply(200, map[string]any{"name": "Library", "snapshot_id": sourceSnapshot, "owner": map[string]string{"id": "me"}, "items": map[string]int{"total": len(source)}})
				case r.Method == http.MethodGet && r.URL.Path == "/v1/me/playlists":
					libraryPages++
					if scenario == "lookup failed" {
						return upstream(503, "{}")
					}
					library := []map[string]any{}
					if scenario == "reuse backup" || update || replace {
						candidateID := backupID
						if replace {
							candidateID = oldID
						}
						library = append(library,
							map[string]any{"id": strings.Repeat("f", 22), "name": "Library — Backup", "public": false, "owner": map[string]string{"id": "other"}},
							map[string]any{"id": candidateID, "name": "Library — Backup", "public": false, "owner": map[string]string{"id": "me"}},
						)
					}
					if ambiguous {
						library = append(library, map[string]any{"id": strings.Repeat("a", 22), "name": "Library"})
					}
					return reply(200, map[string]any{"items": library})
				case r.Method == http.MethodGet && r.URL.Path == "/v1/me":
					return reply(200, map[string]string{"id": "me"})
				case r.Method == http.MethodDelete && r.URL.Path == "/v1/me/library":
					cleanup++
					if !verified || !sameTestURIs(backup, copyable) || r.URL.Query().Get("uris") != "spotify:playlist:"+oldID {
						t.Error("cleanup must target the previous backup after verifying the replacement")
					}
					if scenario == "cleanup failed" {
						return upstream(503, "{}")
					}
					return upstream(200, "")
				case r.Method == http.MethodGet && r.URL.Path == oldPath:
					return reply(200, map[string]any{"name": "Library — Backup", "public": false, "snapshot_id": "old", "owner": map[string]string{"id": "me"}, "items": map[string]int{"total": len(copyable)}})
				case r.Method == http.MethodPost && r.URL.Path == "/v1/me/playlists":
					creates++
					var create struct {
						Name   string
						Public *bool
					}
					if json.NewDecoder(r.Body).Decode(&create) != nil || create.Name != "Library — Backup" || create.Public == nil || *create.Public {
						t.Error("expected a private backup")
					}
					return reply(201, map[string]string{"id": backupID})
				case r.Method == http.MethodGet && r.URL.Path == backupPath:
					if backupReadComplete && !verified {
						verified = true
						if scenario == "version changed during backup" {
							sourceVersion++
						}
					}
					return reply(200, map[string]any{"name": "Library — Backup", "public": scenario == "public backup", "snapshot_id": backupSnapshot, "owner": map[string]string{"id": "me"}, "items": map[string]int{"total": len(backup)}})
				case r.Method == http.MethodGet && (r.URL.Path == sourcePath+"/items" || r.URL.Path == backupPath+"/items" || r.URL.Path == oldPath+"/items"):
					items := source
					if r.URL.Path == sourcePath+"/items" {
						sourcePages++
					}
					if r.URL.Path == oldPath+"/items" {
						existingReads++
						items = old
					}
					if r.URL.Path == backupPath+"/items" {
						backupPages++
						items = slices.Clone(backup)
						if scenario == "backup mismatch" || scenario == "replacement mismatch" {
							items[0] = "spotify:track:" + strings.Repeat("q", 22)
						}
					}
					offset, err := strconv.Atoi(r.URL.Query().Get("offset"))
					if err != nil || offset < 0 || offset > len(items) {
						t.Errorf("bad page offset: %s", r.URL.RawQuery)
						return upstream(400, "{}")
					}
					end := min(offset+100, len(items))
					if r.URL.Path == backupPath+"/items" {
						if scenario == "backup delayed" && !delayed {
							delayed = true
							return reply(200, map[string]any{"items": []any{}, "next": nil})
						}
						backupReadComplete = end == len(items)
					}
					page := make([]map[string]any, 0, end-offset)
					for _, uri := range items[offset:end] {
						entry := map[string]any{"item": nil, "is_local": localFile(uri)}
						if uri != "" {
							entry["item"] = map[string]string{"uri": uri}
						}
						page = append(page, entry)
					}
					var next any
					if end < len(items) {
						next = "next"
					}
					return reply(200, map[string]any{"items": page, "next": next})
				case r.Method == http.MethodPost && (r.URL.Path == backupPath+"/items" || r.URL.Path == sourcePath+"/items"):
					var add struct {
						URIs     []string
						Position *int
					}
					if json.NewDecoder(r.Body).Decode(&add) != nil || len(add.URIs) == 0 || len(add.URIs) > 100 || slices.ContainsFunc(add.URIs, localFile) {
						t.Error("invalid add batch")
						return upstream(400, "{}")
					}
					if r.URL.Path == backupPath+"/items" {
						if update {
							if add.Position == nil || *add.Position != len(backup) || len(add.URIs) != 3 {
								t.Error("expected the three missing items to be appended")
								return upstream(400, "{}")
							}
							backupEdits++
							verified, backupReadComplete = false, false
						}
						backup = append(backup, add.URIs...)
						backupVersion++
						if scenario == "backup response lost" && backupVersion == 2 {
							return upstream(503, "{}")
						}
						if scenario == "backup delayed" {
							return reply(201, map[string]string{"snapshot_id": "write-" + strconv.Itoa(backupVersion)})
						}
						return reply(201, map[string]string{"snapshot_id": strconv.Itoa(backupVersion)})
					}
					adds++
					if !verified || (adds == 1 && len(source) != len(before)-len(copyable)) {
						t.Error("source add started before backup verification or removal finished")
					}
					if scenario == "write failed" && adds == 2 {
						return upstream(503, "{}")
					}
					if add.Position == nil || *add.Position < 0 || *add.Position > len(source) {
						t.Error("invalid source insertion position")
						return upstream(400, "{}")
					}
					source = slices.Insert(source, *add.Position, add.URIs...)
					if scenario == "write response lost" && adds == 2 {
						sourceVersion++
						return upstream(503, "{}")
					}
				case r.Method == http.MethodDelete && r.URL.Path == backupPath+"/items" && update:
					var remove struct {
						Items      []struct{ URI string }
						SnapshotID string `json:"snapshot_id"`
					}
					if json.NewDecoder(r.Body).Decode(&remove) != nil || len(remove.Items) != 1 ||
						remove.Items[0].URI != "spotify:track:"+strings.Repeat("z", 22) || remove.SnapshotID != "" {
						t.Error("expected only the extra URI to be removed from the backup")
						return upstream(400, "{}")
					}
					backup = slices.DeleteFunc(backup, func(uri string) bool { return uri == remove.Items[0].URI })
					backupEdits++
					backupVersion++
					verified, backupReadComplete = false, false
					return reply(200, map[string]string{"snapshot_id": strconv.Itoa(backupVersion)})
				case r.Method == http.MethodDelete && r.URL.Path == sourcePath+"/items":
					deletes++
					if !verified || !sameTestURIs(backup, copyable) {
						t.Error("source changed before the full backup was verified")
					}
					var remove struct {
						Items      []struct{ URI string }
						SnapshotID string `json:"snapshot_id"`
					}
					if json.NewDecoder(r.Body).Decode(&remove) != nil || len(remove.Items) == 0 || len(remove.Items) > 100 || remove.SnapshotID != "" {
						t.Error("invalid remove batch")
						return upstream(400, "{}")
					}
					for _, item := range remove.Items {
						if !slices.Contains(source, item.URI) || localFile(item.URI) {
							t.Error("removal included a local, missing, or already removed item")
						}
						source = slices.DeleteFunc(source, func(uri string) bool { return uri == item.URI })
					}
				case r.Method == http.MethodPut && r.URL.Path == sourcePath+"/items":
					moves++
					var move playlistMove
					if json.NewDecoder(r.Body).Decode(&move) != nil || move.SnapshotID != "" ||
						move.RangeLength < 1 || move.RangeStart < 0 || move.RangeStart+move.RangeLength > len(source) ||
						move.InsertBefore < 0 || move.InsertBefore > len(source) {
						t.Errorf("invalid range move: %+v", move)
						return upstream(400, "{}")
					}
					if deletes > 0 && slices.ContainsFunc(source[move.RangeStart:move.RangeStart+move.RangeLength], func(uri string) bool { return !localFile(uri) }) {
						t.Error("batch plan moved a range containing non-local tracks")
					}
					source = moveEntries(source, move.RangeStart, move.InsertBefore, move.RangeLength)
				default:
					t.Errorf("unexpected Spotify request: %s %s", r.Method, r.URL.Path)
					return upstream(400, "{}")
				}
				sourceVersion++
				if scenario == "write snapshot differs" {
					return reply(200, map[string]string{"snapshot_id": "write-" + strconv.Itoa(sourceVersion)})
				}
				return reply(200, map[string]string{"snapshot_id": strconv.Itoa(sourceVersion)})
			})
			app.spotify.token = oauth2.Token{AccessToken: "access", RefreshToken: "saved", Expiry: time.Now().Add(time.Hour)}
			body := fmt.Sprintf(`{"playlist_id":%q}`, id)
			shortcut := func(r *http.Request) {
				r.Header.Set("Authorization", "Bearer "+app.sign("reorder-shortcut:"+id))
			}
			if denied := send(t, app, http.MethodPost, "/shuffle/fast", body, shortcut); denied.Code != http.StatusUnauthorized {
				t.Fatalf("shortcut started fast shuffle: %d", denied.Code)
			}
			owner := ownerSession(t, app)
			authorize := func(r *http.Request) { r.AddCookie(owner) }
			job := send(t, app, http.MethodPost, "/shuffle/fast", body, authorize)
			path := strings.TrimPrefix(job.Header().Get("Location"), app.cfg.base)
			if job.Code != http.StatusAccepted || !strings.HasPrefix(path, "/shuffle/status/") {
				t.Fatalf("start fast shuffle: %d %s", job.Code, job.Body)
			}
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				status := send(t, app, http.MethodGet, path, "", authorize)
				var outcome result
				if status.Code != http.StatusOK || json.Unmarshal(status.Body.Bytes(), &outcome) != nil {
					t.Fatalf("fast shuffle status: %d %s", status.Code, status.Body)
				}
				switch outcome.Stage {
				case "done", "error":
				default:
					continue
				}
				switch scenario {
				case "complete", "version changed during backup", "reuse backup", "update small changes", "replace stale backup", "ambiguous source", "cleanup failed", "backup delayed", "backup response lost", "write response lost", "write snapshot differs", "unavailable", "public backup", "local only":
					if outcome.Stage != "done" || outcome.Tracks != len(before) || outcome.CompletedAt.IsZero() {
						t.Fatalf("unexpected completion: %+v", outcome)
					}
					if scenario != "local only" {
						expectedCreates := 1
						if scenario == "reuse backup" || update {
							expectedCreates = 0
						}
						if replace && existingReads != 3 {
							t.Fatalf("expected the stale backup to be read, got %d pages", existingReads)
						}
						if (replace && !ambiguous && cleanup != 1) || (ambiguous && cleanup != 0) {
							t.Fatalf("unexpected number of cleanup requests: %d", cleanup)
						}
						if outcome.BackupUpdated != update || (update && (backupEdits != 2 || cleanup != 0)) ||
							outcome.BackupCleanupPending != (scenario == "cleanup failed") {
							t.Fatalf("unexpected backup update or cleanup: %+v, %d edits, %d cleanup requests", outcome, backupEdits, cleanup)
						}
						if creates != expectedCreates || outcome.BackupReused != (scenario == "reuse backup") || outcome.BackupPlaylistID != backupID ||
							!sameTestURIs(backup, copyable) {
							t.Fatalf("unexpected backup: %+v, %d creates", outcome, creates)
						}
						if scenario == "unavailable" {
							if deletes+adds != 0 || moves == 0 {
								t.Fatal("unavailable item should use positional moves")
							}
						} else if deletes != 3 || adds < 3 || adds+moves > 6 {
							t.Fatalf("unexpected fast shuffle: %+v, %d creates, %d deletes, %d adds, %d moves", outcome, creates, deletes, adds, moves)
						}
					} else if creates+deletes+adds != 0 || outcome.BackupPlaylistID != "" {
						t.Fatalf("local-only shuffle performed batch writes: %+v", outcome)
					}
					if !sameTestURIs(source, before) {
						t.Fatal("shuffle lost or duplicated items")
					}
				case "backup mismatch", "replacement mismatch":
					if outcome.Code != "backup_verification_failed" {
						t.Fatalf("unexpected backup failure: %+v", outcome)
					}
					if outcome.Stage != "error" || outcome.BackupPlaylistID != backupID || cleanup+deletes+adds+moves != 0 || !slices.Equal(source, before) {
						t.Fatalf("source should be untouched: %+v", outcome)
					}
				case "write failed":
					if outcome.Stage != "error" || outcome.Code != "shuffle_write_uncertain" || outcome.BackupPlaylistID != backupID || adds != 2 ||
						!strings.Contains(outcome.Error, "checkpoint") || !sameTestURIs(backup, copyable) {
						t.Fatalf("interrupted rewrite should retain verified recovery playlist: %+v", outcome)
					}
				case "lookup failed":
					if outcome.Stage != "error" || creates+deletes+adds+moves != 0 || !slices.Equal(source, before) {
						t.Fatalf("lookup failure should leave the source and backups untouched: %+v", outcome)
					}
				}
				if scenario == "complete" || scenario == "public backup" {
					beforeSource, beforeBackup, beforeLibrary := sourcePages, backupPages, libraryPages
					repeat := send(t, app, http.MethodPost, "/shuffle/fast", body, authorize)
					if repeat.Code != http.StatusAccepted {
						t.Fatalf("repeat shuffle: %d %s", repeat.Code, repeat.Body)
					}
					path := strings.TrimPrefix(repeat.Header().Get("Location"), app.cfg.base)
					second := awaitFastResult(t, app, path, authorize)
					if second.Stage != "done" || !second.BackupReused || creates != 1 ||
						backupPages != beforeBackup || libraryPages != beforeLibrary || sourcePages-beforeSource != 3 || !sameTestURIs(source, before) {
						t.Fatalf("repeat fetched redundant pages or changed membership: %+v, source pages %d, backup pages %d, library pages %d",
							second, sourcePages-beforeSource, backupPages-beforeBackup, libraryPages-beforeLibrary)
					}
				}

				return
			}
			t.Fatal("fast shuffle did not finish")
		})
	}
}

func sameTestURIs(left, right []string) bool {
	left, right = slices.Clone(left), slices.Clone(right)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(left, right)
}

func awaitFastResult(t *testing.T, app *appServer, path string, auth func(*http.Request)) result {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		response := send(t, app, http.MethodGet, path, "", auth)
		var outcome result
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &outcome) != nil {
			t.Fatalf("fast shuffle status: %d %s", response.Code, response.Body)
		}
		switch outcome.Stage {
		case "done", "error", "canceled":
			return outcome
		}
	}
	t.Fatal("fast shuffle did not finish")
	return result{}
}

func TestFastShuffleRecoversAfterRestart(t *testing.T) {
	sourceID, backupID := strings.Repeat("s", 22), strings.Repeat("b", 22)
	local := playlistItem{URI: "spotify:local:Artist:Album:Track:123", Local: true}
	first := playlistItem{URI: "spotify:track:" + strings.Repeat("a", 22)}
	second := playlistItem{URI: "spotify:track:" + strings.Repeat("b", 22)}
	sourcePath, backupPath := "/v1/playlists/"+sourceID, "/v1/playlists/"+backupID
	for _, scenario := range []string{"applied", "no confirmation", "outside edit"} {
		t.Run(scenario, func(t *testing.T) {
			source := []playlistItem{local}
			version := "start"
			if scenario == "applied" {
				source, version = append(source, first), "applied"
			}
			if scenario == "outside edit" {
				source, version = append(source, second), "outside"
			}
			writes := 0
			app := testApp(t, func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == sourcePath:
					return upstream(200, fmt.Sprintf(`{"name":"Source","snapshot_id":%q,"owner":{"id":"me"},"items":{"total":%d}}`, version, len(source)))
				case r.Method == http.MethodGet && r.URL.Path == backupPath:
					return upstream(200, `{"name":"Backup","public":false,"snapshot_id":"backup","owner":{"id":"me"},"items":{"total":2}}`)
				case r.Method == http.MethodGet && r.URL.Path == sourcePath+"/items":
					entries := make([]map[string]any, 0, len(source))
					for _, item := range source {
						entries = append(entries, map[string]any{"is_local": item.Local, "item": map[string]string{"uri": item.URI}})
					}
					body, _ := json.Marshal(map[string]any{"items": entries})
					return upstream(200, string(body))
				case r.Method == http.MethodPost && r.URL.Path == sourcePath+"/items":
					writes++
					var payload struct {
						URIs     []string
						Position int
					}
					if json.NewDecoder(r.Body).Decode(&payload) != nil || payload.Position != 2 || !slices.Equal(payload.URIs, []string{second.URI}) {
						t.Error("restart retried the pending append instead of resuming at the next operation")
						return upstream(400, "{}")
					}
					source, version = append(source, second), "done"
					return upstream(201, `{"snapshot_id":"done"}`)
				default:
					t.Errorf("unexpected Spotify request after restart: %s %s", r.Method, r.URL.Path)
					return upstream(400, "{}")
				}
			})
			app.spotify.token = oauth2.Token{AccessToken: "access", RefreshToken: "saved", Expiry: time.Now().Add(time.Hour)}
			state, err := app.spotify.loadFastState()
			if err != nil {
				t.Fatal(err)
			}
			target := []playlistItem{local, first, second}
			state.Inventory[backupID] = cachedPlaylist{Snapshot: "backup", Items: []playlistItem{first, second}}
			state.Run = &fastRun{
				ID: "restart", PlaylistID: sourceID, StartedAt: time.Now().UTC(),
				Plan: &fastPlan{Snapshot: "start", Current: []playlistItem{local}, Target: target, Pending: true,
					Backup: result{BackupPlaylistID: backupID}, Operations: []shuffleOperation{
						{Kind: writeItems, Position: 1, URIs: []string{first.URI}},
						{Kind: writeItems, Position: 2, URIs: []string{second.URI}},
					},
				},
			}
			if err := state.save(); err != nil {
				t.Fatal(err)
			}
			app.restoreFastJob()
			owner := ownerSession(t, app)
			auth := func(r *http.Request) { r.AddCookie(owner) }
			outcome := awaitFastResult(t, app, "/shuffle/status/restart", auth)
			if scenario == "applied" {
				if outcome.Stage != "done" || writes != 1 || !slices.Equal(source, target) {
					t.Fatalf("restart failed to resume the saved target: %+v, writes %d", outcome, writes)
				}
			} else {
				if outcome.Code != "shuffle_write_uncertain" || !outcome.RecoveryPending || writes != 0 {
					t.Fatalf("restart should pause before another write: %+v, writes %d", outcome, writes)
				}
				discard := "/shuffle/status/restart/discard"
				if response := send(t, app, http.MethodPost, discard, "{}", auth); response.Code != http.StatusConflict {
					t.Fatalf("discard should protect missing source items: %d %s", response.Code, response.Body)
				}
				source, version = slices.Clone(target), "restored"
				if response := send(t, app, http.MethodPost, discard, "{}", auth); response.Code != http.StatusNoContent || writes != 0 {
					t.Fatalf("discard should accept a complete restored inventory without edits: %d %s", response.Code, response.Body)
				}
			}
		})
	}
}

func TestBackupPatchCanUseSeveralBatchesWhenCheaper(t *testing.T) {
	items := make([]playlistItem, 885)
	for index := range items {
		items[index] = playlistItem{URI: fmt.Sprintf("spotify:track:%022d", index)}
	}
	patch, cheaper := planBackupPatch(items[:735], items)
	if !cheaper || len(patch.remove) != 0 || !slices.Equal(patch.add, itemURIs(items[735:])) {
		t.Fatalf("expected a two-write append plan, got %d removals and %d additions", len(patch.remove), len(patch.add))
	}

	original := []playlistItem{items[0], items[0], items[1], items[2], items[3], items[4], items[5]}
	patch, cheaper = planBackupPatch(original, original[1:])
	if !cheaper || !slices.Equal(patch.remove, []string{items[0].URI}) || !slices.Equal(patch.add, patch.remove) {
		t.Fatal("a one-copy reduction must preserve the remaining duplicate")
	}
}

func TestSourcePlansPreserveTheTarget(t *testing.T) {
	random := rand.New(rand.NewPCG(190, 732))
	for trial := 0; trial < 120; trial++ {
		total := 2 + random.IntN(240)
		items := make([]playlistItem, total)
		for position := range items {
			if random.IntN(12) == 0 {
				items[position] = playlistItem{URI: fmt.Sprintf("spotify:local:Artist:Album:%d:120", position), Local: true}
			} else {
				items[position] = playlistItem{URI: fmt.Sprintf("spotify:track:%022d", random.IntN(total))}
			}
		}
		if trial%4 == 0 {
			items[0] = playlistItem{}
		}
		order := random.Perm(total)
		intended := playlistItemsAt(items, order)
		wantLocal := countItems(slices.DeleteFunc(slices.Clone(items), func(item playlistItem) bool { return !item.Local }))
		current := items
		for _, op := range planSourceShuffle(items, order) {
			var err error
			current, err = op.apply(current)
			if err != nil {
				t.Fatalf("trial %d generated an invalid operation: %v", trial, err)
			}
			left := slices.DeleteFunc(slices.Clone(current), func(item playlistItem) bool { return !item.Local })
			if len(wantLocal) != len(countItems(left)) {
				t.Fatalf("trial %d lost a local entry mid-shuffle", trial)
			}
			for item, count := range countItems(left) {
				if wantLocal[item] != count {
					t.Fatalf("trial %d changed a local entry count mid-shuffle", trial)
				}
			}
		}
		if !slices.Equal(current, intended) {
			t.Fatalf("trial %d did not reach the shuffled target", trial)
		}
	}
}
