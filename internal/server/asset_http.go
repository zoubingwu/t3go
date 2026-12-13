package server

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"t3go/internal/httpbody"
)

func assetMissing(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	httpbody.Bytes(w, 404, []byte("Not Found"))
}

func (s *Server) serveAsset(w http.ResponseWriter, r *http.Request) {
	token, filename, ok := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), "/api/assets/"), "/")
	if !ok {
		assetMissing(w, r)
		return
	}
	payload := s.assetPayload(token)
	var c struct {
		Version                                int
		Kind, WorkspaceRoot, FilePath, ThemeId string
		RelativePath                           *string
		ExpiresAt                              int64
	}
	if json.Unmarshal(payload, &c) != nil || c.Version != 1 || c.ExpiresAt <= time.Now().UnixMilli() {
		assetMissing(w, r)
		return
	}
	if c.Kind == "attachment" {
		s.serveAttachment(w, r, payload)
		return
	}
	if c.Kind == "environment-theme-background" {
		s.serveThemeBackground(w, r, c.ThemeId)
		return
	}
	if c.Kind == "media-file-exact" {
		s.serveMediaFile(w, r, payload, filename)
		return
	}
	if c.Kind == "tool-output-image" {
		var claim toolImageClaims
		if json.Unmarshal(payload, &claim) != nil {
			assetMissing(w, r)
			return
		}
		img, err := s.toolImage(claim.Thread, claim.Item, claim.Index)
		if err != nil || img == nil {
			assetMissing(w, r)
			return
		}
		serveAssetBytes(w, r, img.data, img.mime)
		return
	}
	external := c.Kind == "project-favicon-external"
	path := c.FilePath
	switch {
	case external:
		if !filepath.IsAbs(path) {
			assetMissing(w, r)
			return
		}
	case c.Kind == "project-favicon" && c.RelativePath != nil && filepath.IsLocal(*c.RelativePath):
		path = filepath.Join(c.WorkspaceRoot, *c.RelativePath)
	default:
		assetMissing(w, r)
		return
	}
	f, canonical, err := s.openFavicon(c.WorkspaceRoot, path, external)
	if err != nil {
		assetMissing(w, r)
		return
	}
	defer f.Close()
	if external && canonical != path || !previewImage(canonical) {
		assetMissing(w, r)
		return
	}
	suffix := strings.ToLower(filepath.Ext(canonical))
	if suffix == ".icns" {
		png := iconPNG(f)
		if png == nil {
			assetMissing(w, r)
			return
		}
		serveAssetBytes(w, r, png, "image/png")
		return
	}
	serveAssetFile(w, r, f, iconMIME[suffix], assetIcon)
}

func serveAssetBytes(w http.ResponseWriter, r *http.Request, b []byte, mime string) {
	assetHeaders(w, mime)
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	httpbody.Bytes(w, 200, b)
}

var iconMIME = map[string]string{".avif": "image/avif", ".bmp": "image/bmp", ".gif": "image/gif", ".ico": "image/x-icon", ".heic": "image/heic", ".heif": "image/heif", ".jpeg": "image/jpeg", ".jpg": "image/jpeg", ".png": "image/png", ".svg": "image/svg+xml", ".tif": "image/tiff", ".tiff": "image/tiff", ".webp": "image/webp"}

func assetHeaders(w http.ResponseWriter, mime string) {
	h := w.Header()
	if h.Get("Cache-Control") == "" {
		h.Set("Cache-Control", "private, max-age=3600")
	}
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Type", mime)
	if mime == "image/svg+xml" {
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	}
}

var assetRangePattern = regexp.MustCompile(`(?i)^bytes=([0-9]*)-([0-9]*)$`)

func rangeNumber(s string) int64 {
	n, err := strconv.ParseInt(strings.TrimLeft(s, "0"), 10, 64)
	if err == nil {
		return n
	}
	if strings.Trim(s, "0") == "" {
		return 0
	}
	return math.MaxInt64
}

func assetRange(raw string, size int64) (int, int64, int64) {
	m := assetRangePattern.FindStringSubmatch(strings.TrimSpace(raw))
	if m == nil || m[1] == "" && m[2] == "" {
		return 200, 0, size
	}
	first, last := rangeNumber(m[1]), rangeNumber(m[2])
	if m[1] != "" && m[2] != "" {
		a, b := strings.TrimLeft(m[1], "0"), strings.TrimLeft(m[2], "0")
		if len(b) < len(a) || len(b) == len(a) && b < a {
			return 200, 0, size
		}
	}
	if size == 0 || m[1] != "" && first >= size || m[1] == "" && last == 0 {
		return 416, 0, 0
	}
	if m[1] == "" {
		first = max(int64(0), size-last)
		last = size - 1
	} else if m[2] == "" || last >= size {
		last = size - 1
	}
	if last > 1<<53-1 {
		return 416, 0, 0
	}
	return 206, first, last - first + 1
}

type assetFileKind int

const (
	assetAttachment assetFileKind = iota
	assetIcon
	assetMedia
)

func serveAssetFile(w http.ResponseWriter, r *http.Request, f *os.File, mime string, kind assetFileKind) {
	info, err := f.Stat()
	if err != nil {
		assetMissing(w, r)
		return
	}
	assetHeaders(w, mime)
	h := w.Header()
	h.Set("Accept-Ranges", "bytes")
	status, first, length := 200, int64(0), info.Size()
	if _, has := r.Header["If-Range"]; !has && r.Method == "GET" {
		status, first, length = assetRange(r.Header.Get("Range"), info.Size())
	}
	tag := fmt.Sprintf("\"%x-%x\"", info.Size(), info.ModTime().UnixMilli())
	if kind != assetAttachment {
		tag = "W/" + tag
	}
	h.Set("ETag", tag)
	if status == 416 {
		h.Set("Content-Range", fmt.Sprintf("bytes */%d", info.Size()))
		w.WriteHeader(status)
		return
	}
	if status == 206 {
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, first+length-1, info.Size()))
	}
	h.Set("Last-Modified", info.ModTime().UTC().Format(http.TimeFormat))
	if kind == assetMedia && (r.Method == "HEAD" || length == 0) {
		h.Set("Content-Length", strconv.FormatInt(length, 10))
		w.WriteHeader(status)
		return
	}
	httpbody.Stream(w, r, status, length, io.NewSectionReader(f, first, length))
}

func iconPNG(f *os.File) []byte {
	var header [8]byte
	if _, e := io.ReadFull(f, header[:]); e != nil || string(header[:4]) != "icns" {
		return nil
	}
	info, e := f.Stat()
	if e != nil {
		return nil
	}
	end := min(int64(binary.BigEndian.Uint32(header[4:])), info.Size())
	var choice, size int64
	var width uint32
	for offset := int64(8); offset+8 <= end; {
		if _, e = f.ReadAt(header[:], offset); e != nil {
			break
		}
		n := int64(binary.BigEndian.Uint32(header[4:]))
		if n < 8 || n > end-offset {
			break
		}
		entry := offset + 8
		offset += n
		var png [24]byte
		if n < 32 {
			continue
		}
		if _, e = f.ReadAt(png[:], entry); e != nil || string(png[:4]) != "\x89PNG" {
			continue
		}
		w, h := imageDimensions(png[:])
		if w == 0 || h == 0 {
			continue
		}
		if width == 0 || width < 96 && w > width || width >= 96 && w >= 96 && w < width {
			choice, size, width = entry, n-8, w
		}
	}
	if width == 0 {
		return nil
	}
	b, e := io.ReadAll(io.NewSectionReader(f, choice, size))
	if e != nil {
		return nil
	}
	return b
}
