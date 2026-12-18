package frontend

import (
	"embed"
	"net/http"
)

//go:embed index.html assets sw.js
var files embed.FS

func ServeApp(w http.ResponseWriter, r *http.Request) {
	http.ServeFileFS(w, r, files, "index.html")
}

func ServeWorker(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	http.ServeFileFS(w, r, files, "sw.js")
}

func ServeAsset(w http.ResponseWriter, r *http.Request) {
	if r.PathValue("asset") == "manifest.webmanifest" {
		w.Header().Set("Content-Type", "application/manifest+json")
	}
	http.ServeFileFS(w, r, files, "assets/"+r.PathValue("asset"))
}
