package server

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

type workspacePattern struct {
	re                 *regexp.Regexp
	base               string
	include, directory bool
}

// The ignore format operates on bytes, even for "?" and bracket expressions.
func byteString(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		b.WriteRune(rune(s[i]))
	}
	return b.String()
}
func ignorePattern(line, base string) (workspacePattern, bool) {
	p := workspacePattern{base: base}
	line = strings.TrimSuffix(line, "\r")
	for strings.HasSuffix(line, " ") {
		n := 0
		for i := len(line) - 2; i >= 0 && line[i] == '\\'; i-- {
			n++
		}
		if n%2 == 1 {
			break
		}
		line = line[:len(line)-1]
	}
	if line == "" || line[0] == '#' {
		return p, false
	}
	if line[0] == '!' {
		p.include = true
		line = line[1:]
	}
	if strings.HasSuffix(line, "/") {
		p.directory = true
		line = line[:len(line)-1]
	}
	if line == "" {
		return p, false
	}
	p.re = compileWorkspaceGlob(line, !strings.Contains(line, "/"), false)
	return p, p.re != nil
}

func compileWorkspaceGlob(line string, basename, alternatives bool) *regexp.Regexp {
	var pattern strings.Builder
	pattern.WriteString("(?s)^")
	if basename {
		pattern.WriteString("(?:.*/)?")
	}
	line = strings.TrimPrefix(line, "/")
	depth := 0
	for i := 0; i < len(line); i++ {
		switch c := line[i]; c {
		case '{':
			if alternatives {
				pattern.WriteString("(?:")
				depth++
			} else {
				pattern.WriteString(`\{`)
			}
		case '}':
			if depth > 0 {
				depth--
				pattern.WriteByte(')')
			} else {
				pattern.WriteString(`\}`)
			}
		case ',':
			if depth > 0 {
				pattern.WriteByte('|')
			} else {
				pattern.WriteByte(',')
			}
		case '*':
			if i+1 < len(line) && line[i+1] == '*' && (i == 0 || line[i-1] == '/') {
				if i+2 == len(line) {
					pattern.WriteString(".*")
					i++
					continue
				}
				if line[i+2] == '/' {
					pattern.WriteString("(?:.*/)?")
					i += 2
					continue
				}
			}
			pattern.WriteString("[^/]*")
		case '?':
			pattern.WriteString("[^/]")
		case '[':
			j := i + 1
			if j < len(line) && (line[j] == '!' || line[j] == '^') {
				j++
			}
			if j < len(line) {
				j++
			}
			for j < len(line) && line[j] != ']' {
				if line[j] == '\\' && j+1 < len(line) {
					j++
				}
				j++
			}
			if j >= len(line) {
				pattern.WriteString(`\[`)
				continue
			}
			group := byteString(line[i+1 : j])
			if strings.HasPrefix(group, "!") {
				group = "^" + group[1:]
			}
			pattern.WriteString("[" + group + "]")
			i = j
		case '\\':
			if i+1 < len(line) {
				i++
				c = line[i]
			}
			pattern.WriteString(regexp.QuoteMeta(string(rune(c))))
		default:
			pattern.WriteString(regexp.QuoteMeta(string(rune(c))))
		}
	}
	pattern.WriteByte('$')
	re, _ := regexp.Compile(pattern.String())
	return re
}

func appendIgnoreRules(rules []workspacePattern, dir, base, name string) []workspacePattern {
	p := filepath.Join(dir, name)
	info, e := os.Lstat(p)
	if e != nil || !info.Mode().IsRegular() {
		return rules
	}
	data, e := os.ReadFile(p)
	if e != nil {
		return rules
	}
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := ignorePattern(line, base); ok {
			rules = append(rules, v)
		}
	}
	return rules
}
func ignoreDecision(rules []workspacePattern, path string, directory bool) (bool, bool) {
	for _, rule := range slices.Backward(rules) {
		if rule.directory && !directory {
			continue
		}
		relative := path
		if rule.base != "" {
			var ok bool
			relative, ok = strings.CutPrefix(path, rule.base+"/")
			if !ok {
				continue
			}
		}
		if rule.re.MatchString(byteString(relative)) {
			return !rule.include, true
		}
	}
	return false, false
}

type workspaceEntry struct {
	path, kind string
	link       bool
}

func (x workspaceEntry) record() object { return object{"path": x.path, "kind": x.kind} }

type workspaceWalk struct {
	root       string
	gitIgnored map[string]bool
	entries    []workspaceEntry
}

func (w *workspaceWalk) scan(rel string, gitRules, ignoreRules []workspacePattern) (bool, error) {
	dir := filepath.Join(w.root, rel)
	children, e := os.ReadDir(dir)
	if e != nil {
		return false, e
	}
	gitRules = appendIgnoreRules(gitRules, dir, rel, ".gitignore")
	ignoreRules = appendIgnoreRules(ignoreRules, dir, rel, ".ignore")
	visible := false
	for _, d := range children {
		if d.Name() == ".git" {
			continue
		}
		p := filepath.ToSlash(filepath.Join(rel, d.Name()))
		ignore, matched := ignoreDecision(ignoreRules, p, d.IsDir())
		if !matched {
			ignore, _ = ignoreDecision(gitRules, p, d.IsDir())
			ignore = ignore || w.gitIgnored[p]
		}
		if ignore {
			continue
		}
		v := workspaceEntry{path: p}
		switch {
		case d.IsDir():
			kept, err := w.scan(p, gitRules, ignoreRules)
			if err != nil || !kept {
				continue
			}
			v.kind = "directory"
		case d.Type().IsRegular():
			v.kind = "file"
		case d.Type()&os.ModeSymlink != 0:
			v.link = true
			v.kind = linkEntryKind(filepath.Join(w.root, p), w.root, []string{dir})
			if v.kind == "" {
				continue
			}
		default:
			continue
		}
		visible = true
		w.entries = append(w.entries, v)
	}
	return visible || len(children) == 0, nil
}
func (r entriesInput) index() ([]workspaceEntry, error) {
	root, err := filepath.EvalSymlinks(r.root)
	if err != nil {
		return nil, r.directoryError("", r.root, fileCause(err, "realpath", r.root))
	}
	home, _ := os.UserHomeDir()
	if filepath.Dir(root) == root || home != "" && root == realOrClean(home) {
		const detail = "Failed to init file picker: Can not run certain FFF features in a file system root or home directories. Consider smaller per-project directories."
		return nil, r.fail("search_index_create_failed", namedCause("WorkspaceSearchIndexCreateFailed", "Failed to create the workspace search index for '"+r.root+"'.", nil), detail)
	}
	ignored := map[string]bool{}
	out, code, _ := workspaceGit(r.root, "", 16<<20, "ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z")
	if code == 0 {
		for _, p := range strings.Split(out, "\x00") {
			ignored[strings.TrimSuffix(p, "/")] = true
		}
	}
	w := workspaceWalk{root: root, gitIgnored: ignored}
	_, err = w.scan("", nil, nil)
	if err != nil {
		return nil, r.directoryError("", r.root, fileCause(err, "scandir", r.root))
	}
	return w.entries, nil
}

func (r entriesInput) listIndex() (object, error) {
	entries, err := r.index()
	if err != nil {
		return nil, err
	}
	out := make([]object, len(entries))
	for i, v := range entries {
		out[i] = v.record()
	}
	sortedEntries(out, "path")
	return object{"entries": out[:min(len(out), 25000)], "truncated": len(out) > 25000}, nil
}

func previewImage(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".avif", ".bmp", ".gif", ".ico", ".heic", ".heif", ".jpeg", ".jpg", ".png", ".svg", ".tif", ".tiff", ".webp", ".icns":
		return true
	}
	return false
}
func wordChar(ch rune) bool {
	return ch == '_' || unicode.IsLetter(ch) || unicode.IsMark(ch) || unicode.IsNumber(ch)
}
func wordRange(line string, lo, hi int) bool {
	before, _ := utf8.DecodeLastRuneInString(line[:lo])
	first, _ := utf8.DecodeRuneInString(line[lo:])
	last, _ := utf8.DecodeLastRuneInString(line[:hi])
	after, _ := utf8.DecodeRuneInString(line[hi:])
	return (!wordChar(before) || !wordChar(first)) && (!wordChar(last) || !wordChar(after))
}
func (r entriesInput) contentMatches(s *Server, input object) (object, error) {
	entries, e := r.index()
	if e != nil {
		return nil, e
	}
	raw := r.query
	if input["useRegex"] != true {
		raw = regexp.QuoteMeta(raw)
	}
	compile := func(expr string) (*regexp.Regexp, error) {
		if input["caseSensitive"] != true {
			expr = "(?i:" + expr + ")"
		}
		return regexp.Compile(expr)
	}
	re, e := compile(raw)
	out := object{}
	if e != nil {
		out["regexFallbackError"] = e.Error()
		re, _ = compile(regexp.QuoteMeta(r.query))
	}
	// Indexed text files are traversed in directory order. Links have no independent contents.
	slices.SortStableFunc(entries, func(a, b workspaceEntry) int {
		if n := strings.Count(a.path, "/") - strings.Count(b.path, "/"); n != 0 {
			return n
		}
		return strings.Compare(a.path, b.path)
	})
	matches := []object{}
	whole := input["wholeWord"] == true
	for _, entry := range entries {
		if entry.link || entry.kind != "file" || binaryExtension(entry.path) {
			continue
		}
		file := filepath.Join(r.root, entry.path)
		if s.internalFile(file) {
			continue
		}
		e = scanContentFile(file, func(line string, number int) bool {
			ranges := []object{}
			// At most 513 nonoverlapping matches can start within the visible 512 bytes.
			indices := re.FindAllStringIndex(line, 513)
			if len(indices) == 0 {
				return false
			}
			end := min(512, len(line))
			for end > 0 && end < len(line) && !utf8.RuneStart(line[end]) {
				end--
			}
			preview := line[:end]
			for _, m := range indices {
				if m[1] > len(preview) || m[0] == m[1] || (whole && !wordRange(preview, m[0], m[1])) {
					continue
				}
				ranges = append(ranges, object{"start": jsLength(line[:m[0]]), "end": jsLength(line[:m[1]])})
			}
			if whole && len(ranges) == 0 {
				return false
			}
			matches = append(matches, object{"path": entry.path, "lineNumber": number, "lineContent": preview, "matchRanges": ranges})
			return true
		}, func() bool { return len(matches) > r.limit })
		if e != nil || len(matches) > r.limit {
			if len(matches) > r.limit {
				break
			}
			continue
		}
	}
	out["matches"] = matches[:min(len(matches), r.limit)]
	out["truncated"] = len(matches) > r.limit
	return out, nil
}

func scanContentFile(path string, visit func(string, int) bool, stop func() bool) error {
	f, e := os.OpenFile(path, os.O_RDONLY|nonblockFlag|nofollowFlag, 0)
	if e != nil {
		return e
	}
	defer f.Close()
	info, e := f.Stat()
	if e != nil || !info.Mode().IsRegular() {
		return e
	}
	// Only regular files reach the reader; a concurrent replacement by a FIFO cannot stall search.
	if info.Size() > 10<<20 {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, (10<<20)+1))
	if err != nil {
		return err
	}
	if len(data) > 10<<20 || bytes.IndexByte(data, 0) >= 0 {
		return nil
	}
	count := 0
	for n := 1; !stop() && count < 100; n++ {
		if len(data) == 0 {
			break
		}
		line, tail, _ := bytes.Cut(data, []byte{'\n'})
		data = tail
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if visit(string(line), n) {
			count++
		}
	}
	return nil
}

func binaryExtension(path string) bool {
	switch strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".") {
	case "png", "jpg", "jpeg", "gif", "bmp", "ico", "webp", "tiff", "tif", "avif", "heic", "heif", "jxl", "jp2", "j2k", "psd", "icns", "cur", "cr2", "nef", "dng", "tga", "rgbe", "hdr", "exr", "dds", "ktx", "ktx2", "pvr", "astc", "ai", "webarchive", "mhtml", "mp4", "avi", "mov", "wmv", "mkv", "mp3", "wav", "flac", "ogg", "m4a", "aac", "webm", "flv", "mpg", "mpeg", "wma", "opus", "pcm", "reapeaks", "zip", "tar", "gz", "bz2", "xz", "7z", "rar", "zst", "lz4", "lzma", "cab", "cpio", "jsonlz4", "deb", "rpm", "apk", "dmg", "msi", "iso", "nupkg", "whl", "egg", "appimage", "flatpak", "crx", "pak", "exe", "dll", "so", "dylib", "o", "a", "lib", "bin", "elf", "pdf", "doc", "docx", "xls", "xlsx", "ppt", "pptx", "db", "sqlite", "sqlite3", "mdb", "sqlite-wal", "sqlite-shm", "sqlite3-wal", "sqlite3-shm", "db-wal", "db-shm", "ldb", "ttf", "otf", "woff", "woff2", "eot", "class", "pyc", "pyo", "wasm", "dex", "jar", "war", "cmi", "cmt", "cmti", "cmx", "nib", "swiftdeps", "swiftdeps~", "swiftdoc", "swiftmodule", "swiftsourceinfo", "npy", "npz", "h5", "hdf5", "pt", "onnx", "safetensors", "tfrecord", "tflite", "gguf", "ggml", "joblib", "glb", "blend", "blp", "dia", "bcmap", "pb", "parquet", "arrow", "suo":
		return true
	}
	return false
}
