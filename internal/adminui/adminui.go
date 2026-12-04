// Package adminui embeds the admin SPA and serves it at /admin.
// URLs: /admin → index.html; /admin/style.css, /admin/js/*.js → assets
// (the sub-FS root is the static dir, so asset paths are /<file>).
package adminui

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"
)

//go:embed static
var staticFS embed.FS

func Handler() http.Handler {
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(err)
	}
	fileServer := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/admin" || r.URL.Path == "/admin/":
			data, _ := fs.ReadFile(sub, "index.html")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			w.Write(data)
			return
		case strings.HasPrefix(r.URL.Path, "/admin/"):
			r.URL.Path = strings.TrimPrefix(r.URL.Path, "/admin")
			fileServer.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	})
}
