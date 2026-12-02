package server

import (
	"bytes"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
	"github.com/yuin/goldmark"
	goldhtml "github.com/yuin/goldmark/renderer/html"
	"golang.org/x/net/html"
)

type guestReplyImages struct {
	mu     sync.Mutex
	order  []string
	shares map[string]*guestImageShare
}
type guestImageShare struct {
	streams int
	replies map[string]func() map[string]bool
}

func (g *guestReplyImages) record(share string) *guestImageShare {
	if current := g.shares[share]; current != nil {
		return current
	}
	if g.shares == nil {
		g.shares = map[string]*guestImageShare{}
	}
	g.order = append(g.order, share)
	current := &guestImageShare{replies: map[string]func() map[string]bool{}}
	g.shares[share] = current
	for i := 0; i < len(g.order) && len(g.order) > 64; {
		id := g.order[i]
		if id != share && g.shares[id].streams == 0 {
			delete(g.shares, id)
			g.order = slices.Delete(g.order, i, i+1)
		} else {
			i++
		}
	}
	return current
}

func (g *guestReplyImages) open(share string) func() {
	g.mu.Lock()
	record := g.record(share)
	record.streams++
	g.mu.Unlock()
	return func() { g.mu.Lock(); record.streams--; g.mu.Unlock() }
}

func (g *guestReplyImages) remember(share string, item object) {
	if item["type"] != "assistant_message" {
		return
	}
	key := rawString(item, "threadId") + "\x00" + rawString(item, "id")
	source := rawString(item, "text")
	g.mu.Lock()
	defer g.mu.Unlock()
	if strings.Contains(source, "![") || strings.Contains(strings.ToLower(source), "<img") {
		g.record(share).replies[key] = sync.OnceValue(func() map[string]bool { return guestImagePaths(source) })
	} else if current := g.shares[share]; current != nil {
		delete(current.replies, key)
	}
}

func (g *guestReplyImages) shows(share, path string) bool {
	g.mu.Lock()
	record := g.shares[share]
	if record == nil {
		g.mu.Unlock()
		return false
	}
	replies := slices.Collect(maps.Values(record.replies))
	g.mu.Unlock()
	for _, paths := range replies {
		if paths()[path] {
			return true
		}
	}
	return false
}

var guestMarkdown = goldmark.New(goldmark.WithRendererOptions(goldhtml.WithUnsafe()))
var guestColorMedia = regexp.MustCompile(`(?i)^\(\s*prefers-color-scheme\s*:\s*(dark|light)\s*\)$`)

func guestImagePath(src string) string {
	src = strings.TrimSpace(src)
	if strings.HasPrefix(src, "file:") {
		u, err := weburl.Parse(src)
		if err != nil || u.Hostname() != "" && !strings.EqualFold(u.Hostname(), "localhost") {
			return ""
		}
		src = u.Pathname()
	} else {
		src, _, _ = strings.Cut(src, "#")
		src, _, _ = strings.Cut(src, "?")
	}
	if decoded, err := url.PathUnescape(src); err == nil && utf8.ValidString(decoded) {
		src = decoded
	}
	if len(src) > 3 && src[0] == '/' && src[2] == ':' && src[3] == '/' {
		src = src[1:]
	}
	if !filepath.IsAbs(src) || len(src) >= 2 && strings.ContainsAny(src[:1], "/\\") && strings.ContainsAny(src[1:2], "/\\") {
		return ""
	}
	return src
}

func firstPictureImage(p *html.Node) *html.Node {
	for child := p.FirstChild; child != nil; child = child.NextSibling {
		if child.Type == html.ElementNode && child.Data == "img" {
			return child
		}
	}
	return nil
}

func guestImagePaths(markdown string) map[string]bool {
	paths := map[string]bool{}
	var doc bytes.Buffer
	if guestMarkdown.Convert([]byte(markdown), &doc) != nil {
		return paths
	}
	root, err := html.Parse(&doc)
	if err != nil {
		return paths
	}
	attr := func(n *html.Node, k string) string {
		for _, a := range n.Attr {
			if a.Key == k {
				return a.Val
			}
		}
		return ""
	}
	for n := range root.Descendants() {
		if n.Type != html.ElementNode || n.Data != "img" || n.Namespace != "" {
			continue
		}
		hidden := false
		for p := n.Parent; p != nil; p = p.Parent {
			if p.Data == "template" || p.Data == "script" || p.Data == "noscript" || p.Namespace != "" {
				hidden = true
				break
			}
		}
		if hidden {
			continue
		}
		variants := map[string]string{"src": attr(n, "src"), "dark": attr(n, "data-dark-src"), "light": attr(n, "data-light-src")}
		if local := attr(n, "data-local-src"); local != "" {
			variants["src"] = strings.ReplaceAll(local, "\\", "/")
		}
		if p := n.Parent; p != nil && p.Data == "picture" && firstPictureImage(p) == n {
			for child := p.FirstChild; child != nil; child = child.NextSibling {
				if child.Type != html.ElementNode {
					continue
				}
				if child.Data != "source" {
					continue
				}
				m := guestColorMedia.FindStringSubmatch(attr(child, "media"))
				fields := strings.Fields(attr(child, "srcset"))
				if len(m) > 0 && len(fields) > 0 && variants[strings.ToLower(m[1])] == "" {
					variants[strings.ToLower(m[1])] = strings.TrimRight(fields[0], ",")
				}
			}
		}
		for _, source := range variants {
			if path := guestImagePath(source); path != "" {
				paths[path] = true
			}
		}
	}
	return paths
}

func (s *Server) guestMedia(w http.ResponseWriter, r *http.Request, claims guestClaims, path string) {
	mime := iconMIME[strings.ToLower(filepath.Ext(path))]
	if !nativeImageMIME(mime) || !s.guestImages.shows(claims.Share, path) {
		guestError(w, "unavailable")
		return
	}
	file, err := os.Open(path)
	if err != nil {
		guestError(w, "unavailable")
		return
	}
	defer file.Close()
	var header [12]byte
	n, _ := file.ReadAt(header[:], 0)
	if !guestImageSignature(mime, header[:n]) {
		guestError(w, "unavailable")
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Content-Type", mime)
	serveGuestFile(w, r, file)
}
