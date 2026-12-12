package web

import (
	"embed"
	"net/http"
)

//go:embed index.html dashboard.css dashboard.js
var assets embed.FS

// Register serves the local, same-origin dashboard without a frontend build.
func Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/dashboard/", http.StatusTemporaryRedirect)
	})
	server := http.FileServerFS(assets)
	for _, path := range []string{"/dashboard/{$}", "/dashboard/dashboard.css", "/dashboard/dashboard.js"} {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Security-Policy", "default-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			http.StripPrefix("/dashboard", server).ServeHTTP(w, r)
		})
	}
}
