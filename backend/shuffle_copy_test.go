package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func TestShuffledCopyJob(t *testing.T) {
	const total = 205
	sourceID, copyID := strings.Repeat("s", 22), strings.Repeat("d", 22)
	sourcePath := "/v1/playlists/" + sourceID
	original := make([]string, total)
	for index := range original {
		original[index] = fmt.Sprintf("spotify:track:%022d", index)
	}
	original[1] = original[0]
	original[2] = "spotify:episode:" + strings.Repeat("e", 22)

	for _, scenario := range []string{"complete", "uncopyable", "partial", "canceled"} {
		t.Run(scenario, func(t *testing.T) {
			var saved []string
			var reads, creates, writes int
			secondBatch := make(chan struct{})
			unblock := make(chan struct{})
			defer close(unblock)
			app := testApp(t, func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == sourcePath:
					return upstream(http.StatusOK, fmt.Sprintf(`{"name":"Library","snapshot_id":"original","owner":{"id":"me"},"items":{"total":%d}}`, total))
				case r.Method == http.MethodGet && r.URL.Path == sourcePath+"/items":
					offset, err := strconv.Atoi(r.URL.Query().Get("offset"))
					if err != nil || offset != reads*100 || offset >= total || r.URL.Query().Get("limit") != "100" {
						t.Errorf("unexpected playlist page: %s", r.URL.RawQuery)
						return upstream(http.StatusBadRequest, `{}`)
					}
					reads++
					end := min(offset+100, total)
					items := make([]map[string]any, 0, end-offset)
					for _, uri := range original[offset:end] {
						items = append(items, map[string]any{"item": map[string]string{"uri": uri}})
					}
					if offset == 0 {
						items[1] = map[string]any{"track": map[string]string{"uri": original[1]}}
						if scenario == "uncopyable" {
							items[0] = map[string]any{"is_local": true}
						}
					}
					var next any
					if end < total {
						next = "next-page"
					}
					body, _ := json.Marshal(map[string]any{"items": items, "next": next})
					return upstream(http.StatusOK, string(body))
				case r.Method == http.MethodPost && r.URL.Path == "/v1/me/playlists":
					creates++
					var playlist struct {
						Name   string
						Public *bool
					}
					if err := json.NewDecoder(r.Body).Decode(&playlist); err != nil || playlist.Name != "Library (Shuffled copy)" ||
						playlist.Public == nil || *playlist.Public {
						t.Errorf("expected a new private shuffled copy, got %+v (%v)", playlist, err)
						return upstream(http.StatusBadRequest, `{}`)
					}
					return upstream(http.StatusCreated, fmt.Sprintf(`{"id":%q}`, copyID))
				case r.Method == http.MethodPost && r.URL.Path == "/v1/playlists/"+copyID+"/items":
					writes++
					var body struct{ URIs []string }
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.URIs) != min(100, total-len(saved)) {
						t.Errorf("incorrect batch size: %d (%v)", len(body.URIs), err)
						return upstream(http.StatusBadRequest, `{}`)
					}
					if scenario == "partial" && writes == 2 {
						return upstream(http.StatusForbidden, `{}`)
					}
					if scenario == "canceled" && writes == 2 {
						close(secondBatch)
						select {
						case <-r.Context().Done():
							return nil, r.Context().Err()
						case <-unblock:
							return upstream(http.StatusServiceUnavailable, `{}`)
						}
					}
					saved = append(saved, body.URIs...)
					return upstream(http.StatusCreated, `{"snapshot_id":"updated"}`)
				default:
					t.Errorf("unexpected Spotify request: %s %s", r.Method, r.URL.Path)
					return upstream(http.StatusBadRequest, `{}`)
				}
			})
			app.spotify.token = oauth2.Token{AccessToken: "access", RefreshToken: "saved", Expiry: time.Now().Add(time.Hour)}
			owner := ownerSession(t, app)
			authorize := func(r *http.Request) { r.AddCookie(owner) }
			shortcut := func(r *http.Request) {
				r.Header.Set("Authorization", "Bearer "+app.sign("reorder-shortcut:"+sourceID))
			}
			body := fmt.Sprintf(`{"playlist_id":%q}`, sourceID)
			if denied := send(t, app, http.MethodPost, "/shuffle/copy", body, shortcut); denied.Code != http.StatusUnauthorized {
				t.Fatalf("shortcut started a copy: %d", denied.Code)
			}
			job := send(t, app, http.MethodPost, "/shuffle/copy", body, authorize)
			location := strings.TrimPrefix(job.Header().Get("Location"), app.cfg.base)
			if job.Code != http.StatusAccepted || !strings.HasPrefix(location, "/shuffle/status/") {
				t.Fatalf("start copy: %d %s", job.Code, job.Body)
			}
			if denied := send(t, app, http.MethodGet, location, "", shortcut); denied.Code != http.StatusNotFound {
				t.Fatalf("shortcut could read copy status: %d", denied.Code)
			}
			if scenario == "canceled" {
				select {
				case <-secondBatch:
				case <-time.After(2 * time.Second):
					t.Fatal("second add batch did not start")
				}
				reply := send(t, app, http.MethodPost, location+"/cancel", "{}", authorize)
				if reply.Code != http.StatusNoContent {
					t.Fatalf("cancel copy: %d %s", reply.Code, reply.Body)
				}
			}
			for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				status := send(t, app, http.MethodGet, location, "", authorize)
				var result result
				if status.Code != http.StatusOK || json.Unmarshal(status.Body.Bytes(), &result) != nil {
					t.Fatalf("copy status: %d %s", status.Code, status.Body)
				}
				if result.Stage != "done" && result.Stage != "error" && result.Stage != "canceled" {
					continue
				}
				switch scenario {
				case "complete":
					if result.Stage != "done" || creates != 1 || reads != 3 || writes != 3 ||
						result.CopyPlaylistID != copyID || result.Tracks != total || result.CompletedAt.IsZero() ||
						slices.Equal(saved, original) {
						t.Fatalf("unexpected copy completion: %+v, %d creates, %d reads, %d batches", result, creates, reads, writes)
					}
					expected := slices.Clone(original)
					slices.Sort(expected)
					slices.Sort(saved)
					if !slices.Equal(saved, expected) {
						t.Fatal("copy lost or duplicated entries")
					}
				case "uncopyable":
					if result.Code != "playlist_contains_uncopyable_items" || creates != 0 || writes != 0 {
						t.Fatalf("uncopyable source should fail before creation: %+v", result)
					}
				case "partial":
					if result.Stage != "error" || result.CopyPlaylistID != copyID || result.Loaded != 100 || len(saved) != 100 ||
						!strings.Contains(result.Error, "may be incomplete") {
						t.Fatalf("unexpected partial copy: %+v", result)
					}
				case "canceled":
					if result.Stage != "canceled" || result.CopyPlaylistID != copyID || result.Loaded != 100 || writes != 2 ||
						len(saved) != 100 || !result.CompletedAt.IsZero() {
						t.Fatalf("unexpected canceled copy: %+v", result)
					}
				}
				return
			}
			t.Fatal("shuffled copy did not finish")
		})
	}
}
