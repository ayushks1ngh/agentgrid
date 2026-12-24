// Package static serves the files embedded in a binary: pages, scripts and styles.
//
// Each file is read once, compressed if that makes it smaller, and given an ETag.
// A browser then downloads a file once; afterwards it asks whether the file has
// changed and is told "not modified" with no body. A page that must never be
// stored sets Cache-Control: no-store before calling Serve; it is still compressed.
package static

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
)

type file struct {
	raw, gz []byte // gz is nil when compressing does not help
	tag     string // the ETag without its quotes; the compressed copy's is tag + "-gz"
	ctype   string
}

// Files is a set of embedded files, ready to serve.
type Files struct {
	m map[string]file
	// PagePolicy, when set, is the Content-Security-Policy sent with every .html file whose
	// caller has not set one.
	PagePolicy string
}

// New reads every file under fsys.
func New(fsys fs.FS) (*Files, error) {
	s := &Files{m: map[string]file{}}
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		f := file{raw: b, tag: hex.EncodeToString(sum[:8]), ctype: contentType(p, b)}
		if compressible(f.ctype) {
			var buf bytes.Buffer
			zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
			_, _ = zw.Write(b)
			_ = zw.Close()
			if buf.Len() < len(b) {
				f.gz = buf.Bytes()
			}
		}
		s.m[p] = f
		return nil
	})
	return s, err
}

// Must is New for files compiled into the binary, where a failure is a build mistake.
func Must(fsys fs.FS, err error) *Files {
	if err != nil {
		panic(err)
	}
	s, err := New(fsys)
	if err != nil {
		panic(err)
	}
	return s
}

// Has says whether a file of that name is in the set.
func (s *Files) Has(name string) bool { _, ok := s.m[name]; return ok }

// Serve writes one file. Headers the caller has already set (Content-Type,
// Cache-Control) are kept; without a Cache-Control the browser may keep the file
// but must ask whether it changed before using it.
func (s *Files) Serve(w http.ResponseWriter, r *http.Request, name string) {
	f, ok := s.m[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	h := w.Header()
	if h.Get("Content-Type") == "" {
		h.Set("Content-Type", f.ctype)
	}
	if h.Get("Cache-Control") == "" {
		h.Set("Cache-Control", "no-cache")
	}
	if s.PagePolicy != "" && strings.HasSuffix(name, ".html") && h.Get("Content-Security-Policy") == "" {
		h.Set("Content-Security-Policy", s.PagePolicy)
	}
	body, tag := f.raw, f.tag
	if f.gz != nil {
		h.Add("Vary", "Accept-Encoding")
		if acceptsGzip(r.Header.Get("Accept-Encoding")) {
			body, tag = f.gz, f.tag+"-gz"
			h.Set("Content-Encoding", "gzip")
		}
	}
	h.Set("ETag", `"`+tag+`"`)
	if sameFile(r.Header.Get("If-None-Match"), f.tag) {
		h.Del("Content-Type")
		h.Del("Content-Encoding")
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}

// ServeHTTP serves the file the request path names; "/" is index.html.
func (s *Files) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if name == "" {
		name = "index.html"
	}
	s.Serve(w, r, name)
}

// sameFile says whether an If-None-Match header names this file, compressed or not.
func sameFile(header, tag string) bool {
	for _, t := range strings.Split(header, ",") {
		t = strings.Trim(strings.TrimPrefix(strings.TrimSpace(t), "W/"), `"`)
		if t != "" && (t == "*" || t == tag || t == tag+"-gz") {
			return true
		}
	}
	return false
}

func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if n := strings.TrimSpace(name); n != "gzip" && n != "*" {
			continue
		}
		if q, ok := strings.CutPrefix(strings.TrimSpace(params), "q="); ok {
			v, err := strconv.ParseFloat(q, 64)
			return err != nil || v > 0
		}
		return true
	}
	return false
}

var types = map[string]string{
	".html":        "text/html; charset=utf-8",
	".css":         "text/css; charset=utf-8",
	".js":          "text/javascript; charset=utf-8",
	".json":        "application/json",
	".webmanifest": "application/manifest+json",
	".svg":         "image/svg+xml",
	".png":         "image/png",
	".txt":         "text/plain; charset=utf-8",
}

func contentType(name string, b []byte) string {
	ext := strings.ToLower(path.Ext(name))
	if t, ok := types[ext]; ok {
		return t
	}
	if t := mime.TypeByExtension(ext); t != "" {
		return t
	}
	return http.DetectContentType(b)
}

func compressible(ctype string) bool {
	t, _, _ := strings.Cut(ctype, ";")
	return strings.HasPrefix(t, "text/") || t == "application/json" || t == "application/manifest+json" || t == "image/svg+xml"
}
