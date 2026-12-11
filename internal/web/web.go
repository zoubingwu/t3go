// Package web serves the embedded browser client on the API origin.
package web

import (
	"bytes"
	"compress/gzip"
	"embed"
	"io"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"
)

//go:embed assets/*.gz
var assets embed.FS

func Serve(w http.ResponseWriter, r *http.Request) {
	name := "index.html"
	switch r.URL.Path {
	case "/", "/pair":
	default:
		if !strings.HasPrefix(r.URL.Path, "/ui/") || strings.TrimPrefix(r.URL.Path, "/ui/") != path.Base(r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		name = path.Base(r.URL.Path)
	}
	data, err := assets.ReadFile("assets/" + name + ".gz")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	h.Set("Content-Type", mime.TypeByExtension(path.Ext(name)))
	h.Set("Cache-Control", "no-cache")
	h.Add("Vary", "Accept-Encoding")
	if strings.Contains(","+strings.ReplaceAll(r.Header.Get("Accept-Encoding"), " ", "")+",", ",gzip,") {
		h.Set("Content-Encoding", "gzip")
	} else {
		reader, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			http.Error(w, "Invalid web asset", 500)
			return
		}
		defer reader.Close()
		data, err = io.ReadAll(reader)
		if err != nil {
			http.Error(w, "Invalid web asset", 500)
			return
		}
	}
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}
