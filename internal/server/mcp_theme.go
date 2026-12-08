package server

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

//go:embed mcp_theme_tools.json
var mcpThemeSchemas []byte

//go:embed mcp_theme_guide.txt
var mcpThemeGuide string

var selectableThemeIDs = slices.Concat([]string{"t3-code"}, builtInThemeIDs)

const themeNotPublished = "could not be published. The themes directory may be full or not writable."

func themeRefused(id, problem string, known []string) object {
	msg := "Theme \"" + id + "\" " + problem
	if known != nil {
		msg += " Available: " + strings.Join(known, ", ") + "."
	}
	return mcpToolFailure("invalid_request", msg)
}

func publishedThemeIDs(themes []object) []string {
	names := make([]string, len(themes))
	for i, t := range themes {
		names[i] = rawString(t, "id")
	}
	return names
}

func orderedThemeFile(file object, raw []byte) object {
	// The role records retain the author's insertion order in the MCP text and exported file.
	orderColors := func(colors object, source []byte) json.RawMessage {
		keys := make([]string, 0, len(colors))
		remaining := maps.Clone(colors)
		for _, field := range policyFields(source) {
			if _, ok := remaining[field.name]; ok && themeRole.MatchString(field.name) {
				keys = append(keys, field.name)
				delete(remaining, field.name)
			}
		}
		keys = append(keys, slices.Sorted(maps.Keys(remaining))...)
		return json.RawMessage(orderedIdentityJSON(colors, keys...))
	}
	out := maps.Clone(file)
	if colors := asObject(file["colors"]); colors != nil {
		out["colors"] = orderColors(colors, rawObjectField(raw, "colors"))
	}
	if variants := asObject(file["variants"]); variants != nil {
		modes := maps.Clone(variants)
		source := rawObjectField(raw, "variants")
		for key, v := range modes {
			modes[key] = orderColors(asObject(v), rawObjectField(source, key))
		}
		out["variants"] = modes
	}
	return out
}

func (s *Server) mcpReadTheme(args object) object {
	s.themes.mu.Lock()
	defer s.themes.mu.Unlock()
	s.refreshThemesLocked()
	settings, err := s.settings()
	if err != nil {
		return mcpQueueError(err)
	}
	published := make([]any, 0, len(s.themes.themes))
	builtIn := make([]any, len(selectableThemeIDs))
	for i, id := range selectableThemeIDs {
		builtIn[i] = id
	}
	r := object{"current": settings["defaultTheme"], "builtIn": builtIn, "themesDir": filepath.Join(s.dir, "themes"), "guide": mcpThemeGuide}
	id := rawString(args, "themeId")
	for _, t := range s.themes.themes {
		published = append(published, object{"id": t["id"], "name": t["name"], "hasCss": rawString(t, "css") != "", "hasBackground": t["background"] != nil})
		if t["id"] == id {
			file := maps.Clone(t)
			delete(file, "id")
			delete(file, "background")
			raw, _ := readThemeFile(filepath.Join(s.dir, "themes", id+".json"))
			r["theme"] = orderedThemeFile(file, raw)
		}
	}
	if id != "" && r["theme"] == nil {
		return themeRefused(id, "is not a published theme.", publishedThemeIDs(s.themes.themes))
	}
	r["published"] = published
	return mcpToolResult(mcpResultJSON(storageContracts.Roots["peer-result:t3_theme_read"], r))
}

func (s *Server) publishMcpTheme(id string, file object, raw []byte) (themePublish, object) {
	var empty themePublish
	if !publishableThemeID(id) {
		return empty, themeRefused(id, "is not a valid theme id. Use lowercase letters, digits, and hyphens, and not a built-in name.", nil)
	}
	if !themeHasColors(file) {
		return empty, themeRefused(id, "has no colors. Give canvas and accent, or at least one color role.", nil)
	}
	if themeCSSLoadsFiles(rawString(file, "css")) {
		return empty, themeRefused(id, "has CSS that loads files. Remove @import, image-set(), and url() that is not data: or #id.", nil)
	}
	var encoded bytes.Buffer
	if err := json.Indent(&encoded, []byte(mcpResultJSON(storageContracts.Roots["EnvironmentThemeFile"], orderedThemeFile(file, raw))), "", "  "); err != nil {
		return empty, themeRefused(id, themeNotPublished, nil)
	}
	if encoded.Len() > themeFileBytes {
		return empty, themeRefused(id, "is larger than "+strconv.Itoa(themeFileBytes)+" bytes.", nil)
	}
	dir := filepath.Join(s.dir, "themes")
	dest := filepath.Join(dir, id+".json")
	if _, ok := readThemeFile(dest); !ok {
		if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
			return empty, themeRefused(id, "would replace a file that could not be backed up. Use another theme id.", nil)
		}
	}
	before := publishedThemeIDs(s.themes.themes)
	_, p, err := installThemeFile(dir, id, encoded.Bytes())
	if err != nil {
		return empty, themeRefused(id, themeNotPublished, nil)
	}
	s.refreshThemesLocked()
	after := publishedThemeIDs(s.themes.themes)
	if !slices.Contains(after, id) || slices.ContainsFunc(before, func(prior string) bool { return !slices.Contains(after, prior) }) {
		p.revert()
		s.refreshThemesLocked()
		return empty, themeRefused(id, themeNotPublished, nil)
	}
	return p, nil
}

func (s *Server) mcpSetTheme(ctx context.Context, caller mcpCaller, args object, raw []byte) object {
	if denied := s.checkEnvironmentWrite(ctx, caller, false); denied != nil {
		return denied
	}
	id, appearance, file := rawString(args, "themeId"), rawString(args, "appearance"), asObject(args["theme"])
	if id == "" && (file != nil || appearance == "") {
		return mcpToolFailure("invalid_request", "Give `themeId`, `appearance`, or both. `theme` needs a `themeId`.")
	}
	s.themes.mu.Lock()
	defer s.themes.mu.Unlock()
	if denied := s.checkEnvironmentWrite(ctx, caller, false); denied != nil {
		return denied
	}
	s.refreshThemesLocked()
	var p themePublish
	if file != nil {
		var refused object
		p, refused = s.publishMcpTheme(id, file, raw)
		if refused != nil {
			return refused
		}
	} else if id != "" {
		known := slices.Concat(selectableThemeIDs, publishedThemeIDs(s.themes.themes))
		if !slices.Contains(known, id) {
			return themeRefused(id, "is not a built-in or published theme.", known)
		}
	}
	r := object{"published": file != nil}
	var denied object
	_, err := s.changeSettings(nil, func(raw object) error {
		if denied = s.checkEnvironmentWrite(ctx, caller, false); denied != nil {
			return context.Canceled
		}
		stamp := now()
		if id != "" {
			r["themeId"] = id
			if id == "t3-code" {
				delete(raw, "defaultTheme")
			} else {
				raw["defaultTheme"] = id
			}
			raw["defaultThemeSetAt"] = stamp
		}
		if appearance != "" {
			raw["defaultAppearance"], raw["defaultAppearanceSetAt"], r["appearance"] = appearance, stamp, appearance
		}
		return nil
	})
	if err != nil {
		if p.dest != "" {
			p.revert()
			s.refreshThemesLocked()
		}
		if denied != nil {
			return denied
		}
		return mcpQueueError(err)
	}
	if p.backup != "" {
		_ = os.Remove(p.backup)
	}
	return mcpToolResult(mcpResultJSON(storageContracts.Roots["peer-result:t3_theme_set"], r))
}
