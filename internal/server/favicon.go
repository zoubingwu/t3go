package server

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

var faviconCandidates = strings.Fields("favicon.svg favicon.ico favicon.png public/favicon.svg public/favicon.ico public/favicon.png app/favicon.ico app/favicon.png app/icon.svg app/icon.png app/icon.ico src/favicon.ico src/favicon.svg src/app/favicon.ico src/app/icon.svg src/app/icon.png assets/icon.svg assets/icon.png assets/logo.svg assets/logo.png .idea/icon.svg Resources/AppIcon.icns AppIcon.icns")
var iconSources = strings.Fields("index.html public/index.html app/routes/__root.tsx src/routes/__root.tsx app/root.tsx src/root.tsx src/index.html")
var linkTag = regexp.MustCompile(`(?i)<link\b[^<>]*>`)
var tagAttr = regexp.MustCompile(`([^\t\n\f\r "'<>/=]+)(?:[\t\n\f\r ]*=[\t\n\f\r ]*(?:"([^"]*)"|'([^']*)'|([^\t\n\f\r >]+)))?`)
var jsRel = regexp.MustCompile(`(?i)\brel\s*:\s*(?:"([^"]*)"|'([^']*)')`)
var jsHref = regexp.MustCompile(`(?i)\bhref\s*:\s*["']([^"'?#]+)`)
var remoteIcon = regexp.MustCompile(`(?i)^(?:[a-z][a-z0-9+.\-]*:|//)`)

func sourceIconHrefs(source string) []string {
	var hrefs []string
	for _, tag := range linkTag.FindAllString(source, -1) {
		attrs := map[string]string{}
		for _, match := range tagAttr.FindAllStringSubmatch(tag[5:], -1) {
			k := strings.ToLower(match[1])
			if _, ok := attrs[k]; ok {
				continue
			}
			value := match[2] + match[3] + match[4]
			if k == "href" && strings.HasPrefix(match[4], "{") {
				value = ""
			}
			attrs[k] = value
		}
		if slices.Contains(strings.Fields(strings.ToLower(attrs["rel"])), "icon") {
			href := attrs["href"]
			if i := strings.IndexAny(href, "?#"); i >= 0 {
				href = href[:i]
			}
			if href != "" {
				hrefs = append(hrefs, href)
			}
		}
	}
	for run := range strings.SplitSeq(source, "}") {
		var icon bool
		for _, rel := range jsRel.FindAllStringSubmatch(run, -1) {
			if slices.Contains(strings.Fields(strings.ToLower(rel[1]+rel[2])), "icon") {
				icon = true
				break
			}
		}
		if icon {
			if match := jsHref.FindStringSubmatch(run); match != nil {
				hrefs = append(hrefs, match[1])
			}
		}
	}
	return hrefs
}

type faviconEntry struct {
	path          string
	expires, used time.Time
}
type faviconCache struct {
	mu    sync.Mutex
	files map[[2]string]faviconEntry
}

func (c *faviconCache) invalidate(root string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.files {
		if key[0] == root {
			delete(c.files, key)
		}
	}
}

func (s *Server) faviconPath(root, override string) (string, error) {
	c := &s.assets.favicons
	c.mu.Lock()
	defer c.mu.Unlock()
	key := [2]string{root, override}
	now := time.Now()
	if entry, ok := c.files[key]; ok && now.Before(entry.expires) {
		found, err := iconFile(root, entry.path, true)
		if err != nil {
			return "", err
		}
		if entry.path == "" || found != "" {
			entry.used = now
			c.files[key] = entry
			return entry.path, nil
		}
	}
	path, err := s.discoverFavicon(root, override)
	if err != nil {
		return "", err
	}
	if c.files == nil {
		c.files = make(map[[2]string]faviconEntry)
	}
	if len(c.files) >= 512 {
		var first [2]string
		var oldest time.Time
		for k, v := range c.files {
			if oldest.IsZero() || v.used.Before(oldest) {
				first, oldest = k, v.used
			}
		}
		delete(c.files, first)
	}
	ttl := 10 * time.Minute
	if path == "" {
		ttl = time.Minute
	}
	c.files[key] = faviconEntry{path, now.Add(ttl), now}
	return path, nil
}

type faviconLookupError struct{ cause object }

func (e *faviconLookupError) Error() string { return rawString(e.cause, "message") }
func asFaviconCause(err error) object {
	var e *faviconLookupError
	if errors.As(err, &e) {
		return e.cause
	}
	return namedCause("Error", err.Error(), nil)
}
func iconLookupError(root, path, stage, method string, err error) error {
	return &faviconLookupError{namedCause("ProjectFaviconResolutionError", fmt.Sprintf("Failed to resolve project favicon during %s for workspace %s.", stage, root), reviewFileCause(err, method, path))}
}
func iconFile(root, name string, absolute bool) (string, error) {
	if name == "" {
		return "", nil
	}
	path := name
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, name)
		if !inDirectory(root, path) {
			return "", nil
		}
	} else if !absolute {
		return "", nil
	}
	i, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
			return "", nil
		}
		return "", iconLookupError(root, path, "stat-candidate", "stat", err)
	}
	if i.Mode().IsRegular() {
		return filepath.Clean(path), nil
	}
	return "", nil
}

func (s *Server) discoverFavicon(root, override string) (string, error) {
	if p, e := iconFile(root, override, true); p != "" || e != nil {
		return p, e
	}
	if p, e := iconFile(root, rawString(projectFile(root), "iconPath"), false); p != "" || e != nil {
		return p, e
	}
	for _, name := range faviconCandidates {
		if p, e := iconFile(root, name, false); p != "" || e != nil {
			return p, e
		}
	}
	for _, name := range iconSources {
		p, e := iconFile(root, name, false)
		if e != nil {
			return "", e
		}
		if p == "" {
			continue
		}
		f, _, e := s.openFavicon(realOrClean(root), p, false)
		if e != nil {
			if errors.Is(e, os.ErrNotExist) {
				continue
			}
			return "", iconLookupError(root, p, "read-source", "readFile", e)
		}
		b, e := io.ReadAll(io.LimitReader(f, 128<<10))
		f.Close()
		if e != nil {
			return "", iconLookupError(root, p, "read-source", "readFile", e)
		}
		for _, href := range sourceIconHrefs(string(b)) {
			href = strings.TrimSpace(href)
			if remoteIcon.MatchString(href) {
				continue
			}
			href = strings.TrimPrefix(href, "/")
			if dec, e := url.PathUnescape(href); e == nil {
				href = dec
			}
			if strings.ContainsRune(href, 0) {
				continue
			}
			for _, candidate := range []string{filepath.Join("public", href), href} {
				if hit, e := iconFile(root, candidate, false); hit != "" || e != nil {
					return hit, e
				}
			}
		}
	}
	return iconFile(root, "web/favicon.png", false)
}
