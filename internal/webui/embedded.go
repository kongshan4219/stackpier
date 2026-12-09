//go:build webui

package webui

import (
	"embed"
	"net/http"
	"strings"
)

//go:embed dist/index.html all:dist
var bundle embed.FS

// Handler serves the embedded UI alongside the existing API.
func Handler(api http.Handler) http.Handler {
	files := http.FS(bundle)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if path == "/api" || strings.HasPrefix(path, "/api/") {
			api.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		// The frontend routes on the URL fragment. Only the root maps to index.html.
		if path == "/" {
			path = "/index.html"
		}
		file, err := files.Open("dist" + path)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil || info.IsDir() {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, info.Name(), info.ModTime(), file)
	})
}
