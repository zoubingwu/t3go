package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type usageRoot struct{ provider, dir string }
type usageParts [5]int64

type usageRecord struct {
	at             time.Time
	model, session string
	tokens         usageParts
	cost           *float64
}

type usageScan struct {
	model, session, lastCounter string
	seen                        map[string]bool
}

func (s *Server) usageRoots(settings object) []usageRoot {
	home, _ := os.UserHomeDir()
	seen := map[usageRoot]bool{}
	var roots []usageRoot
	for _, spec := range []struct{ driver, provider, env, home, folder string }{
		{"codex", "codex", "CODEX_HOME", ".codex", "sessions"},
		{"claudeAgent", "claude", "CLAUDE_CONFIG_DIR", ".claude", "projects"},
		{"pi", "pi", "PI_CODING_AGENT_DIR", ".pi/agent", "sessions"},
	} {
		entries := providerEntries(settings)
		if _, ok := entries[spec.driver]; !ok {
			entries[spec.driver] = object{"driver": spec.driver}
		}
		for _, id := range slices.Sorted(maps.Keys(entries)) {
			instance := asObject(entries[id])
			if instance["driver"] != spec.driver {
				continue
			}
			cfg := asObject(instance["config"])
			fromEnv := os.Getenv(spec.env)
			for _, value := range arrayField(instance, "environment") {
				row := asObject(value)
				if row["name"] == spec.env {
					fromEnv = rawString(row, "value")
				}
			}
			base := expandHome(cmp.Or(rawString(cfg, "homePath"), fromEnv, filepath.Join(home, spec.home)))
			if spec.driver == "codex" && cfg["setupMode"] == "managed" {
				_, effective, err := s.managedCodexHomes(id, cfg)
				if err != nil {
					continue
				}
				base = effective
			}
			root := usageRoot{spec.provider, realOrClean(filepath.Join(base, spec.folder))}
			if !seen[root] {
				seen[root] = true
				roots = append(roots, root)
			}
		}
	}
	return roots
}

func usageTokens(fields object, names ...string) (out usageParts) {
	for i, name := range names {
		v, _ := fields[name].(float64)
		if v >= 0 && v <= 1<<53 {
			out[i] = int64(v)
		}
	}
	return
}

func (scan *usageScan) record(provider string, row object) (usageRecord, bool) {
	kind := rawString(row, "type")
	p := asObject(row["payload"])
	msg := asObject(row["message"])
	at, err := time.Parse(time.RFC3339Nano, rawString(row, "timestamp"))
	if provider == "codex" && kind == "session_meta" {
		scan.session = rawString(p, "id")
		scan.model = cmp.Or(rawString(p, "model"), scan.model)
	}
	if provider == "codex" && kind == "turn_context" {
		scan.model = cmp.Or(rawString(p, "model"), scan.model)
	}
	if provider == "pi" && kind == "session" {
		scan.session = rawString(row, "id")
	}
	if err != nil {
		return usageRecord{}, false
	}
	item := usageRecord{at: at, session: scan.session}
	id := ""
	switch provider {
	case "codex":
		if kind != "event_msg" || p["type"] != "token_count" {
			return item, false
		}
		info := asObject(p["info"])
		last := asObject(info["last_token_usage"])
		if last == nil {
			return item, false
		}
		if counter := asObject(info["total_token_usage"]); counter != nil {
			signature := jsonValue(counter)
			if signature == scan.lastCounter {
				return item, false
			}
			scan.lastCounter = signature
		}
		item.model = scan.model
		item.tokens = usageTokens(last, "input_tokens", "cached_input_tokens", "", "output_tokens", "reasoning_output_tokens")
		item.tokens[0] = max(0, item.tokens[0]-item.tokens[1])
	case "claude":
		if kind != "assistant" || asObject(msg["usage"]) == nil || msg["model"] == "<synthetic>" {
			return item, false
		}
		item.model = rawString(msg, "model")
		item.session = cmp.Or(rawString(row, "sessionId"), scan.session)
		if rawString(msg, "id") != "" {
			id = rawString(msg, "id") + ":" + rawString(row, "requestId")
		}
		item.tokens = usageTokens(asObject(msg["usage"]), "input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens", "output_tokens", "")
		if cost, ok := row["costUSD"].(float64); ok && cost >= 0 {
			item.cost = &cost
		}
	case "pi":
		source := row
		if kind == "message" {
			source = msg
		}
		usage := asObject(source["usage"])
		if usage == nil {
			return item, false
		}
		item.model = "Tools/summaries"
		if model := cmp.Or(rawString(source, "responseModel"), rawString(source, "model")); model != "" {
			item.model = rawString(source, "provider") + "/" + model
		}
		item.tokens = usageTokens(usage, "input", "cacheRead", "cacheWrite", "output", "reasoning")
		item.tokens[4] = min(item.tokens[4], item.tokens[3])
		if cost, ok := asObject(usage["cost"])["total"].(float64); ok && cost > 0 {
			item.cost = &cost
		}
		id = rawString(row, "id") + ":" + rawString(row, "timestamp") + ":" + item.model
	}
	if item.model == "" || item.cost == nil && item.tokens == (usageParts{}) || id != "" && scan.seen[id] {
		return item, false
	}
	if id != "" {
		scan.seen[id] = true
	}
	return item, true
}

type usageBucket struct {
	day, hour, model, provider, path string
	tokens                           usageParts
	cost, savings                    float64
	category                         [4]float64
	reported, priced, unpriced       int
	unpricedTokens                   int64
	sessions                         map[string]bool
}

var usageTokenKeys = []string{"uncachedInputTokens", "cachedInputTokens", "cacheCreationTokens", "outputTokens", "reasoningTokens"}
var usageRateKeys = []string{"inputCostPerMillionTokens", "cacheReadCostPerMillionTokens", "cacheWriteCostPerMillionTokens", "outputCostPerMillionTokens"}
var externalRateKeys = []string{"input_cost_per_token", "cache_read_input_token_cost", "cache_creation_input_token_cost", "output_cost_per_token"}

func (b *usageBucket) add(item usageRecord, overrides, market object) {
	for i, n := range item.tokens {
		b.tokens[i] += n
	}
	b.sessions[item.session] = true
	if item.cost != nil {
		b.reported++
		b.cost += *item.cost
		return
	}
	rate := asObject(overrides[b.model])
	keys, scale := usageRateKeys, 1e6
	if rate == nil {
		rate = asObject(market[b.model])
		keys, scale = externalRateKeys, 1
	}
	if rate == nil {
		b.unpriced++
		for _, n := range item.tokens[:4] {
			b.unpricedTokens += n
		}
		return
	}
	b.priced++
	base, _ := rate[keys[0]].(float64)
	for i, key := range keys {
		unit, ok := rate[key].(float64)
		if !ok && (i == 1 || i == 2) {
			unit = base
		}
		cost := float64(item.tokens[i]) * unit / scale
		b.cost += cost
		b.category[i] += cost
		if i == 1 {
			b.savings += float64(item.tokens[i]) * max(0, base-unit) / scale
		}
	}
}

func (b *usageBucket) wire() object {
	counts := object{}
	for i, k := range usageTokenKeys {
		counts[k] = b.tokens[i]
	}
	source := "unpriced"
	if b.priced > 0 {
		source = "modelPriced"
	}
	if b.reported > 0 {
		source = "providerReported"
	}
	out := object{"day": b.day, "model": b.model, "provider": b.provider, "sourcePath": b.path,
		"totals": counts, "costUsd": b.cost, "cacheSavingsUsd": b.savings, "costSource": source,
		"records": b.reported + b.priced + b.unpriced, "unpricedRecords": b.unpriced, "unpricedTokens": b.unpricedTokens, "sessions": len(b.sessions)}
	if b.hour != "" {
		out["hourStart"] = b.hour
	}
	if b.priced > 0 && b.reported == 0 {
		out["categoryCostUsd"] = object{"input": b.category[0], "cacheRead": b.category[1], "cacheWrite": b.category[2], "output": b.category[3]}
	}
	return out
}

func usageFilter(input object, provider, model string) bool {
	match := func(value any) bool {
		selector := asObject(value)
		p := rawString(selector, "provider")
		return selector["model"] == model && (p == "" || p == provider)
	}
	return (input["include"] == nil || slices.ContainsFunc(arrayField(input, "include"), match)) &&
		!slices.ContainsFunc(arrayField(input, "exclude"), match)
}

func usageInvalid(reason string) error {
	return &rpcFailure{object{"_tag": "UsageReadError", "reason": "invalidWindow", "detail": reason}}
}

func (s *Server) usageSummary(ctx context.Context, input object) (object, error) {
	started := time.Now()
	zone := rawString(input, "timeZone")
	loc, err := time.LoadLocation(zone)
	if err != nil || zone == "" {
		return nil, usageInvalid("Expected an IANA time zone.")
	}
	const layout = "2006-01-02"
	since, e1 := time.ParseInLocation(layout, rawString(input, "sinceDay"), loc)
	until, e2 := time.ParseInLocation(layout, rawString(input, "untilDay"), loc)
	if e1 != nil || e2 != nil || until.Before(since) {
		return nil, usageInvalid("Expected a valid inclusive date range.")
	}
	end := until.AddDate(0, 0, 1)
	for _, bound := range []struct {
		key string
		at  *time.Time
	}{{"sinceTime", &since}, {"untilTime", &end}} {
		if text := rawString(input, bound.key); text != "" {
			instant, err := time.Parse(time.RFC3339Nano, text)
			if err != nil {
				return nil, usageInvalid("Expected an ISO time with an offset.")
			}
			*bound.at = instant
		}
	}
	if !since.Before(end) {
		return nil, usageInvalid("Expected an increasing time range.")
	}
	settings, err := s.runtimeSettings()
	if err != nil {
		return nil, &rpcFailure{object{"_tag": "UsageReadError", "reason": "scanFailed", "detail": "Could not read provider settings."}}
	}
	retention, hasRetention := settings["usageHistoryRetentionDays"]
	if !hasRetention {
		retention = float64(92)
	}
	if days, ok := retention.(float64); ok && days > 0 && days < 100000 {
		since = laterUsageTime(since, started.Add(-time.Duration(days*24)*time.Hour))
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	market, pricing := s.readUsageRates()
	buckets := map[[5]string]*usageBucket{}
	var sources []object
	for _, root := range s.usageRoots(settings) {
		source := s.scanUsageRoot(ctx, root, since, func(record usageRecord) bool {
			if record.at.Before(since) || !record.at.Before(end) || !usageFilter(asObject(input["modelFilter"]), root.provider, record.model) {
				return false
			}
			local := record.at.In(loc)
			day, hour := local.Format(layout), ""
			if input["resolution"] == "hour" {
				hour = iso(local.Add(-time.Duration(local.Minute())*time.Minute - time.Duration(local.Second())*time.Second - time.Duration(local.Nanosecond())))
			}
			model := cmp.Or(rawString(asObject(settings["usageModelAliases"]), record.model), record.model)
			key := [5]string{day, hour, root.provider, model, root.dir}
			if buckets[key] == nil {
				buckets[key] = &usageBucket{day: day, hour: hour, provider: root.provider, model: model, path: root.dir, sessions: map[string]bool{}}
			}
			buckets[key].add(record, asObject(settings["usagePriceOverrides"]), market)
			return true
		})
		sources = append(sources, source)
	}
	out := make([]object, 0, len(buckets))
	for _, b := range buckets {
		out = append(out, b.wire())
	}
	slices.SortFunc(out, func(a, b object) int {
		for _, key := range []string{"day", "hourStart", "provider", "model", "sourcePath"} {
			if order := strings.Compare(rawString(a, key), rawString(b, key)); order != 0 {
				return order
			}
		}
		return 0
	})
	if sources == nil {
		sources = []object{}
	}
	value := object{"contractVersion": 6, "readAt": now(), "timeZone": zone, "sinceDay": input["sinceDay"], "untilDay": input["untilDay"],
		"buckets": out, "sources": sources, "pricing": pricing, "scanDurationMs": time.Since(started).Milliseconds()}
	if filter := asObject(input["modelFilter"]); filter != nil {
		value["modelFilter"] = filter
	}
	return value, nil
}

func laterUsageTime(first, second time.Time) time.Time {
	if first.After(second) {
		return first
	}
	return second
}

func (s *Server) scanUsageRoot(ctx context.Context, source usageRoot, since time.Time, visit func(usageRecord) bool) object {
	volume, status := "", "ok"
	if info, err := os.Stat(source.dir); err == nil {
		dev, ino, ok := pathUsageIdentity(source.dir, info)
		if ok {
			volume = fmt.Sprintf("%d:%d", dev, ino)
		}
	} else if os.IsNotExist(err) {
		status = "missing"
	} else {
		status = "failed"
	}
	seenIDs, sessions := map[string]bool{}, map[string]bool{}
	files, skipped := 0, 0
	var message any
	if status == "ok" {
		err := filepath.WalkDir(source.dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if d.IsDir() || !d.Type().IsRegular() || !strings.HasSuffix(path, ".jsonl") && !strings.HasSuffix(path, ".jsonl.zst") {
				return nil
			}
			info, err := d.Info()
			if err != nil || info.ModTime().Before(since) {
				skipped++
				return nil
			}
			files++
			state := usageScan{session: filepath.Base(path), seen: seenIDs}
			if err := readCLIRecords(ctx, path, info, 128<<20, func(row object) bool {
				if item, ok := state.record(source.provider, row); ok && visit(item) {
					sessions[item.session] = true
				}
				return true
			}); err != nil {
				status, message = "partial", "Some transcripts could not be read."
			}
			return nil
		})
		if err != nil {
			status, message = "partial", "Transcript scan did not complete."
		}
	}
	return object{"fingerprint": object{"hostId": s.id, "provider": source.provider, "resolvedHomePath": source.dir, "volumeId": volume},
		"status": status, "scannedFiles": files, "skippedFiles": skipped, "malformedRecords": 0, "distinctSessions": len(sessions), "message": message}
}

func pathUsageIdentity(path string, info os.FileInfo) (uint64, uint64, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	return assetFileIdentity(f, info)
}

func (s *Server) readUsageRates() (object, object) {
	pricing := object{"status": "unavailable", "source": "litellm", "fetchedAt": nil, "knownModels": 0}
	path := filepath.Join(s.dir, "usage-rates.json")
	raw, err := os.ReadFile(path)
	var rates object
	if err == nil && json.Unmarshal(raw, &rates) == nil && len(rates) > 0 {
		fetched := object{}
		if info, err := os.Stat(path); err == nil {
			fetched["fetchedAt"] = iso(info.ModTime())
		}
		pricing["status"], pricing["knownModels"], pricing["fetchedAt"] = "cached", len(rates), fetched["fetchedAt"]
	}
	return rates, pricing
}

func (s *Server) refreshUsageRates(ctx context.Context) object {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	const endpoint = "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err == nil {
		client := http.Client{CheckRedirect: func(req *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
		if res, err := client.Do(req); err == nil {
			defer res.Body.Close()
			if raw, err := io.ReadAll(io.LimitReader(res.Body, 16<<20)); err == nil && res.StatusCode == 200 {
				var rates object
				if json.Unmarshal(raw, &rates) == nil && len(rates) > 0 {
					if err := writeConfigFileAtomically(filepath.Join(s.dir, "usage-rates.json"), raw); err == nil {
						return object{"status": "fresh", "source": "litellm", "fetchedAt": now(), "knownModels": len(rates)}
					}
				}
			}
		}
	}
	_, pricing := s.readUsageRates()
	return pricing
}
