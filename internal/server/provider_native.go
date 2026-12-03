package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var standaloneCodexPath = regexp.MustCompile(`(?is)^(.*)/packages/standalone/`)

// Native updates use the launcher's stable path even when a release replaces its symlink.
func nativeProviderInstall(driver, launcher, real string) *providerInstall {
	install := &providerInstall{lockKey: driver + "-native", executable: launcher, displayName: launcher, args: []string{"update"}}
	for _, path := range []string{real, launcher} {
		normalized := strings.ToLower(filepath.ToSlash(path))
		switch driver {
		case "claudeAgent":
			if !strings.Contains(normalized, "/.local/share/claude/") && !strings.Contains(normalized, "/claude/versions/") && !strings.HasSuffix(normalized, "/.local/bin/claude.exe") {
				continue
			}

		case "codex":
			match := standaloneCodexPath.FindStringSubmatch(filepath.ToSlash(path))
			if match == nil {
				continue
			}
			home := filepath.FromSlash(match[1])
			if home == "" {
				home = string(filepath.Separator)
			}
			install.env = append(os.Environ(), "CODEX_HOME="+home)

		default:
			return nil
		}
		install.latest = func(ctx context.Context) string { return nativeReleaseVersion(ctx, driver) }
		return install
	}
	return nil
}

func claudeUpdateChannel() string {
	config := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR"))
	if config == "" {
		config = expandHome("~/.claude")
	}
	managed := claudeManagedConfigDir()
	paths := []string{filepath.Join(config, "settings.json"), filepath.Join(managed, "managed-settings.json")}
	dropIns := filepath.Join(managed, "managed-settings.d")
	files, _ := os.ReadDir(dropIns)
	for _, file := range files {
		if name := file.Name(); !strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".json") {
			paths = append(paths, filepath.Join(dropIns, name))
		}
	}
	for i := len(paths) - 1; i >= 0; i-- {
		raw, err := os.ReadFile(paths[i])
		if err != nil {
			continue
		}
		doc := claudeSettingsObject(raw)
		if channel := rawString(doc, "autoUpdatesChannel"); channel == "stable" || channel == "latest" {
			return channel
		}
	}
	return "latest"
}

func nativeReleaseVersion(ctx context.Context, driver string) string {
	url := "https://releases.openai.com/codex/channels/latest"
	if driver == "claudeAgent" {
		url = "https://downloads.claude.ai/claude-code-releases/" + claudeUpdateChannel()
	}

	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return ""
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return ""
	}
	var version string
	if driver == "codex" {
		var doc struct {
			Tag string `json:"tag_name"`
		}
		if json.NewDecoder(resp.Body).Decode(&doc) != nil {
			return ""
		}
		var ok bool
		version, ok = strings.CutPrefix(doc.Tag, "rust-v")
		if !ok {
			return ""
		}
	} else {
		text, err := io.ReadAll(resp.Body)
		if err != nil {
			return ""
		}
		version = strings.TrimSpace(string(text))
	}
	if !stableProviderVersion.MatchString(version) {
		return ""
	}
	return version
}
