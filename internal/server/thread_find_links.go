package server

import (
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/text/unicode/norm"
)

var findFilePos = regexp.MustCompile(`:(\d+)(?::(\d+)|-(\d+))?$`)
var findFileHash = regexp.MustCompile(`(?i)^#L(\d+)(?:C(\d+)|-L?(\d+))?$`)
var findDrive = regexp.MustCompile(`^[a-zA-Z]:/`)
var findScheme = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*:`)
var findOmittedPath = regexp.MustCompile(`(?:^|/)(?:\.{3,}|…)(?:/|$)`)
var findSimplePath = regexp.MustCompile(`^[\p{L}\p{M}\p{N}._$+@()\[\]/ -]+$`)
var findSpecialRoot = regexp.MustCompile(`^/(?:Users|home|tmp|var|etc|opt|mnt|Volumes|private|root|usr|bin|sbin|lib|lib64|srv|dev|proc|sys|run|boot|media|workspace|workspaces)/`)
var findHome = regexp.MustCompile(`(?i)^(?:/(?:home|Users)/[^/]+|[a-z]:/Users/[^/]+)`)
var findMedia = regexp.MustCompile(`(?i)\.(?:avif|bmp|gif|ico|heic|heif|jpe?g|png|svg|tiff?|webp|mp4|webm|mov|m4v|avi|mkv|mp3|wav|ogg|oga|flac|aac|m4a|opus|aiff|weba)$`)

const findNames = " Makefile makefile GNUmakefile Dockerfile Containerfile Justfile justfile Rakefile Gemfile Procfile Brewfile Caddyfile Vagrantfile Jenkinsfile Podfile Fastfile BUILD WORKSPACE LICENSE LICENCE COPYING NOTICE AUTHORS CONTRIBUTORS CHANGELOG README CODEOWNERS "

type findFile struct{ target, source, position string }

func parseFindFile(href, tag, cwd string) (f findFile) {
	href = strings.Trim(href, jsWhitespace)
	if href == "" || strings.HasPrefix(href, "#") || strings.HasPrefix(href, "//") {
		return
	}
	bare, hash, _ := strings.Cut(href, "#")
	bare, _, _ = strings.Cut(bare, "?")
	sandbox := strings.HasPrefix(strings.ToLower(bare), "sandbox:/")
	if sandbox {
		bare = bare[8:]
	} else if strings.HasPrefix(strings.ToLower(bare), "file:") {
		u, e := url.Parse(bare)
		if e != nil {
			return
		}
		bare = u.EscapedPath()
		if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
			bare = "//" + u.Host + bare
		}
	}
	if s, e := url.PathUnescape(bare); e == nil {
		bare = s
	}
	bare = strings.ReplaceAll(bare, "\\", "/")
	if strings.HasPrefix(bare, "/") && findDrive.MatchString(bare[1:]) {
		bare = bare[1:]
	}
	m := findFilePos.FindStringSubmatch(bare)
	if m != nil {
		bare = strings.TrimSuffix(bare, m[0])
	} else {
		m = findFileHash.FindStringSubmatch("#" + hash)
	}
	if bare == "" || findOmittedPath.MatchString(bare) || findScheme.MatchString(bare) && !findDrive.MatchString(bare) {
		return
	}
	base := path.Base(bare)
	name := strings.Contains(findNames, " "+base+" ")
	ext := path.Ext(base)
	abs := strings.HasPrefix(bare, "/") || findDrive.MatchString(bare)
	prefix := strings.HasPrefix(bare, "./") || strings.HasPrefix(bare, "../") || strings.HasPrefix(bare, "~/")
	if strings.HasPrefix(bare, "//") && !strings.HasPrefix(strings.ToLower(bare)+"/", strings.ToLower(strings.TrimSuffix(strings.ReplaceAll(cwd, "\\", "/"), "/"))+"/") {
		return
	}
	if !sandbox && !name && !prefix && !findDrive.MatchString(bare) {
		if abs {
			if !findSpecialRoot.MatchString(bare) && m == nil && ext == "" {
				return
			}
		} else if !findSimplePath.MatchString(bare) || (!strings.Contains(bare, "/") && (ext == "" || strings.Contains(bare, "@"))) {
			return
		}
	}
	if tag == "code" {
		if strings.ContainsAny(href, "<>`") || strings.ContainsAny(bare, " \t\n") && !abs || !strings.Contains(bare, "/") && m == nil {
			return
		}
		if !abs && !prefix && (strings.HasSuffix(bare, "/") || ext == "" && !name && strings.Contains(bare, "/")) {
			return
		}
	}
	if tag == "img" && findMedia.MatchString(bare) {
		return
	}
	target := bare
	if !abs {
		if cwd == "" {
			return
		}
		if strings.HasPrefix(bare, "~/") {
			if home := findHome.FindString(strings.ReplaceAll(cwd, "\\", "/")); home != "" {
				target = home + bare[1:]
			}
		} else {
			target = strings.TrimRight(strings.ReplaceAll(cwd, "\\", "/"), "/") + "/" + strings.TrimPrefix(bare, "./")
		}
	}
	f = findFile{target: target, source: bare}
	if m != nil {
		line, _ := strconv.Atoi(m[1])
		col, _ := strconv.Atoi(m[2])
		end, _ := strconv.Atoi(m[3])
		if line > 0 {
			f.position = "L" + strconv.Itoa(line)
			if end > line {
				f.position += "–" + strconv.Itoa(end)
			} else if col > 0 {
				f.position += ":C" + strconv.Itoa(col)
			}
		}
	}
	return
}

var findProsePath = regexp.MustCompile("(^|[" + jsWhitespace + "(\\[\\\"'])(/[^" + jsWhitespace + "<>\"'`]+)")
var findFileExtension = regexp.MustCompile(`\.[a-zA-Z0-9_-]+$`)

func (r *findTextRenderer) proseText(n *html.Node, s string) {
	if !strings.Contains(s, "/") {
		r.text.WriteString(s)
		return
	}
	for ancestor := n.Parent; ancestor != nil; ancestor = ancestor.Parent {
		if ancestor.Data == "a" || ancestor.Data == "code" || ancestor.Data == "pre" {
			r.text.WriteString(s)
			return
		}
	}
	last := 0
	for _, m := range findProsePath.FindAllStringSubmatchIndex(s, -1) {
		start, end := m[4], m[5]
		source := s[start:end]
		paren := strings.Count(source, "(") - strings.Count(source, ")")
		bracket := strings.Count(source, "[") - strings.Count(source, "]")
		for end > start {
			ch := s[end-1]
			if ch == ')' && paren < 0 {
				paren++
			} else if ch == ']' && bracket < 0 {
				bracket++
			} else if !strings.ContainsRune(".,;!?:", rune(ch)) {
				break
			}
			end--
		}
		href := s[start:end]
		if strings.HasSuffix(href, "/") && strings.HasPrefix(s[end:], "...") {
			continue
		}
		withPosition := findFilePos.MatchString(href)
		if !findSpecialRoot.MatchString(href) && !withPosition {
			continue
		}
		if !withPosition && !findFileExtension.MatchString(href) && !strings.Contains(findNames, " "+path.Base(href)+" ") {
			continue
		}
		if parseFindFile(href, "a", r.cwd).target == "" {
			continue
		}
		r.text.WriteString(s[last:start])
		r.fileText(href, "a", href)
		last = end
	}
	r.text.WriteString(s[last:])
}

func (r *findTextRenderer) collectFileLabels(root *html.Node) {
	groups := map[string]map[string]bool{}
	for n := range root.Descendants() {
		if n.Type != html.ElementNode {
			continue
		}
		var href string
		switch n.Data {
		case "a":
			href = findAttr(n, "href")
		case "code":
			if n.Parent.Data == "pre" {
				continue
			}
			href = findNodeText(n)
		default:
			continue
		}
		f := parseFindFile(href, n.Data, r.cwd)
		if f.target == "" {
			continue
		}
		base := path.Base(f.target)
		if groups[base] == nil {
			groups[base] = map[string]bool{}
		}
		groups[base][f.target] = true
	}
	r.labels = map[string]string{}
	for _, paths := range groups {
		if len(paths) < 2 {
			continue
		}
		counts := map[string]int{}
		for p := range paths {
			parts := strings.FieldsFunc(path.Dir(p), func(r rune) bool { return r == '/' })
			for i := range parts {
				counts[strings.Join(parts[i:], "/")]++
			}
		}
		for p := range paths {
			parts := strings.FieldsFunc(path.Dir(p), func(r rune) bool { return r == '/' })
			for i := len(parts) - 1; i >= 0; i-- {
				suffix := strings.Join(parts[i:], "/")
				if i == 0 || counts[suffix] == 1 && len(parts)-i >= 2 {
					r.labels[p] = suffix
					break
				}
			}
		}
	}
}
func (r *findTextRenderer) fileText(href, tag, label string) bool {
	f := parseFindFile(href, tag, r.cwd)
	if f.target == "" {
		return false
	}
	if tag == "a" {
		clean := strings.TrimPrefix(strings.TrimSpace(strings.ReplaceAll(label, "\\", "/")), "./")
		source := strings.TrimSuffix(f.source, "/")
		if clean != "" && label != href && clean != source && !strings.HasSuffix(source, "/"+clean) {
			r.text.WriteString(label)
			return true
		}
	}
	parts := []string{path.Base(f.target)}
	if suffix := r.labels[f.target]; suffix != "" {
		parts = append(parts, suffix)
	}
	if f.position != "" {
		parts = append(parts, f.position)
	}
	r.text.WriteString(norm.NFC.String(strings.Join(parts, " · ")))
	return true
}
