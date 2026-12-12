package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Only an explicit grant for a locally launched instance permits reading host credentials.
func openCodeLocalUsage(ctx context.Context, entry, row object) object {
	if entry["usageAccess"] != "allowed" || strings.TrimSpace(rawString(asObject(entry["config"]), "serverUrl")) != "" {
		return openCodeAccessStatus(entry, row)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	failed := openCodeUsageFailure(row, "OpenCode Go could not read usage.")
	env := hostProviderEnvironment(map[string]string{})
	if setInstanceEnvironment(env, entry) != nil {
		return failed
	}
	keys, err := openCodeUsageKeys(ctx, env)
	if err != nil {
		return failed
	}
	return fetchOpenCodeUsage(ctx, keys, row)
}

func fetchOpenCodeUsage(ctx context.Context, keys []string, row object) object {
	failed := openCodeUsageFailure(row, "OpenCode Go could not read usage.")
	for i, key := range keys {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://opencode.ai/zen/go/v1/usage", nil)
		if err != nil {
			return failed
		}
		req.Header.Set("Authorization", "Bearer "+key)
		res, err := openCodeHTTP.Do(req)
		if err != nil {
			return failed
		}
		if (res.StatusCode == 401 || res.StatusCode == 403) && i+1 < len(keys) {
			res.Body.Close()
			continue
		}
		defer res.Body.Close()
		if res.StatusCode == 403 {
			return unsupportedUsage(row)
		}
		var body struct{ Usage map[string]openCodeMeter }
		if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&body) != nil {
			return failed
		}
		windows := openCodeWindows(body.Usage)
		if windows == nil {
			return failed
		}
		fingerprint := fmt.Sprintf("%x", sha256.Sum256([]byte("opencode-go\x00"+key)))
		return object{"checkedAt": row["checkedAt"], "windows": windows, "credentialFingerprint": fingerprint}
	}
	return unsupportedUsage(row)
}

func openCodeUsageKeys(ctx context.Context, env map[string]string) ([]string, error) {
	home := cmp.Or(env["HOME"], env["USERPROFILE"])
	dir := filepath.Join(cmp.Or(env["XDG_DATA_HOME"], filepath.Join(home, ".local", "share")), "opencode")
	inline := env["OPENCODE_AUTH_CONTENT"]
	data := []byte(inline)
	if inline == "" {
		var err error
		data, err = os.ReadFile(filepath.Join(dir, "auth.json"))
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		if os.IsNotExist(err) {
			data = []byte("{}")
		}
	}
	var auth struct {
		Go struct{ Type, Key string } `json:"opencode-go"`
	}
	if err := json.Unmarshal(data, &auth); err != nil {
		return nil, err
	}
	key := env["OPENCODE_API_KEY"]
	if auth.Go.Type == "api" {
		key = auth.Go.Key
	}
	keys := []string{}
	file := cmp.Or(env["OPENCODE_DB"], "opencode.db")
	if inline == "" && file != ":memory:" {
		if !filepath.IsAbs(file) {
			file = filepath.Join(dir, file)
		}
		keys = openCodeStoredKeys(ctx, file)
	}
	if key = strings.TrimSpace(key); key != "" && !slices.Contains(keys, key) {
		keys = append(keys, key)
	}
	return keys, nil
}

func openCodeStoredKeys(ctx context.Context, path string) []string {
	db, err := sql.Open("sqlite", sqliteFileURI(path, "ro")+"&_pragma=busy_timeout(100)")
	if err != nil {
		return nil
	}
	defer db.Close()
	var keys []string
	for _, id := range []string{"opencode", "opencode-go"} {
		var value string
		err := db.QueryRowContext(ctx, `SELECT value FROM credential WHERE integration_id=? AND active IS NOT 0
            ORDER BY active DESC, time_created DESC, id DESC LIMIT 1`, id).Scan(&value)
		if err != nil {
			continue
		}
		var stored struct {
			Type, Key string
			Metadata  struct{ Server *string }
		}
		if json.Unmarshal([]byte(value), &stored) != nil || stored.Type != "key" {
			continue
		}
		if server := stored.Metadata.Server; server != nil {
			u, err := url.Parse(*server)
			if err != nil || u.Scheme != "https" || u.Host != "opencode.ai" || strings.TrimRight(u.Path, "/") != "/console" {
				continue
			}
		}
		if key := strings.TrimSpace(stored.Key); key != "" && !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys
}
