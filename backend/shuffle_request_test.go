package main

import (
	"context"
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

func TestFastShuffleRequestSimulation(t *testing.T) {
	for _, test := range []struct {
		name            string
		catalog, locals int
		seed            uint64
		limit           int
	}{
		{"original", 105, 3, 17, 8},
		{"700 songs with local files", 690, 10, 17, 29},
		{"group local files before adding batches", 690, 10, 20, 29},
		{"mixed anchors", 300, 10, 23, 18},
		{"avoid extra verification pages", 300, 10, 35, 19},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, different := range []bool{false, true} {
				simulateSourceRequests(t, different, test.catalog, test.locals, test.seed, test.limit)
			}
		})
	}
}

func simulateSourceRequests(t *testing.T, differentSnapshots bool, spotifyItems, locals int, seed uint64, limit int) {
	id := strings.Repeat("s", 22)
	path := "/v1/playlists/" + id
	entries := make([]playlistItem, spotifyItems+locals)
	for index := range entries {
		entries[index] = playlistItem{URI: fmt.Sprintf("spotify:track:%022d", index)}
	}
	entries[2] = entries[1]
	for i := range locals {
		index := i * len(entries) / locals
		if locals == 3 {
			index = []int{0, 45, 100}[i]
		}
		entries[index] = playlistItem{URI: fmt.Sprintf("spotify:local:Artist:Album:%d:120", index), Local: true}
	}
	order := rand.New(rand.NewPCG(seed, 23)).Perm(len(entries))
	target := playlistItemsAt(entries, order)
	operations := planSourceShuffle(entries, order)
	actual := slices.Clone(entries)
	var reads, writes, version, checkpoints int
	snapshot := func() string { return "read-" + strconv.Itoa(version) }
	app := testApp(t, func(r *http.Request) (*http.Response, error) {
		reply := func(value any) (*http.Response, error) {
			body, err := json.Marshal(value)
			if err != nil {
				return nil, err
			}
			return upstream(http.StatusOK, string(body))
		}
		if r.Method == http.MethodGet {
			if writes > 0 && writes < len(operations) {
				t.Fatalf("unexpected read between writes at step %d", writes)
			}
			reads++
			switch r.URL.Path {
			case path:
				t.Fatal("a fresh plan should need only the final item pages")
			case path + "/items":
				offset, err := strconv.Atoi(r.URL.Query().Get("offset"))
				if err != nil || offset < 0 || offset > len(actual) {
					t.Fatalf("bad page offset: %s", r.URL.RawQuery)
				}
				if offset == 0 {
					checkpoints++
					if writes != len(operations) {
						t.Fatal("unexpected full read before completion")
					}
				}
				end := min(offset+playlistBatchSize, len(actual))
				items := make([]map[string]any, 0, end-offset)
				for _, item := range actual[offset:end] {
					items = append(items, map[string]any{"is_local": item.Local, "item": map[string]string{"uri": item.URI}})
				}
				var next any
				if end < len(actual) {
					next = "another-page"
				}
				return reply(map[string]any{"items": items, "next": next})
			}
		}
		if r.URL.Path != path+"/items" {
			t.Fatalf("unexpected simulated request: %s %s", r.Method, r.URL.Path)
		}
		writes++
		switch r.Method {
		case http.MethodDelete:
			var body struct{ Items []struct{ URI string } }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			for _, item := range body.Items {
				if !spotifyItemURI.MatchString(item.URI) {
					t.Fatalf("deletion included a non-catalog entry: %s", item.URI)
				}
				actual = slices.DeleteFunc(actual, func(entry playlistItem) bool { return entry.URI == item.URI })
			}
		case http.MethodPost:
			var body struct {
				URIs     []string
				Position int
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			insert := make([]playlistItem, 0, len(body.URIs))
			for _, uri := range body.URIs {
				if !spotifyItemURI.MatchString(uri) {
					t.Fatalf("insertion included a non-catalog entry: %s", uri)
				}
				insert = append(insert, playlistItem{URI: uri})
			}
			actual = slices.Insert(actual, body.Position, insert...)
		case http.MethodPut:
			var body playlistMove
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body.SnapshotID != "" {
				t.Fatalf("move supplied a snapshot %q", body.SnapshotID)
			}
			moved := slices.Clone(actual[body.RangeStart : body.RangeStart+body.RangeLength])
			if operations[writes-1].Kind == moveLocal {
				for _, item := range moved {
					if !item.localFile() {
						t.Fatal("local move selected a catalog item")
					}
				}
			}
			actual = slices.Delete(actual, body.RangeStart, body.RangeStart+body.RangeLength)
			before := body.InsertBefore
			if before > body.RangeStart {
				before -= len(moved)
			}
			actual = slices.Insert(actual, before, moved...)
		default:
			t.Fatalf("unexpected simulated method: %s", r.Method)
		}
		version++
		if !differentSnapshots {
			return reply(map[string]string{"snapshot_id": snapshot()})
		}
		// This matches the live API behavior that motivates reconciliation.
		return reply(map[string]string{"snapshot_id": "write-" + strconv.Itoa(version)})
	})
	app.spotify.token = oauth2.Token{AccessToken: "fake", RefreshToken: "fake", Expiry: time.Now().Add(time.Hour)}
	state, err := app.spotify.loadFastState()
	if err != nil {
		t.Fatal(err)
	}
	state.Run = &fastRun{PlaylistID: id, Plan: &fastPlan{
		sourceLoaded: true, Snapshot: snapshot(), Current: entries, Target: target, Operations: operations,
	}}
	outcome, err := app.spotify.executeSourceShuffle(context.Background(), state, func(result) error { return nil })
	if err != nil || outcome.Stage != "done" || !slices.Equal(actual, target) || writes != len(operations) {
		t.Fatalf("simulation failed to reach the target with all local entries and duplicates: %+v (%v)", outcome, err)
	}
	t.Logf("%d Spotify items, %d locals, different snapshots=%t: %d reads + %d writes = %d requests", spotifyItems, locals, differentSnapshots, reads, writes, reads+writes)
	if checkpoints != 1 {
		t.Fatalf("expected one full read, got %d", checkpoints)
	}
	expected := len(operations) + (len(entries)+playlistBatchSize-1)/playlistBatchSize
	if reads+writes != expected {
		t.Fatalf("planner estimated %d requests, got %d", expected, reads+writes)
	}
	if reads+writes > limit {
		t.Fatalf("used %d requests, allowed at most %d", reads+writes, limit)
	}
}

func TestRestoredShuffleRejectsChangedCountBeforeFirstWrite(t *testing.T) {
	app := testApp(t, func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || !strings.Contains(r.URL.Query().Get("fields"), "items(total)") {
			t.Fatalf("expected a combined version and count check, got %s %s", r.Method, r.URL)
		}
		return upstream(200, `{"snapshot_id":"same","owner":{"id":"me"},"items":{"total":3}}`)
	})
	app.spotify.token = oauth2.Token{AccessToken: "fake", RefreshToken: "fake", Expiry: time.Now().Add(time.Hour)}
	entries := []playlistItem{{URI: "spotify:local:A:B:C:120", Local: true}, {URI: "spotify:track:" + strings.Repeat("a", 22)}}
	plan := &fastPlan{Snapshot: "same", Current: entries, Operations: planSourceShuffle(entries, []int{1, 0})}
	err := app.spotify.advanceShufflePlan(context.Background(), &fastState{}, "/playlists/test", plan, true, nil)
	if conflict, ok := err.(*shuffleError); !ok || conflict.code != "playlist_changed" || plan.Pending {
		t.Fatalf("expected a playlist conflict before writing, got %v", err)
	}
}

func TestSourceCheckpointsRejectWrongLocalFile(t *testing.T) {
	for _, stage := range []string{"resume after removals", "resume", "completion"} {
		t.Run(stage, func(t *testing.T) {
			app := testApp(t, func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet {
					t.Fatalf("unexpected write after local file mismatch: %s", r.Method)
				}
				if strings.HasSuffix(r.URL.Path, "/items") {
					return upstream(200, `{"items":[{"is_local":true,"item":{"uri":"spotify:local:A:B:Wrong:120"}}]}`)
				}
				return upstream(200, `{"snapshot_id":"current","owner":{"id":"me"},"items":{"total":1}}`)
			})
			app.spotify.token = oauth2.Token{AccessToken: "fake", RefreshToken: "fake", Expiry: time.Now().Add(time.Hour)}
			local := playlistItem{URI: "spotify:local:A:B:Expected:120", Local: true}
			track := playlistItem{URI: "spotify:track:" + strings.Repeat("a", 22)}
			plan := &fastPlan{Snapshot: "current", Current: []playlistItem{local}, Next: 1,
				Operations: []shuffleOperation{{Kind: removeItems, URIs: []string{track.URI}}, {Kind: writeItems, Position: 1, URIs: []string{track.URI}}},
				Target:     []playlistItem{local, track}}
			switch stage {
			case "resume":
				plan.Operations[0].Kind = moveLocal
			case "completion":
				plan.Operations = plan.Operations[:1]
				plan.Target = plan.Current
			}
			state := &fastState{Run: &fastRun{PlaylistID: "test", Plan: plan}}
			_, err := app.spotify.executeSourceShuffle(context.Background(), state, func(result) error { return nil })
			if !playlistReadMismatch(err) || plan.Pending {
				t.Fatalf("expected a pause on a different local file, got %v", err)
			}
		})
	}
}
