package gateway

import (
	"net/http"
	"regexp"
)

// The Tauri webview calls this loopback server cross-origin (tauri://localhost
// -> http://127.0.0.1). WKWebView is picky about "*" with credentialed
// requests, so we echo the exact whitelisted origin instead.
var desktopOriginRE = regexp.MustCompile(`^(tauri://localhost|https?://(localhost|127\.0\.0\.1)(:\d+)?|https?://tauri\.localhost)$`)

func corsWrap(inner http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && desktopOriginRE.MatchString(origin) {
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", origin)
			h.Add("Vary", "Origin")
			h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, x-api-key")
			h.Set("Access-Control-Max-Age", "600")
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		inner.ServeHTTP(w, r)
	})
}
