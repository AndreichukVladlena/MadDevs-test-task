// Package shopui serves the buyer page from the shop binary.
package shopui

import (
	"embed"
	"net/http"

	"maddevs.test/payments/internal/panel"
)

//go:embed static/index.html static/style.css static/app.mjs static/client.mjs static/view.mjs
var files embed.FS

func Register(mux *http.ServeMux) {
	serve := func(pattern, name, mime string) {
		body, err := files.ReadFile("static/" + name)
		if err != nil {
			panic(err) // All files must be present in the embedded filesystem.
		}
		if name == "index.html" {
			body = panel.RenderPage(name, body)
		}
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusMethodNotAllowed)
				w.Write([]byte(`{"error":{"code":"method_not_allowed","retryable":false}}`))
				return
			}
			w.Header().Set("Content-Type", mime+"; charset=utf-8")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
			if r.Method == http.MethodGet {
				w.Write(body)
			}
		})
	}
	serve("/{$}", "index.html", "text/html")
	serve("/assets/style.css", "style.css", "text/css")
	for _, name := range []string{"app.mjs", "client.mjs", "view.mjs"} {
		serve("/assets/"+name, name, "text/javascript")
	}
}
