package codex

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Read a login's quota only when Codex confirms its requests use that account.
func nativeQuotaRoute(config Object) bool {
	if config == nil {
		return false
	}
	for _, key := range []string{"model_provider", "openai_base_url"} {
		if v := config[key]; v != nil {
			if _, ok := v.(string); !ok {
				return false
			}
		}
	}
	providers, _ := config["model_providers"].(Object)
	if _, set := config["model_providers"]; set && providers == nil {
		return false
	}
	for _, v := range providers {
		p, ok := v.(Object)
		if !ok {
			return false
		}
		if u := p["base_url"]; u != nil {
			if _, ok := u.(string); !ok {
				return false
			}
		}
	}
	base := stringField(config, "openai_base_url")
	if id, ok := config["model_provider"].(string); ok && id != "openai" {
		p, ok := providers[id].(Object)
		if !ok {
			return false
		}
		base = stringField(p, "base_url")
		if p["base_url"] == "" {
			return false
		}
	}
	if base == "" {
		return true
	}
	u, err := url.Parse(strings.TrimSpace(base))
	return err == nil && u.Scheme == "https" && (strings.EqualFold(u.Hostname(), "api.openai.com") || strings.EqualFold(u.Hostname(), "chatgpt.com"))
}

func quotaTime(seconds any) string {
	n, ok := seconds.(float64)
	if !ok || n <= 0 || n > 8640000000000 {
		return ""
	}
	return time.UnixMilli(int64(n * 1000)).UTC().Format("2006-01-02T15:04:05.000Z")
}

func codexWindows(snapshot Object) []Object {
	rows := []Object{}
	if id := stringField(snapshot, "limitId"); id != "" && id != "codex" {
		return rows
	}
	for _, id := range []string{"primary", "secondary", "individual"} {
		field := "usedPercent"
		w, _ := snapshot[id].(Object)
		if id == "individual" {
			w, _ = snapshot["individualLimit"].(Object)
			field = "remainingPercent"
		}
		percent, ok := w[field].(float64)
		if !ok {
			continue
		}
		row := Object{"id": id, "kind": "monthly", "label": "Monthly credit limit"}
		if id == "individual" {
			percent = 100 - percent
		} else {
			mins, ok := w["windowDurationMins"].(float64)
			if !ok {
				switch {
				case id == "secondary":
					mins = 10080
				case snapshot["planType"] == "free" || snapshot["planType"] == "go":
					mins = 43200
				default:
					mins = 300
				}
			}
			row["windowDurationMins"] = mins
			switch {
			case mins >= 43200:
				row["kind"], row["label"] = "monthly", "Monthly"
			case mins >= 10080:
				row["kind"], row["label"] = "weekly", "Weekly"
			default:
				row["kind"], row["label"] = "session", "Session"
			}
		}
		row["usedPercent"] = min(100, max(0, percent))
		if reset := quotaTime(w["resetsAt"]); reset != "" {
			row["resetsAt"] = reset
		}
		rows = append(rows, row)
	}
	rank := map[string]int{"session": 0, "weekly": 1, "monthly": 2}
	slices.SortFunc(rows, func(a, b Object) int {
		return cmp.Or(cmp.Compare(rank[stringField(a, "kind")], rank[stringField(b, "kind")]), strings.Compare(stringField(a, "id"), stringField(b, "id")))
	})
	return rows
}

func readQuota(c *Client, checked string, valid func(Object) bool) Object {
	limits := Object{"checkedAt": checked, "windows": []Object{}}
	response, err := c.Call("account/rateLimits/read", nil)
	if err == nil && !valid(response) {
		err = &RequestError{Code: -32602}
	}
	snapshot, _ := response["rateLimits"].(Object)
	if err != nil {
		message := "Codex did not answer the usage request."
		var rpc *RequestError
		if errors.As(err, &rpc) {
			message = fmt.Sprintf("Codex could not read usage (JSON-RPC %d).", rpc.Code)
		} else if errors.Is(err, io.EOF) {
			message = "Codex exited before it could report usage."
		}
		limits["unavailable"] = Object{"reason": "probeFailed", "message": message}
		return limits
	}
	byID, _ := response["rateLimitsByLimitId"].(Object)
	if main, ok := byID["codex"].(Object); ok {
		snapshot = main
	}
	limits["windows"] = codexWindows(snapshot)
	if summary, ok := response["rateLimitResetCredits"].(Object); ok {
		count, _ := summary["availableCount"].(float64)
		credits := Object{"availableCount": max(0, count)}
		var earliest float64
		found := false
		entries, _ := summary["credits"].([]any)
		for _, v := range entries {
			item, _ := v.(Object)
			n, ok := item["expiresAt"].(float64)
			if ok && item["status"] == "available" && (!found || n < earliest) {
				earliest = n
				found = true
			}
		}
		if expires := quotaTime(earliest); expires != "" {
			credits["nextExpiresAt"] = expires
		}
		limits["resetCredits"] = credits
	}
	return limits
}
