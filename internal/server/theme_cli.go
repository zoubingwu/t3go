package server

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

//go:embed theme_help.json
var themeHelpJSON []byte
var themeHelp = cliHelpText(themeHelpJSON)

var ErrCLIReported = errors.New("command reported its error")

type themeCLIError struct{ kind, message string }

func (e themeCLIError) Error() string { return e.message }
func themeFailure(kind, format string, args ...any) error {
	return themeCLIError{kind, fmt.Sprintf(format, args...)}
}

func liveRuntimeRecord(dir string, warn func(string, object)) object {
	file := filepath.Join(dir, "server-runtime.json")
	report := func(op string, cause error) {
		if warn != nil {
			warn(fmt.Sprintf("Failed to %s server runtime state at %s.", op, file), object{"operation": op, "statePath": file, "cause": cause.Error()})
		}
	}
	b, err := os.ReadFile(file)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			report("read", err)
		}
		return nil
	}
	raw := strings.Trim(string(b), jsWhitespace)
	if raw == "" {
		return nil
	}
	var m object
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		report("decode", err)
		return nil
	}
	if !validRuntimeRecord(m) {
		report("decode", errors.New("invalid runtime record"))
		return nil
	}
	if !processAlive(int(m["pid"].(float64))) {
		return nil
	}
	return m
}

func validRuntimeRecord(m object) bool {
	if m["version"] != float64(1) {
		return false
	}
	for _, k := range []string{"pid", "port"} {
		v, ok := m[k].(float64)
		if !ok || !safeInteger(v) {
			return false
		}
	}
	for _, k := range []string{"origin", "startedAt", "ownerId", "host", "devUrl", "serverVersion"} {
		if _, ok := m[k]; k == "origin" || k == "startedAt" || ok {
			if _, ok := m[k].(string); !ok {
				return false
			}
		}
	}
	for _, k := range []string{"privateNetworkOnly", "serviceManaged"} {
		if v, ok := m[k]; ok {
			if _, ok = v.(bool); !ok {
				return false
			}
		}
	}
	if v := m["managedPolicy"]; v != nil {
		policy, ok := v.(object)
		if !ok {
			return false
		}
		for _, k := range []string{"source", "organization", "fingerprint"} {
			if _, ok := policy[k].(string); !ok {
				return false
			}
		}
	}
	return true
}

func cliStateDir(base string, explicit bool, warn func(string, object)) string {
	if !explicit {
		base = strings.Trim(os.Getenv("T3CODE_HOME"), jsWhitespace)
		explicit = base != ""
	}
	if strings.Trim(base, jsWhitespace) == "" {
		base = "~/.t3"
	}
	base = absDir(expandHome(strings.Trim(base, jsWhitespace)))
	data := filepath.Join(base, "userdata")
	if !explicit && liveRuntimeRecord(data, warn) == nil {
		dev := filepath.Join(base, "dev")
		if liveRuntimeRecord(dev, warn) != nil {
			return dev
		}
	}
	return data
}

type themeSettings struct {
	raw       []byte
	canonical string
	values    map[string]json.RawMessage
}

func loadThemeSettings(path string) (themeSettings, error) {
	var s themeSettings
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return s, themeFailure("ThemeSettingsUnreadableError", "Could not read %s. Fix its permissions, then run this again.", path)
	}
	s.raw = b
	if strings.Trim(string(b), jsWhitespace) == "" {
		s.canonical = "{}"
		s.values = map[string]json.RawMessage{}
		return s, nil
	}
	s.canonical, err = legacyJSONStringify(lenientJSON(b))
	if err != nil || json.Unmarshal([]byte(s.canonical), &s.values) != nil || s.values == nil {
		return s, themeFailure("ThemeSettingsMalformedError", "%s is not a JSON object. Fix or remove it, then run this again.", path)
	}
	return s, nil
}
func (s themeSettings) updated(id string) []byte {
	// Preserve JSON.stringify's key order and all settings unknown to this build.
	d := json.NewDecoder(strings.NewReader(s.canonical))
	_, _ = d.Token()
	parts := []string{}
	updates := map[string]string{"defaultTheme": jsJSON(id), "defaultThemeSetAt": jsJSON(now())}
	for d.More() {
		token, _ := d.Token()
		key := token.(string)
		var value json.RawMessage
		_ = d.Decode(&value)
		if next, ok := updates[key]; ok {
			delete(updates, key)
			if id == "" {
				continue
			}
			value = json.RawMessage(next)
		}
		parts = append(parts, jsJSON(key)+":"+string(value))
	}
	if id != "" {
		for _, key := range []string{"defaultTheme", "defaultThemeSetAt"} {
			if next, ok := updates[key]; ok {
				parts = append(parts, jsJSON(key)+":"+next)
			}
		}
	}
	var out bytes.Buffer
	_ = json.Indent(&out, []byte("{"+strings.Join(parts, ",")+"}"), "", "  ")
	out.WriteByte('\n')
	return out.Bytes()
}
func saveThemeSelection(path, id string) error {
	for range 5 {
		s, err := loadThemeSettings(path)
		if err != nil {
			return err
		}
		b := s.updated(id)
		current, _ := os.ReadFile(path)
		if !bytes.Equal(s.raw, current) {
			continue
		}
		if writeConfigFileAtomically(path, b) != nil {
			return themeFailure("ThemeSettingsWriteError", "Could not write %s.", path)
		}
		return nil
	}
	return themeFailure("ThemeSettingsBusyError", "%s kept changing while writing (gave up after 5 attempts). Try again.", path)
}

const invalidThemeReason = "is not a valid theme id (lowercase letters, digits, and hyphens; not an appearance keyword)"

type themePublish struct {
	dest, temp, backup string
	staged             os.FileInfo
}

func (p themePublish) revert() {
	_ = os.Remove(p.temp)
	current, err := os.Lstat(p.dest)
	ours := current != nil && os.SameFile(current, p.staged)
	if p.backup != "" {
		if errors.Is(err, os.ErrNotExist) || ours {
			_ = os.Rename(p.backup, p.dest)
		} else {
			_ = os.Remove(p.backup)
		}
	} else if ours {
		_ = os.Remove(p.dest)
	}
}

func publishThemeInput(dir, source string, id *string) (string, themePublish, error) {
	var p themePublish
	unreadable := themeFailure("ThemeFileUnreadableError", "Could not read %s.", source)
	info, err := os.Stat(source)
	if err != nil || !info.Mode().IsRegular() {
		return "", p, unreadable
	}
	if info.Size() > themeFileBytes {
		return "", p, themeFailure("ThemeFileTooLargeError", "%s is larger than %d bytes, which is more than a theme can publish.", source, themeFileBytes)
	}
	actual, err := filepath.EvalSymlinks(source)
	if err != nil {
		return "", p, unreadable
	}
	raw, ok := readThemeFile(actual)
	if !ok {
		return "", p, unreadable
	}
	m, err := decodeTheme(raw)
	if err != nil {
		return "", p, themeFailure("ThemeFileInvalidError", "%s is not a valid theme file. Use a theme exported from T3 Code, or a seeded file with name, appearance, canvas, and accent.", source)
	}
	if !themeHasColors(m) {
		return "", p, themeFailure("ThemeFileColorlessError", "%s has no colors to publish.", source)
	}
	name := filepath.Base(source)
	if strings.EqualFold(filepath.Ext(name), ".json") {
		name = name[:len(name)-5]
	}
	if id != nil {
		name = *id
	}
	if !publishableThemeID(name) {
		return "", p, themeFailure("ThemeFileIdInvalidError", "\"%s\" %s. Pass one with --id.", name, invalidThemeReason)
	}
	return installThemeFile(dir, name, raw)
}

func installThemeFile(dir, name string, raw []byte) (string, themePublish, error) {
	var p themePublish
	publishErr := themeFailure("ThemePublishError", "Could not publish the theme into %s.", dir)
	if os.MkdirAll(dir, 0777) != nil {
		return "", p, publishErr
	}
	p.dest = filepath.Join(dir, name+".json")
	isDir := func() bool { st, e := os.Lstat(p.dest); return e == nil && st.IsDir() }
	dirErr := themeFailure("ThemeDestinationDirectoryError", "%s is a directory, so the theme cannot be published as \"%s\". Move it, or pass another id with --id.", p.dest, name)
	if isDir() {
		return "", p, dirErr
	}
	p.temp = fmt.Sprintf("%s.staging-%d", p.dest, os.Getpid())
	// Only unlink a file at the staging path, never a directory.
	if st, e := os.Lstat(p.temp); e == nil && !st.IsDir() {
		_ = os.Remove(p.temp)
	}
	f, err := os.OpenFile(p.temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return "", p, publishErr
	}
	defer os.Remove(p.temp)
	if _, err = f.Write(raw); err == nil {
		p.staged, err = f.Stat()
	}
	closed := f.Close()
	if err != nil || closed != nil {
		return "", p, publishErr
	}
	backup := p.dest + ".rollback-" + uuid.NewString()
	b, err := os.OpenFile(backup, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", p, publishErr
	}
	err = b.Close()
	if err == nil {
		err = os.Rename(p.dest, backup)
	}
	if err != nil {
		_ = os.Remove(backup)
		if !errors.Is(err, os.ErrNotExist) {
			if isDir() {
				return "", p, dirErr
			}
			return "", p, publishErr
		}
	} else {
		p.backup = backup
	}
	if os.Rename(p.temp, p.dest) != nil {
		p.revert()
		return "", p, publishErr
	}
	return name, p, nil
}

func themeCLIAction(command, target, dir string, id *string, warn func(string, object)) error {
	settings, folder := filepath.Join(dir, "settings.json"), filepath.Join(dir, "themes")
	switch command {
	case "show":
		s, e := loadThemeSettings(settings)
		if e != nil {
			return e
		}
		var current string
		_ = json.Unmarshal(s.values["defaultTheme"], &current)
		themes := publishedThemes(folder, warn)
		names := []string{}
		for _, t := range themes {
			names = append(names, rawString(t, "id"))
		}
		slices.Sort(names)
		if current == "" {
			fmt.Print("Environment theme: not set.\n\n")
		} else {
			fmt.Printf("Environment theme: \"%s\".\n\n", current)
		}
		if len(names) == 0 {
			fmt.Printf("Published themes: none (publish into %s).\n\n", folder)
		} else {
			fmt.Printf("Published themes: %s.\n\n", strings.Join(names, ", "))
		}
	case "clear":
		if e := saveThemeSelection(settings, ""); e != nil {
			return e
		}
		fmt.Printf("Environment theme cleared in %s.\n\n", settings)
	case "set":
		raw := target
		target = expandHome(strings.Trim(target, jsWhitespace))
		if target == "" {
			return themeFailure("ThemeTargetMissingError", "Provide a theme id or file, or run `t3go theme clear` to remove the theme.")
		}
		if strings.HasSuffix(strings.ToLower(target), ".json") || strings.ContainsAny(target, "/\\") || strings.HasPrefix(target, "~") {
			typed := expandHome(raw)
			if runtime.GOOS == "windows" && !strings.HasPrefix(typed, `\\?\`) {
				typed = strings.TrimRight(typed, " ")
			}
			if st, e := os.Stat(typed); e == nil && st.Mode().IsRegular() {
				target = typed
			}
			if _, e := os.Stat(target); e != nil {
				return themeFailure("ThemeFileUnreadableError", "Could not read %s.", target)
			}
			if _, e := loadThemeSettings(settings); e != nil {
				return e
			}
			name, p, e := publishThemeInput(folder, target, id)
			if e != nil {
				return e
			}
			if e = saveThemeSelection(settings, name); e != nil {
				p.revert()
				return e
			}
			if p.backup != "" {
				_ = os.Remove(p.backup)
			}
			fmt.Printf("Published %s as \"%s\" and set it as the environment theme.\n\n", target, name)
			return nil
		}
		if !validThemeID(target) {
			return themeFailure("ThemeIdInvalidError", "\"%s\" %s.", target, invalidThemeReason)
		}
		known := slices.Clone(builtInThemeIDs)
		for _, t := range publishedThemes(folder, warn) {
			known = append(known, rawString(t, "id"))
		}
		if !slices.Contains(known, target) {
			slices.Sort(known)
			return themeFailure("ThemeIdUnknownError", "No theme named \"%s\". Available: %s. Publish one by passing a theme file instead of an id.", target, strings.Join(known, ", "))
		}
		if e := saveThemeSelection(settings, target); e != nil {
			return e
		}
		fmt.Printf("Environment theme set to \"%s\" in %s.\n\n", target, settings)
	}
	return nil
}

func ThemeCLI(args []string, version string) error {
	parsed, err := parseCLIGroup(args, version, "t3go theme", themeHelp, map[string]cliSubcommand{
		"show":  {flags: []string{"--base-dir"}},
		"clear": {flags: []string{"--base-dir"}},
		"set":   {argument: "theme", flags: []string{"--base-dir", "--id"}},
	})
	if err != nil || parsed == nil {
		return err
	}
	values, level := parsed.values, parsed.level
	var id *string
	if v := values["--id"]; len(v) > 0 {
		id = &v[0]
	}
	base := ""
	v := values["--base-dir"]
	if len(v) > 0 {
		base = v[0]
	}
	var warn func(string, object)
	if level != "none" && level != "error" && level != "fatal" {
		warn = themeWarning
	}
	err = themeCLIAction(parsed.sub, parsed.target, cliStateDir(base, len(v) > 0, warn), id, warn)
	var domain themeCLIError
	if errors.As(err, &domain) {
		fmt.Printf("[%s] ERROR (#2): %s: %s\n", time.Now().Format("15:04:05.000"), domain.kind, domain.message)
		return ErrCLIReported
	}
	return err
}
