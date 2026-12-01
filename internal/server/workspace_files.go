package server

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

const previewBytes = 1 << 20

var scriptTypes = []struct {
	pattern *regexp.Regexp
	mime    string
}{
	{regexp.MustCompile(`\bpython[\d.]*\b`), "text/x-python"}, {regexp.MustCompile(`\b(?:node|nodejs)\b`), "text/javascript"},
	{regexp.MustCompile(`\bruby\b`), "text/x-ruby"}, {regexp.MustCompile(`\b(?:sh|bash|zsh|fish)\b`), "text/x-shellscript"},
}

const utf8BOM = "\ufeff"

func headerMIME(b []byte) string {
	for _, h := range []struct{ magic, mime string }{{"\x89PNG\r\n\x1a\n", "image/png"}, {"\xff\xd8\xff", "image/jpeg"}, {"PK\x03\x04", "application/zip"}, {"PK\x05\x06", "application/zip"}} {
		if bytes.HasPrefix(b, []byte(h.magic)) {
			return h.mime
		}
	}
	if len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP" {
		return "image/webp"
	}
	s := strings.TrimPrefix(string(b), utf8BOM)
	for _, h := range []struct{ magic, mime string }{{"GIF87a", "image/gif"}, {"GIF89a", "image/gif"}, {"%PDF-", "application/pdf"}, {"SQLite format 3\x00", "application/vnd.sqlite3"}} {
		if strings.HasPrefix(s, h.magic) {
			return h.mime
		}
	}
	if strings.HasPrefix(s, "#!") {
		line, _, _ := strings.Cut(s, "\n")
		for _, v := range scriptTypes {
			if v.pattern.MatchString(line) {
				return v.mime
			}
		}
	}
	return ""
}

func (s *Server) metadataFor(path string) object {
	path = expandHome(hostDrivePath(path))
	if networkPath(path) || !filepath.IsAbs(path) {
		return nil
	}
	st, err := os.Stat(path)
	if err != nil || s.internalFile(path) {
		return nil
	}
	if st.IsDir() {
		return object{"kind": "directory"}
	}
	if !st.Mode().IsRegular() {
		return object{"kind": "other"}
	}
	out := object{"kind": "file", "byteLength": st.Size()}
	ext := filepath.Ext(path)
	if (ext == "" || ext == filepath.Base(path)) && st.Size() > 0 {
		f, e := os.OpenFile(path, os.O_RDONLY|nonblockFlag, 0)
		if e == nil {
			defer f.Close()
			if info, e := f.Stat(); e == nil && info.Mode().IsRegular() {
				var b [512]byte
				n, _ := f.Read(b[:])
				if mime := headerMIME(b[:n]); mime != "" {
					out["mimeType"] = mime
				}
			}
		}
	}
	return out
}
func (s *Server) fileMetadata(input object) (object, error) {
	v, ok := input["paths"]
	if !ok {
		return nil, fmt.Errorf("Missing key\n  at [\"paths\"]")
	}
	a, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("Expected array\n  at [\"paths\"]")
	}
	for i, v := range a {
		x, ok := v.(string)
		reason := ""
		switch {
		case !ok:
			reason = "Expected string"
		case strings.Trim(x, jsWhitespace) == "":
			reason = "Expected a non-blank string"
		case jsLength(strings.Trim(x, jsWhitespace)) > 512:
			reason = "Expected a value with a length of at most 512"
		}
		if reason != "" {
			return nil, fmt.Errorf("%s\n  at [\"paths\"][%d]", reason, i)
		}
	}
	if len(a) == 0 {
		return nil, fmt.Errorf("Expected a value with a length of at least 1\n  at [\"paths\"]")
	}
	if len(a) > 64 {
		return nil, fmt.Errorf("Expected a value with a length of at most 64\n  at [\"paths\"]")
	}
	cache := map[string]object{}
	entries := make([]object, len(a))
	for i, v := range a {
		p := strings.Trim(v.(string), jsWhitespace)
		if _, ok := cache[p]; !ok {
			cache[p] = s.metadataFor(p)
		}
		entries[i] = cache[p]
	}
	return object{"entries": entries}, nil
}
func fileInput(p object, write bool) (fileRequest, error) {
	cwd, e := inputString(p, "cwd", true, true, 0)
	if e != nil {
		return fileRequest{}, e
	}
	path, e := inputString(p, "relativePath", false, true, 512)
	return fileRequest{cwd, path, write}, e
}

type projectReadFileResult struct {
	RelativePath string `json:"relativePath"`
	Contents     string `json:"contents"`
	ByteLength   int64  `json:"byteLength"`
	Truncated    bool   `json:"truncated"`
	Exists       *bool  `json:"exists,omitempty"`
}

func (s *Server) readFile(p object) (*projectReadFileResult, error) {
	r, err := fileInput(p, false)
	if err != nil {
		return nil, err
	}
	missing, ok := p["allowMissing"].(bool)
	if !ok && p["allowMissing"] != nil {
		return nil, fmt.Errorf("Expected boolean | null\n  at [\"allowMissing\"]")
	}
	t, err := r.resolve(missing)
	if err != nil {
		return nil, err
	}
	absent := &projectReadFileResult{RelativePath: t.relative, Exists: new(false)}
	if !t.exists {
		return absent, nil
	}
	if s.internalFile(t.path) {
		return nil, r.outside()
	}
	var f *os.File
	if t.root != "" {
		root, e := os.OpenRoot(t.root)
		if e != nil {
			return nil, r.opError("open", "open", t.path, t.path, e)
		}
		defer root.Close()
		rel, _ := filepath.Rel(t.root, t.path)
		f, err = root.OpenFile(rel, os.O_RDONLY|nonblockFlag|nofollowFlag, 0)
	} else {
		f, err = os.OpenFile(t.path, os.O_RDONLY|nonblockFlag|nofollowFlag, 0)
	}
	if err != nil {
		if missing && os.IsNotExist(err) {
			return absent, nil
		}
		return nil, r.opError("open", "open", t.path, t.path, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, r.opError("stat", "fstat", t.path, t.path, err)
	}
	if !st.Mode().IsRegular() {
		return nil, r.fail("path_not_file", namedCause("WorkspacePathNotFileError", fmt.Sprintf("Workspace path '%s' in '%s' is not a file: %s", r.path, r.cwd, t.path), nil), object{"resolvedPath": t.path})
	}
	b, err := io.ReadAll(io.LimitReader(f, min(st.Size(), previewBytes)))
	if err != nil {
		return nil, r.opError("read", "read", t.path, t.path, err)
	}
	truncated := st.Size() > previewBytes
	if truncated {
		start := len(b) - 1
		for start >= 0 && len(b)-start <= utf8.UTFMax && !utf8.RuneStart(b[start]) {
			start--
		}
		if start >= 0 && !utf8.FullRune(b[start:]) {
			b = b[:start]
		}
	}
	if bytes.IndexByte(b, 0) >= 0 || !utf8.Valid(b) {
		return nil, r.fail("binary_file", namedCause("WorkspaceBinaryFileError", fmt.Sprintf("Workspace file '%s' in '%s' is binary and cannot be previewed as text.", r.path, r.cwd), nil), object{"resolvedPath": t.path})
	}
	return &projectReadFileResult{RelativePath: t.relative, Contents: strings.TrimPrefix(string(b), utf8BOM), ByteLength: st.Size(), Truncated: truncated}, nil
}
