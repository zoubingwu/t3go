package server

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

func (s *Server) watchUsageLimits() {
	var previous string
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		settings, err := s.runtimeSettings()
		if err == nil {
			sources := asObject(settings["usageLimitSources"])
			key := jsonValue(sources)
			if key != previous && (len(sources) != 0 || previous != "") {
				next := s.readUsageLimitSources(s.ctx, settings)
				current, err := s.runtimeSettings()
				if err == nil && key == jsonValue(current["usageLimitSources"]) {
					s.mu.Lock()
					s.usageLimitSnapshots = next
					s.mu.Unlock()
					s.publishConfig(object{"version": 1, "type": "usageLimitSourcesUpdated", "payload": object{"sources": next}})
				}
			}
			previous = key
		}
		select {
		case <-s.ctx.Done():
			return
		case <-s.usageLimitsWake:
		case <-ticker.C:
			previous = ""
		}
	}
}

func (s *Server) readUsageLimitSources(ctx context.Context, settings object) []object {
	sources := asObject(settings["usageLimitSources"])
	ids := slices.DeleteFunc(slices.Sorted(maps.Keys(sources)), func(id string) bool {
		cfg := asObject(sources[id])
		return cfg["enabled"] == false || cfg["kind"] != "http" && cfg["kind"] != "cliproxy"
	})
	results := make([]object, len(ids))
	var workers sync.WaitGroup
	slots := make(chan struct{}, 4)
	for i, id := range ids {
		select {
		case <-ctx.Done():
			workers.Wait()
			return results[:i]
		case slots <- struct{}{}:
		}
		workers.Go(func() {
			defer func() { <-slots }()
			ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
			defer cancel()
			results[i] = s.readUsageLimitSource(ctx, settings, id, asObject(sources[id]))
		})
	}
	workers.Wait()
	return results
}

func (s *Server) readUsageLimitSource(ctx context.Context, settings object, id string, cfg object) object {
	row := object{"id": id, "kind": cfg["kind"], "label": cmp.Or(rawString(cfg, "label"), id), "checkedAt": now(), "accounts": []object{}}
	key := rawString(cfg, "managementKey")
	if ref := asObject(cfg["managementKey"]); ref != nil {
		key = s.secrets.read(ctx, asObject(settings["secretProviders"]), ref, false)
		if key == "" {
			row["error"] = "Could not resolve the quota source token."
		}
	} else if key == secretMarker {
		value, err := s.readSlot("usage-limit-source-" + slotPart(id))
		if err != nil {
			row["error"] = "Could not read the quota source token."
		}
		key = string(value)
	}
	address := rawString(cfg, "url")
	if row["error"] == nil {
		switch cfg["kind"] {
		case "http":
			if accounts, ok := readHTTPQuota(ctx, address, key); ok {
				row["quotaAccounts"] = accounts
			} else {
				row["error"] = "Could not read the HTTP quota source."
			}
		case "cliproxy":
			u, err := url.Parse(address)
			if err == nil && u.Host != "" && u.User == nil {
				row["origin"] = u.Scheme + "://" + u.Host
				row["endpoint"] = row["origin"].(string) + strings.TrimRight(managementPanel.ReplaceAllString(u.Path, "/"), "/")
			}
			if key == "" {
				row["error"] = "No management key configured."
			} else if accounts, err := (quotaHub{address: address, key: key}).accounts(ctx); err == nil {
				row["accounts"] = readHubCodexLimits(ctx, quotaHub{address: address, key: key}, accounts)
			} else {
				row["error"] = "Could not read the hub accounts."
			}
		}
	}
	return row
}

func readHTTPQuota(ctx context.Context, address, key string) ([]object, bool) {
	req, err := http.NewRequestWithContext(ctx, "GET", address, nil)
	if err != nil || req.URL.User != nil || req.URL.Scheme != "http" && req.URL.Scheme != "https" {
		return nil, false
	}
	req.Header.Set("Accept", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	client := http.Client{Timeout: 10 * time.Second, CheckRedirect: func(req *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return nil, false
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	var data struct {
		Version  int
		Accounts []struct {
			ID, Label, ProviderInstanceID string
			Windows                       []object
		}
	}
	if err != nil || res.StatusCode/100 != 2 || json.Unmarshal(raw, &data) != nil || data.Version != 1 || data.Accounts == nil {
		return nil, false
	}
	out := []object{}
	for _, account := range data.Accounts {
		if account.ID == "" || account.Label == "" {
			return nil, false
		}
		windows := []object{}
		for _, window := range account.Windows {
			value, ok := window["usedPercent"].(float64)
			if !ok || value < 0 || value > 100 || rawString(window, "id") == "" || rawString(window, "label") == "" ||
				!slices.Contains([]string{"session", "weekly", "monthly", "other"}, rawString(window, "kind")) {
				return nil, false
			}
			row := object{"id": window["id"], "kind": window["kind"], "label": window["label"], "usedPercent": value}
			if at, err := time.Parse(time.RFC3339Nano, rawString(window, "resetsAt")); err == nil {
				row["resetsAt"] = iso(at)
			}
			windows = append(windows, row)
		}
		row := object{"id": account.ID, "label": account.Label, "windows": windows}
		if account.ProviderInstanceID != "" {
			row["providerInstanceId"] = account.ProviderInstanceID
		}
		out = append(out, row)
	}
	return out, true
}

func readHubCodexLimits(ctx context.Context, hub quotaHub, accounts []object) []object {
	rows := []object{}
	for _, account := range accounts {
		if account["provider"] != "codex" || account["disabled"] == true || ctx.Err() != nil {
			continue
		}
		body, err := hub.apiCall(ctx, account, hubCodexHeaders(account), codexHubBase+"/usage", nil)
		limits := object{"checkedAt": now(), "windows": []object{}}
		row := object{"id": account["id"], "driver": "codex", "usageLimits": limits}
		if email := rawString(account, "email"); email != "" {
			row["email"] = email
		}
		var usage object
		if err != nil || json.Unmarshal([]byte(body), &usage) != nil {
			limits["unavailable"] = object{"reason": "probeFailed"}
		} else {
			windows := []object{}
			rate := asObject(usage["rate_limit"])
			for i, name := range []string{"primary_window", "secondary_window"} {
				w := asObject(rate[name])
				if used, ok := w["used_percent"].(float64); ok {
					window := object{"id": name, "kind": []string{"session", "weekly"}[i], "label": []string{"Session", "Weekly"}[i], "usedPercent": min(100, max(0, used))}
					if reset, ok := w["reset_at"].(float64); ok {
						window["resetsAt"] = iso(time.Unix(int64(reset), 0))
					}
					windows = append(windows, window)
				}
			}
			limits["windows"] = windows
		}
		rows = append(rows, row)
	}
	return rows
}
