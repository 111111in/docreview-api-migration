package migration

import (
	"embed"
	"net/http"
)

//go:embed console/index.html console/app.css console/app.js
var consoleAssets embed.FS

func registerConsole(mux *http.ServeMux) {
	assets := []struct{ pattern, file, contentType string }{
		{"GET /{$}", "index.html", "text/html; charset=utf-8"},
		{"GET /console/app.css", "app.css", "text/css; charset=utf-8"},
		{"GET /console/app.js", "app.js", "text/javascript; charset=utf-8"},
	}
	for _, asset := range assets {
		data, err := consoleAssets.ReadFile("console/" + asset.file)
		if err != nil {
			panic(err)
		}
		mux.HandleFunc(asset.pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", asset.contentType)
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
			if r.Method != http.MethodHead {
				w.Write(data)
			}
		})
	}
}
