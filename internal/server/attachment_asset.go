package server

import (
	_ "embed"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"t3go/internal/httpbody"
)

//go:embed attachment_previews.json
var attachmentPreviewJSON []byte
var previews struct {
	Formats       map[string]string
	Theme, Bridge string
}

func init() {
	if err := json.Unmarshal(attachmentPreviewJSON, &previews); err != nil {
		panic(err)
	}
}

type attachmentClaims struct {
	Version  int    `json:"version"`
	Kind     string `json:"kind"`
	ID       string `json:"attachmentId"`
	Download bool   `json:"download,omitempty"`
	Name     string `json:"fileName,omitempty"`
	MIME     string `json:"mimeType,omitempty"`
	Render   string `json:"renderIntent,omitempty"`
	Expires  int64  `json:"expiresAt"`
}

var mediaTypeToken = regexp.MustCompile(`^[\w!#$&^.+-]+/[\w!#$&^.+-]+$`)
var xmlDocType = regexp.MustCompile(`(?i)(?:/xml(?:$|-)|\+xml$)`)

func formattedDocument(ext string) bool {
	switch ext {
	case "docx", "xlsx", "pptx", "odt", "ods", "odp", "epub", "rtf", "ipynb":
		return true
	}
	return false
}

func plainTextAttachment(ext, mediaType string) bool {
	switch ext {
	case "txt", "md", "markdown", "log", "csv", "tsv", "json", "jsonl", "yaml", "yml", "toml", "ini", "xml", "go", "rs", "py", "js", "jsx", "ts", "tsx", "c", "h", "cpp", "java", "sh", "sql", "css":
		return true
	}
	return strings.HasPrefix(strings.ToLower(mediaType), "text/")
}

func (s *Server) issueAttachment(res object) (object, error) {
	id := rawString(res, "attachmentId")
	path, extension := storedAttachment(s.attachmentDir(), id)
	if path == "" {
		return nil, assetFailure("AssetAttachmentNotFoundError", res, nil)
	}
	c := attachmentClaims{Version: 1, Kind: "attachment", ID: id, Name: rawString(res, "fileName"), Expires: time.Now().Add(time.Hour).UnixMilli()}
	mime := rawString(res, "mimeType")
	main, _, _ := strings.Cut(mime, ";")
	main = strings.TrimSpace(main)
	var preview string
	if res["disposition"] == "inline" && extension != "" && !formattedDocument(extension) {
		preview = previews.Formats[extension]
		if preview == "" && plainTextAttachment(extension, main) {
			preview = "text/plain"
		}
	}
	switch {
	case preview != "":
		c.MIME = preview
	case strings.HasPrefix(strings.ToLower(main), "video/") && mediaTypeToken.MatchString(main):
		c.MIME = main
	case extension != "":
		c.Download = true
		c.MIME = mime
	}
	if res["renderIntent"] == "mcp-app" && preview == "text/html" {
		c.Render = "mcp-app"
	}
	if c.MIME == "text/html" {
		const bucket = int64(30 * time.Minute / time.Millisecond)
		c.Expires = (c.Expires + bucket - 1) / bucket * bucket
	}
	name := c.Name
	if name == "" {
		name = filepath.Base(path)
	}
	out, err := s.signAsset(res, c, name, c.Expires)
	if err == nil && extension == "" {
		if f, err := s.openAttachment(path); err == nil {
			defer f.Close()
			if b, e := io.ReadAll(io.LimitReader(f, 256<<10)); e == nil {
				if w, h := imageDimensions(b); w > 0 && h > 0 {
					out["imageDimensions"] = object{"width": w, "height": h}
				}
			}
		}
	}
	return out, err
}

func (s *Server) openAttachment(path string) (*os.File, error) {
	// On filesystems without hard links the exclusive-copy fallback publishes under this lock.
	base := filepath.Base(path)
	lock := s.assets.uploads.lockFor(strings.TrimSuffix(base, filepath.Ext(base)))
	lock.Lock()
	defer lock.Unlock()
	return s.openAttachmentFile(path)
}
func (s *Server) openAttachmentFile(path string) (*os.File, error) {
	root, e := os.OpenRoot(s.attachmentDir())
	if e != nil {
		return nil, e
	}
	defer root.Close()
	f, e := root.OpenFile(filepath.Base(path), os.O_RDONLY|nonblockFlag, 0)
	if e != nil {
		return nil, e
	}
	if i, e := f.Stat(); e != nil || !i.Mode().IsRegular() {
		f.Close()
		return nil, os.ErrNotExist
	}
	return f, nil
}

func downloadDisposition(name string) string {
	if name == "" {
		return "attachment"
	}
	safe := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '"' || r == '\\' {
			return '_'
		}
		return r
	}, name)
	var plain strings.Builder
	for _, r := range safe {
		if r > 127 {
			plain.WriteByte('_')
			if r > 0xffff {
				plain.WriteByte('_')
			}
		} else {
			plain.WriteRune(r)
		}
	}
	value := "attachment; filename=\"" + plain.String() + "\""
	if plain.String() != safe {
		ext := strings.NewReplacer("'", "%27", "(", "%28", ")", "%29", "*", "%2A").Replace(launchIDPart(safe))
		value += "; filename*=UTF-8''" + ext
	}
	return value
}

var themePrefix = regexp.MustCompile("(?i)^[" + jsWhitespace + "]*<!doctype[^>]*>[" + jsWhitespace + "]*(?:<meta[" + jsWhitespace + "]+http-equiv=\"Content-Security-Policy\"[^>]*>)?")
var bridgePrefix = regexp.MustCompile("(?i)^(?:[" + jsWhitespace + "]*<!doctype[^>]*>[" + jsWhitespace + "]*)?(?:<meta http-equiv=\"Content-Security-Policy\" content=\"[^\"]*\">)?")

func serveMCPAttachment(w http.ResponseWriter, r *http.Request, f *os.File) {
	const limit = 5<<20 + 128<<10
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		uploadReply(w, 500, "Internal Server Error")
		return
	}
	if len(b) > limit {
		for _, k := range []string{"Content-Security-Policy", "Cache-Control", "X-Content-Type-Options"} {
			w.Header().Del(k)
		}
		uploadReply(w, 413, "MCP app is too large to preview.")
		return
	}
	html := strings.TrimPrefix(string([]rune(string(b))), "\ufeff")
	if pre := themePrefix.FindString(html); pre != "" {
		html = pre + previews.Theme + html[len(pre):]
	} else {
		html = "<!doctype html>" + previews.Theme + html
	}
	pre := bridgePrefix.FindString(html)
	html = pre + previews.Bridge + html[len(pre):]
	w.Header().Set("Content-Length", strconv.Itoa(len(html)))
	if r.Method != "HEAD" {
		httpbody.Bytes(w, 200, []byte(html))
	}
}

func (s *Server) serveAttachment(w http.ResponseWriter, r *http.Request, payload []byte) {
	var c attachmentClaims
	if json.Unmarshal(payload, &c) != nil {
		assetMissing(w, r)
		return
	}
	path, _ := storedAttachment(s.attachmentDir(), c.ID)
	if path == "" {
		assetMissing(w, r)
		return
	}
	f, e := s.openAttachment(path)
	if e != nil {
		assetMissing(w, r)
		return
	}
	defer f.Close()
	mime, _, _ := strings.Cut(c.MIME, ";")
	mime = strings.ToLower(strings.TrimSpace(mime))
	h := w.Header()
	if c.Download {
		mime = c.MIME
		if !mediaTypeToken.MatchString(mime) || strings.EqualFold(mime, "text/html") || xmlDocType.MatchString(mime) {
			mime = "application/octet-stream"
		}
		h.Set("Content-Disposition", downloadDisposition(c.Name))
		h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	} else {
		if !mediaTypeToken.MatchString(mime) {
			mime = previews.Formats[strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")]
		}
		if mime == "" {
			mime = "application/octet-stream"
		}
		if mime == "text/plain" {
			mime = "text/plain; charset=utf-8"
		} else if mime == "text/html" {
			mime = "text/html; charset=utf-8"
			h.Set("Content-Security-Policy", "sandbox allow-scripts allow-forms allow-popups allow-downloads")
		} else if xmlDocType.MatchString(mime) {
			h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
		}
	}
	if c.Render == "mcp-app" && !c.Download && mime == "text/html; charset=utf-8" {
		assetHeaders(w, mime)
		serveMCPAttachment(w, r, f)
		return
	}
	if t := strings.ToLower(c.MIME); strings.HasPrefix(t, "audio/") || strings.HasPrefix(t, "video/") {
		h.Set("Cache-Control", "private, no-store")
	}
	serveAssetFile(w, r, f, mime, assetAttachment)
}
