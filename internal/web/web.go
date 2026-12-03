package web

import (
	"archive/zip"
	_ "embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"t3go/internal/httpbody"
)

//go:embed client.zip
var bundle string

//go:embed build-time
var timestamp string

var hashed = regexp.MustCompile(`^assets/.+-[\w-]{8}\.[^/]+$`)

// MIME types of the embedded v0.1.13 bundle, from Effect's pinned MIME table.
var mediaTypes = map[string]string{
	".css": "text/css", ".glb": "model/gltf-binary", ".js": "text/javascript", ".json": "application/json",
	".mjs": "text/javascript", ".mp3": "audio/mpeg", ".otf": "font/otf", ".png": "image/png",
	".ttf": "font/ttf", ".wasm": "application/wasm", ".webmanifest": "application/manifest+json", ".woff2": "font/woff2",
}

type Handler struct {
	buildTime time.Time
	files     fs.FS
	immutable map[string]bool
}

func New() (*Handler, error) {
	files, err := zip.NewReader(strings.NewReader(bundle), int64(len(bundle)))
	if err != nil {
		return nil, err
	}
	manifest, err := fs.ReadFile(files, ".vite/manifest.json")
	if err != nil {
		return nil, err
	}
	var entries map[string]struct {
		File        string
		CSS, Assets []string
	}
	if err = json.Unmarshal(manifest, &entries); err != nil {
		return nil, err
	}
	unix, err := strconv.ParseInt(strings.TrimSpace(timestamp), 10, 64)
	if err != nil {
		return nil, err
	}
	h := &Handler{buildTime: time.Unix(unix, 0), files: files, immutable: make(map[string]bool)}
	for _, e := range entries {
		h.immutable[e.File] = true
		for _, p := range append(e.CSS, e.Assets...) {
			h.immutable[p] = true
		}
	}
	return h, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" && r.Method != "HEAD" {
		http.NotFound(w, r)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/")
	if strings.ContainsAny(name, "\\\x00") || strings.HasPrefix(name, "..") {
		http.Error(w, "Invalid static file path", 400)
		return
	}
	if name == "" {
		name = "index.html"
	}
	name = path.Clean(name)
	if path.Ext(name) == "" {
		name = path.Join(name, "index.html")
	}
	if !fs.ValidPath(name) {
		http.Error(w, "Invalid static file path", 400)
		return
	}
	f, err := h.files.Open(name)
	if err != nil {
		name = "index.html"
		f, err = h.files.Open(name)
	}
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}
	hdr := w.Header()
	hdr.Set("Cache-Control", "no-cache")
	typ := mediaTypes[path.Ext(name)]
	if name == "index.html" || path.Ext(name) == ".html" {
		hdr.Set("Content-Security-Policy", "frame-ancestors 'none'")
		hdr.Set("X-Frame-Options", "DENY")
		typ = "text/html; charset=utf-8"
	} else {
		if h.immutable[name] && hashed.MatchString(name) {
			hdr.Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		tag := fmt.Sprintf(`W/"%x-%x"`, info.Size(), h.buildTime.UnixMilli())
		hdr.Set("ETag", tag)
		hdr.Set("Last-Modified", h.buildTime.UTC().Format(http.TimeFormat))
		if matches := r.Header.Values("If-None-Match"); matches != nil {
			for s := range strings.SplitSeq(strings.Join(matches, ","), ",") {
				s = strings.TrimSpace(s)
				wildcard := s == "*"
				if len(s) >= 2 && strings.EqualFold(s[:2], "W/") {
					s = s[2:]
				}
				if wildcard || s == tag[2:] {
					hdr.Set("Vary", "Accept-Encoding")
					w.WriteHeader(304)
					return
				}
			}
		} else if since, err := http.ParseTime(r.Header.Get("If-Modified-Since")); err == nil && !since.Before(h.buildTime) {
			hdr.Set("Vary", "Accept-Encoding")
			w.WriteHeader(304)
			return
		}
	}
	if typ == "" {
		typ = "application/octet-stream"
	}
	hdr.Set("Content-Type", typ)
	httpbody.Stream(w, r, 200, info.Size(), f)
}
