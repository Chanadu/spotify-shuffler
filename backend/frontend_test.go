package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestFrontendRoutes(t *testing.T) {
	for _, prefix := range []string{"", "/spotify-shuffle"} {
		t.Run("mount="+prefix, func(t *testing.T) {
			app := &appServer{cfg: config{base: "https://pi.example" + prefix, prefix: prefix}}
			for _, page := range []struct {
				path, contentType, body string
			}{
				{"/", "text/html", `src="assets/app.js"`},
				{"/assets/app.js", "javascript", "loadApp()"},
				{"/sw.js", "javascript", "self.registration.scope"},
				{"/assets/manifest.webmanifest", "application/manifest+json", `"display": "standalone"`},
				{"/assets/shuffle-180.png", "image/png", ""},
				{"/assets/shuffle-192.png", "image/png", ""},
				{"/assets/shuffle-512.png", "image/png", ""},
				{"/assets/spotify.png", "image/png", ""},
				{"/api/session", "application/json", `"login_url":"https://pi.example` + prefix + `/auth/login"`},
			} {
				w := send(t, app, http.MethodGet, page.path, "", nil)
				if w.Code != http.StatusOK || !strings.Contains(w.Header().Get("Content-Type"), page.contentType) ||
					!strings.Contains(w.Body.String(), page.body) {
					t.Errorf("GET %s%s returned %d %s", prefix, page.path, w.Code, w.Header().Get("Content-Type"))
				}
			}
		})
	}
}
