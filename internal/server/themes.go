package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/encoding/unicode"
)

const themeFileBytes = 6*100000 + 16*1024

var themeIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
var themeHex = regexp.MustCompile(`^#(?:[a-fA-F0-9]{3}|[a-fA-F0-9]{6})$`)
var themeRole = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,63}$`)
var builtInThemeIDs = []string{"t3-chat", "grove", "ocean", "ember", "iris"}

func validThemeID(id string) bool {
	return themeIDPattern.MatchString(id) && id != "system" && id != "dark" && id != "light"
}
func publishableThemeID(id string) bool {
	if !validThemeID(id) {
		return false
	}
	switch id {
	case "t3-chat", "grove", "ocean", "ember", "iris", "t3-code", "t3-chat-dark", "t3-grove", "t3-ocean", "t3-ember", "t3-iris":
		return false
	}
	return true
}

func themeSchemaError(path, detail string) error {
	if path == "" {
		return errors.New("SchemaError: " + detail)
	}
	return fmt.Errorf("SchemaError: %s\n  at %s", detail, path)
}
func themeObject(raw json.RawMessage) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m
}
func themeString(raw json.RawMessage, path string, limit int, trim, optional bool) (string, error) {
	var v string
	if raw == nil {
		return "", themeSchemaError(path, "Missing key")
	}
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &v) != nil {
		message := "Expected string"
		if optional {
			message += " | undefined"
		}
		return "", themeSchemaError(path, message)
	}
	if trim {
		v = strings.Trim(v, jsWhitespace)
		if v == "" {
			return "", themeSchemaError(path, "Expected a non-blank string")
		}
	}
	if limit > 0 && jsLength(v) > limit {
		return "", themeSchemaError(path, fmt.Sprintf("Expected a value with a length of at most %d", limit))
	}
	return v, nil
}
func themeColorMap(raw json.RawMessage, path string) (object, error) {
	m := themeObject(raw)
	if m == nil {
		return nil, themeSchemaError(path, "Expected object | undefined")
	}
	out := object{}
	// Validate in source order. A warning identifies the first rejected role.
	d := json.NewDecoder(bytes.NewReader(raw))
	_, _ = d.Token()
	for d.More() {
		field, _ := d.Token()
		key := field.(string)
		var discard json.RawMessage
		_ = d.Decode(&discard)
		if themeRole.MatchString(key) {
			v, err := themeString(m[key], settingPath(path, key), 64, true, false)
			if err != nil {
				return nil, err
			}
			out[key] = v
		}
	}
	return out, nil
}
func decodeTheme(data []byte) (object, error) {
	if !json.Valid(data) {
		return nil, themeSchemaError("", "Expected a valid JSON string")
	}
	m := themeObject(data)
	if m == nil {
		return nil, themeSchemaError("", "Expected object")
	}
	out := object{}
	if raw, ok := m["version"]; ok {
		var v float64
		if json.Unmarshal(raw, &v) != nil || v != 1 {
			return nil, themeSchemaError(`["version"]`, "Expected 1 | undefined")
		}
		out["version"] = 1
	}
	name, err := themeString(m["name"], `["name"]`, 48, true, false)
	if err != nil {
		return nil, err
	}
	out["name"] = name
	if m["appearance"] == nil {
		return nil, themeSchemaError(`["appearance"]`, "Missing key")
	}
	var appearance string
	if json.Unmarshal(m["appearance"], &appearance) != nil || appearance != "light" && appearance != "dark" {
		return nil, themeSchemaError(`["appearance"]`, `Expected "light" | "dark"`)
	}
	out["appearance"] = appearance
	for _, k := range []string{"canvas", "accent", "colors", "variants", "css"} {
		raw, ok := m[k]
		if !ok {
			continue
		}
		path := settingPath("", k)
		switch k {
		case "canvas", "accent":
			s, err := themeString(raw, path, 0, false, true)
			if err != nil {
				return nil, err
			}
			if !themeHex.MatchString(s) {
				return nil, themeSchemaError(path, "Expected a string matching the RegExp ^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{6})$")
			}
			out[k] = s
		case "colors":
			v, err := themeColorMap(raw, path)
			if err != nil {
				return nil, err
			}
			out[k] = v
		case "variants":
			modes := themeObject(raw)
			if modes == nil {
				return nil, themeSchemaError(path, "Expected object | undefined")
			}
			v := object{}
			for _, mode := range []string{"light", "dark"} {
				if roles, ok := modes[mode]; ok {
					colors, err := themeColorMap(roles, settingPath(path, mode))
					if err != nil {
						return nil, err
					}
					v[mode] = colors
				}
			}
			out[k] = v
		case "css":
			v, err := themeString(raw, path, 100000, false, true)
			if err != nil {
				return nil, err
			}
			out[k] = v
		}
	}
	return out, nil
}
func themeHasColors(m object) bool {
	return m["canvas"] != nil && m["accent"] != nil || len(asObject(m["colors"])) != 0
}

func readThemeFile(path string) ([]byte, bool) {
	before, e := os.Lstat(path)
	if e != nil || !before.Mode().IsRegular() || before.Size() > themeFileBytes {
		return nil, false
	}
	f, e := os.OpenFile(path, os.O_RDONLY|nofollowFlag|nonblockFlag, 0)
	if e != nil {
		return nil, false
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil || !os.SameFile(st, before) || !st.Mode().IsRegular() || st.Size() > themeFileBytes {
		return nil, false
	}
	b, e := io.ReadAll(io.LimitReader(f, st.Size()))
	if e != nil {
		return nil, false
	}
	b = bytes.TrimPrefix(b, []byte{0xef, 0xbb, 0xbf})
	b, e = unicode.UTF8.NewDecoder().Bytes(b)
	return b, e == nil
}

var backgroundExts = []string{".webp", ".png", ".jpg", ".jpeg"}

const backgroundMaxBytes = 16 << 20

func themeBackgroundRevision(dir, id string, names map[string]bool) string {
	for _, ext := range backgroundExts {
		name := id + ext
		if !names[name] {
			continue
		}
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > backgroundMaxBytes {
			continue
		}
		ino, ok := fileInode(path, info)
		if !ok {
			continue
		}
		return strconv.FormatUint(ino, 36) + "-" + strconv.FormatInt(info.Size(), 36) + "-" + strconv.FormatInt(info.ModTime().UnixNano(), 36)
	}
	return ""
}

func themeWarning(message string, fields object) {
	fmt.Printf("[%s] WARN (#2): %s %s\n", time.Now().Format("15:04:05.000"), message, jsJSON(fields))
}

// Folder limits apply to eligible names before parsing. Invalid files still consume a slot.
func publishedThemes(dir string, warning func(string, object)) []object {
	entries, _ := os.ReadDir(dir)
	names := map[string]bool{}
	for _, e := range entries {
		names[e.Name()] = true
	}
	themes := []object{}
	examined, total := 0, 0
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !publishableThemeID(id) {
			continue
		}
		examined++
		if examined > 32 {
			if warning != nil {
				warning("ignoring environment theme files past the limit", object{"path": dir, "limit": 32})
			}
			break
		}
		path := filepath.Join(dir, e.Name())
		raw, ok := readThemeFile(path)
		if !ok {
			if warning != nil {
				warning("ignoring unusable environment theme file", object{"path": path, "limit": themeFileBytes})
			}
			continue
		}
		if strings.Trim(string(raw), jsWhitespace) == "" {
			continue
		}
		m, err := decodeTheme(raw)
		if err != nil {
			if warning != nil {
				warning("ignoring invalid environment theme", object{"path": path, "detail": err.Error()})
			}
			continue
		}
		if !themeHasColors(m) {
			if warning != nil {
				warning("ignoring environment theme without colors", object{"path": path})
			}
			continue
		}
		total += len(raw)
		if total > 2<<20 {
			if warning != nil {
				warning("ignoring environment themes past the total size limit", object{"path": dir, "limit": 2 << 20})
			}
			break
		}
		m["id"] = id
		if rev := themeBackgroundRevision(dir, id, names); rev != "" {
			m["background"] = rev
		}
		themes = append(themes, m)
	}
	return themes
}

func configOptions(p object) error {
	for _, k := range []string{"environmentThemes", "usageLimitSources", "usageLimitsCommand", "workspaceSnapshotsOnDemand", "providerCatalogsOnDemand", "providerCatalogDigests", "providerStatusDeltas"} {
		if v := p[k]; v != nil {
			if _, ok := v.(bool); !ok {
				return fmt.Errorf("Expected boolean | null\n  at [%q]", k)
			}
		}
	}
	return nil
}
