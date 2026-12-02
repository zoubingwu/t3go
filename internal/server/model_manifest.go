package server

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

const modelManifestURL = "https://raw.githubusercontent.com/pingdotgg/t3code/main/apps/server/src/provider/model-manifest.json"

type modelManifestCache struct {
	current            atomic.Pointer[providerManifest]
	access             chan struct{}
	path               string
	fetched, attempted int64
}

type manifestFile struct {
	Fetched  *float64        `json:"fetchedAtMs"`
	Manifest json.RawMessage `json:"manifest"`
}

func (m *modelManifestCache) load(dir string) {
	m.access = make(chan struct{}, 1)
	m.path = filepath.Join(dir, "model-manifest.json")
	m.current.Store(&bundledManifest)
	data, err := os.ReadFile(m.path)
	if err != nil {
		return
	}
	var file manifestFile
	if json.Unmarshal(data, &file) != nil || file.Fetched == nil {
		return
	}
	if found, _ := decodeProviderManifest(file.Manifest, &bundledManifest); found != nil {
		m.current.Store(found)
		m.fetched = int64(*file.Fetched)
	}
}

func (entry manifestModel) isNew() bool {
	released, ok := legacyTime(entry.ReleasedAt)
	return entry.Status == "current" && ok && withinManifestTTL(time.Now().UnixMilli(), released, 7*24*time.Hour)
}

func withinManifestTTL(now, since int64, window time.Duration) bool {
	return since != 0 && now >= since && now-since < window.Milliseconds()
}

var policyTerm = regexp.MustCompile(`^(?:\^|>=|>|<=|<|=)?v?[0-9]+(?:\.[0-9]+){0,2}$`)

func validPolicyRange(spec string) bool {
	for group := range strings.SplitSeq(spec, "||") {
		terms := strings.Fields(group)
		if len(terms) == 0 || slices.ContainsFunc(terms, func(t string) bool { return !policyTerm.MatchString(t) }) {
			return false
		}
	}
	return true
}

func (p compatibilityPolicy) valid() bool {
	if !validPolicyRange(p.T3CodeRange) || p.RecommendedRange != nil && !validPolicyRange(*p.RecommendedRange) {
		return false
	}
	if _, err := regexp.Compile(p.VersionPattern); err != nil {
		return false
	}
	var recommendation string
	if p.RecommendedVersion != nil {
		recommendation = *p.RecommendedVersion
		if !stableProviderVersion.MatchString(recommendation) || p.RecommendedRange != nil && !policyRange(recommendation, *p.RecommendedRange) {
			return false
		}
	}
	status := ""
	for _, rule := range p.Ranges {
		if !validPolicyRange(rule.Range) {
			return false
		}
		if status == "" && policyRange(recommendation, rule.Range) {
			status = rule.Status
		}
	}
	return recommendation == "" || status == "supported"
}

func validManifestAdapter(adapter any, schema string) bool {
	if adapter == nil {
		return true
	}
	_, ok := decodeStoredShape(storageContracts.Roots[schema], adapter, "")
	return ok
}

// Claude accepts abbreviated versions and SemVer prerelease identifiers in its model gates.
func parseCatalogVersion(raw string) (versionTriple, []string, bool) {
	main, _, _ := strings.Cut(raw, "+")
	core, pre, _ := strings.Cut(main, "-")
	version, ok := policyVersion(core)
	return version, strings.FieldsFunc(pre, func(r rune) bool { return r == '.' }), ok
}

func comparePrerelease(a, b string) int {
	numeric := func(v string) bool { return v != "" && strings.Trim(v, "0123456789") == "" }
	an, bn := numeric(a), numeric(b)
	switch {
	case an && bn:
		a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
		return cmp.Or(cmp.Compare(len(a), len(b)), strings.Compare(a, b))
	case an:
		return -1
	case bn:
		return 1
	default:
		return strings.Compare(a, b)
	}
}

func validClaudeModelAdapter(v any) bool {
	if !validManifestAdapter(v, "ClaudeModelAdapterSchema") {
		return false
	}
	rule := asObject(asObject(v)["claudeCode"])
	from, to := rawString(rule, "minVersion"), rawString(rule, "maxVersionExclusive")
	lo, a, validLo := parseCatalogVersion(from)
	hi, b, validHi := parseCatalogVersion(to)
	if from != "" && !validLo || to != "" && !validHi {
		return false
	}
	if from == "" || to == "" {
		return true
	}
	if c := slices.Compare(lo[:], hi[:]); c != 0 {
		return c < 0
	}
	if len(a) == 0 || len(b) == 0 {
		return len(a) > 0
	}
	return slices.CompareFunc(a, b, comparePrerelease) < 0
}
func (c manifestCatalog) valid(driver string) bool {
	slugs := make(map[string]bool, len(c.Models))
	for _, model := range c.Models {
		if slugs[model.Slug] || model.Profile != "" && c.Profiles[model.Profile] == nil {
			return false
		}
		slugs[model.Slug] = true
		if driver == "claudeAgent" && !validClaudeModelAdapter(model.Adapter) {
			return false
		}
	}
	if driver == "claudeAgent" {
		for _, profile := range c.Profiles {
			if !validManifestAdapter(profile["adapter"], "ClaudeProfileAdapterSchema") {
				return false
			}
		}
	}
	return c.Defaults.Chat == "" || slugs[c.Defaults.Chat]
}

func decodeProviderManifest(raw []byte, previous *providerManifest) (*providerManifest, []byte) {
	var value object
	if json.Unmarshal(raw, &value) != nil {
		return nil, nil
	}
	decoded, ok := decodeStoredShape(storageContracts.Roots["ProviderModelManifest"], value, "")
	if !ok {
		return nil, nil
	}
	data, err := json.Marshal(decoded)
	var next providerManifest
	if err != nil || json.Unmarshal(data, &next) != nil {
		return nil, nil
	}
	oldDate, _ := legacyTime(previous.UpdatedAt)
	newDate, _ := legacyTime(next.UpdatedAt)
	if newDate < oldDate || slices.ContainsFunc(next.Compatibility, func(p compatibilityPolicy) bool { return !p.valid() }) {
		return nil, nil
	}
	for driver, catalog := range next.Providers {
		if !catalog.valid(driver) {
			return nil, nil
		}
	}
	return &next, data
}

func (s *Server) refreshManifest(ctx context.Context, ttl time.Duration, force bool) bool {
	m := &s.manifest
	select {
	case m.access <- struct{}{}:
		defer func() { <-m.access }()
	case <-ctx.Done():
		return false
	}
	now := time.Now().UnixMilli()
	if !force && (withinManifestTTL(now, m.fetched, ttl) || withinManifestTTL(now, m.attempted, 5*time.Minute)) {
		return false
	}
	if settings, err := s.settings(); err == nil && settings["enableProviderUpdateChecks"] == false {
		return false
	}
	m.attempted = now
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelManifestURL, nil)
	if err != nil {
		return false
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return false
	}
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return false
	}
	prev := m.current.Load()
	next, cleaned := decodeProviderManifest(data, prev)
	if next == nil {
		return false
	}
	m.current.Store(next)
	m.fetched = now
	ms := float64(now)
	if data, err = json.Marshal(manifestFile{Fetched: &ms, Manifest: cleaned}); err == nil {
		_ = writeConfigFileAtomically(m.path, data)
	}
	return prev.UpdatedAt != next.UpdatedAt
}
