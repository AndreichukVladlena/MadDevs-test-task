// Package panel serves fixed, token-free test pages on separate HTTP origins.
package panel

import (
	"bytes"
	"embed"
	"html/template"
	"net/http"
	"os"
	"strconv"
)

//go:embed static/*
var files embed.FS

// RenderPage passes only a validated public port, never the environment or credentials.
func RenderPage(name string, body []byte) []byte {
	key, fallback := "MOCK_PORT", "8081"
	if name == "operator.html" {
		key, fallback = "SHOP_PORT", "8080"
	}
	port := os.Getenv(key)
	if port == "" {
		port = fallback
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		n = 0
	}
	var html bytes.Buffer
	page := template.Must(template.New(name).Parse(string(body)))
	data := struct {
		Test bool
		Port uint64
	}{os.Getenv("MOCK_TEST_MODE") == "true", n}
	if err := page.Execute(&html, data); err != nil {
		panic(err)
	}
	return html.Bytes()
}

func serve(mux *http.ServeMux, path, name, mime string) {
	body, err := files.ReadFile("static/" + name)
	if err != nil {
		panic(err)
	}
	if mime == "text/html" {
		body = RenderPage(name, body)
	}
	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" && r.Method != "HEAD" {
			w.Header().Set("Allow", "GET, HEAD")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(405)
			w.Write([]byte(`{"error":{"code":"method_not_allowed","retryable":false}}`))
			return
		}
		w.Header().Set("Content-Type", mime+"; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src data:; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
		if r.Method == "GET" {
			w.Write(body)
		}
	})
}

func Register(mux *http.ServeMux, shop bool) {
	path, name := "/{$}", "operator"
	if shop {
		path, name = "/demo", "demo"
	}
	serve(mux, path, name+".html", "text/html")
	serve(mux, "/panel/style.css", "style.css", "text/css")
	serve(mux, "/panel/session.mjs", "session.mjs", "text/javascript")
	serve(mux, "/panel/common.mjs", "common.mjs", "text/javascript")
	serve(mux, "/panel/"+name+".mjs", name+".mjs", "text/javascript")
}
