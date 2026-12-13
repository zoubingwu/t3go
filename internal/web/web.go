// Package web serves the embedded browser client on the API origin.
package web

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	_ "embed"
	"io"
	"mime"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"t3go/internal/httpbody"
)

//go:embed client.tar.gz
var archive []byte

// Expand the client once, when the first browser requests it.
var loadAssets = sync.OnceValues(func() (map[string][]byte, error) {
	compressed, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	defer compressed.Close()
	files := make(map[string][]byte)
	reader := tar.NewReader(compressed)
	for {
		entry, err := reader.Next()
		if err == io.EOF {
			return files, nil
		}
		if err != nil {
			return nil, err
		}
		data := make([]byte, entry.Size)
		if _, err := io.ReadFull(reader, data); err != nil {
			return nil, err
		}
		files[entry.Name] = data
	}
})

func pageRoute(route, environmentID string) bool {
	switch route {
	case "/", "/pair", "/new", "/welcome", "/settings",
		"/settings/about", "/settings/access", "/settings/appearance", "/settings/archived", "/settings/beta",
		"/settings/browser", "/settings/chat", "/settings/connections", "/settings/devices", "/settings/diagnostics",
		"/settings/diffs", "/settings/general", "/settings/integrations", "/settings/keybindings", "/settings/labs",
		"/settings/maintenance", "/settings/open-source-licenses", "/settings/projects", "/settings/providers",
		"/settings/scheduled-tasks", "/settings/secrets", "/settings/snap-shot", "/settings/source-control",
		"/settings/storage", "/settings/threads", "/settings/tools", "/settings/voice", "/settings/worktrees":
		return true
	}
	parts := strings.Split(strings.TrimPrefix(route, "/"), "/")
	switch len(parts) {
	case 2:
		return parts[1] != "" && (parts[0] == "draft" || parts[0] == "projects" || parts[0] == environmentID)
	case 3:
		return parts[0] == "threads" && parts[1] == environmentID && parts[2] != ""
	}
	return false
}

func Serve(w http.ResponseWriter, r *http.Request, environmentID string) {
	name := "index.html"
	if !pageRoute(r.URL.EscapedPath(), environmentID) {
		if r.URL.Path != "/third-party-licenses.json" && !strings.HasPrefix(r.URL.Path, "/ui/") {
			http.NotFound(w, r)
			return
		}
		name = strings.TrimPrefix(r.URL.Path, "/")
	}
	files, err := loadAssets()
	if err != nil {
		http.Error(w, "Invalid web archive", http.StatusInternalServerError)
		return
	}
	data, ok := files[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'; style-src 'self' 'unsafe-inline'; worker-src 'self' blob:; connect-src 'self' blob:; img-src 'self' data: blob:; media-src 'self' blob:; font-src 'self' data:; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	h.Set("Content-Type", mime.TypeByExtension(path.Ext(name)))
	h.Set("Cache-Control", "no-cache")
	if r.Header.Get("Range") == "" {
		h.Set("Accept-Ranges", "bytes")
		httpbody.Stream(w, r, http.StatusOK, int64(len(data)), bytes.NewReader(data))
		return
	}
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}
