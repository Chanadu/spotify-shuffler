package frontend

import (
	"embed"
	"net/http"
)

//go:embed index.html assets
var files embed.FS

func ServeApp(w http.ResponseWriter, r *http.Request) {
	http.ServeFileFS(w, r, files, "index.html")
}

func ServeAsset(w http.ResponseWriter, r *http.Request) {
	http.ServeFileFS(w, r, files, "assets/"+r.PathValue("asset"))
}
