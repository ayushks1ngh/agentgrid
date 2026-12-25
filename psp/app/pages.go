package app

import (
	"html"
	"io"
	"net/http"
	"path"
	"strings"

	"github.com/ayushks1ngh/npci/core/static"
)

// Pages the server writes itself: the app list, an app's consent page, and what a person sees when
// there is nothing at an address. They take their look from tokens.css like every other page
// (ADR-079) and run no script.

const pageShell = `<!doctype html><html lang="en" data-theme="dark"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><meta name="color-scheme" content="dark"><title>{title} · Agentgrid</title>
<link rel="icon" href="/favicon.svg" type="image/svg+xml"><link rel="stylesheet" href="/tokens.css">
<style>*{box-sizing:border-box}body{margin:0;background:var(--bg);color:var(--ink);font:15px/1.55 var(--font-body);padding:24px 16px 48px}a{color:var(--accent)}
.wrap,.top{max-width:760px;margin:0 auto}.top{margin-bottom:18px}.brand{display:inline-flex;gap:10px;align-items:center;font-weight:700;color:var(--ink);text-decoration:none}.brand img{width:28px;height:28px}
h1{margin:0 0 6px;font-size:26px;letter-spacing:-.02em}h2{margin:0 0 4px;font-size:17px}.muted{color:var(--muted);font-size:13px}
.card{background:var(--card);border:1px solid var(--line);border-radius:var(--radius);box-shadow:var(--shadow);padding:18px 20px;margin-top:14px}.mid{max-width:440px;margin:8vh auto 0;padding:24px}.mid h1{font-size:20px}
ul{padding-left:20px}li{margin:6px 0}.row{display:flex;gap:10px;margin-top:18px}button{flex:1;min-height:46px;border-radius:var(--radius-sm);font:inherit;font-weight:600;cursor:pointer;border:1px solid var(--line);background:transparent;color:inherit}button.ok{background:var(--accent);color:var(--accent-ink);border:0}</style>
</head><body><div class="top"><a class="brand" href="/"><img src="/favicon.svg" alt="">Agentgrid</a></div>{body}</body></html>`

// writePage sends one of the server's own pages. title is escaped here; body is HTML, already escaped.
func writePage(w http.ResponseWriter, code int, title, body string) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	if h.Get("Content-Security-Policy") == "" {
		h.Set("Content-Security-Policy", PagePolicy)
	}
	w.WriteHeader(code)
	_, _ = io.WriteString(w, strings.NewReplacer("{title}", html.EscapeString(title), "{body}", body).Replace(pageShell))
}

// messagePage tells a person one thing. Both texts are escaped.
func messagePage(w http.ResponseWriter, code int, title, text string) {
	writePage(w, code, title, `<main class="card mid"><h1>`+html.EscapeString(title)+`</h1><p>`+html.EscapeString(text)+`</p><p class="muted"><a href="/">Go to the home page</a></p></main>`)
}

// orNotFound serves the site's files, and a page instead of bare words to a browser that asks for
// one there is not. A program still gets the short text.
func orNotFound(sub *static.Files) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if r.Method == http.MethodGet && name != "" && !sub.Has(name) && strings.Contains(r.Header.Get("Accept"), "text/html") {
			w.Header().Set("Cache-Control", "no-store")
			messagePage(w, http.StatusNotFound, "There is no page here", "The address may be mistyped, or the page has moved.")
			return
		}
		sub.ServeHTTP(w, r)
	})
}
