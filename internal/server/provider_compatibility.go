package server

import (
	_ "embed"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

//go:embed model_manifest.json
var bundledManifestJSON []byte

type compatibilityPolicy struct {
	Driver, T3CodeRange, VersionPattern  string
	RecommendedVersion, RecommendedRange *string
	Ranges                               []struct{ Range, Status string }
}

type manifestModel struct {
	Slug, Name, ShortName, SubProvider, Status, ReleasedAt, Profile string
	Aliases                                                         []string
	Adapter                                                         any
}

type manifestCatalog struct {
	Defaults struct{ Chat string }
	Models   []manifestModel
	Profiles map[string]object
}

type providerManifest struct {
	UpdatedAt     string
	Compatibility []compatibilityPolicy
	Providers     map[string]manifestCatalog
}

var bundledManifest = func() providerManifest {
	var manifest providerManifest
	if err := json.Unmarshal(bundledManifestJSON, &manifest); err != nil {
		panic(err)
	}
	return manifest
}()

var stableProviderVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

type versionTriple [3]uint64

func policyVersion(raw string) (v versionTriple, ok bool) {
	parts := strings.Split(strings.TrimPrefix(raw, "v"), ".")
	if len(parts) > len(v) {
		return v, false
	}
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

func policyComparator(v versionTriple, token string) bool {
	raw := strings.TrimLeft(token, "<>=^")
	target, ok := policyVersion(raw)
	if !ok {
		return false
	}
	compared := slices.Compare(v[:], target[:])
	switch strings.TrimSuffix(token, raw) {
	case "", "=":
		return compared == 0
	case ">=":
		return compared >= 0
	case "<=":
		return compared <= 0
	case ">":
		return compared > 0
	case "<":
		return compared < 0
	case "^":
		if compared < 0 || v[0] != target[0] {
			return false
		}
		if target[0] != 0 || strings.Count(raw, ".") == 0 {
			return true
		}
		return v[1] == target[1] && (target[1] != 0 || strings.Count(raw, ".") == 1 || v[2] == target[2])
	}
	return false
}

func policyRange(raw, ranges string) bool {
	v, ok := policyVersion(raw)
	if !ok {
		return false
	}
	for group := range strings.SplitSeq(ranges, "||") {
		terms := strings.Fields(group)
		if len(terms) != 0 && !slices.ContainsFunc(terms, func(t string) bool { return !policyComparator(v, t) }) {
			return true
		}
	}
	return false
}

func (m *providerManifest) advisory(driver, version, release string) object {
	if a := resolveCompatibility(m.Compatibility, driver, version, release); a != nil || m == &bundledManifest {
		return a
	}
	return resolveCompatibility(bundledManifest.Compatibility, driver, version, release)
}

func resolveCompatibility(policies []compatibilityPolicy, driver, version, release string) object {
	for _, p := range policies {
		if p.Driver != driver || !policyRange(release, p.T3CodeRange) {
			continue
		}
		version = strings.TrimPrefix(version, "v")
		if p.VersionPattern != "" {
			pattern, err := regexp.Compile(p.VersionPattern)
			if err != nil {
				continue
			}
			if m := pattern.FindStringSubmatch(version); len(m) > 1 {
				version = m[1]
			}
		}
		status := "unknown"
		if stableProviderVersion.MatchString(version) {
			for _, entry := range p.Ranges {
				if policyRange(version, entry.Range) {
					status = entry.Status
					break
				}
			}
		}
		out := object{"status": status, "message": nil, "recommendedVersion": nil, "recommendedRange": nil}
		if p.RecommendedVersion != nil {
			out["recommendedVersion"] = *p.RecommendedVersion
		}
		if p.RecommendedRange != nil {
			out["recommendedRange"] = *p.RecommendedRange
		}
		msg := map[string]string{
			"broken":      "This provider version is known to be incompatible with this T3 Code release.",
			"unsupported": "This provider version is outside the supported range for this T3 Code release.",
			"graceful":    "This provider version has limited compatibility with this T3 Code release.",
		}[status]
		if msg != "" {
			recommendation := p.RecommendedVersion
			if recommendation == nil {
				recommendation = p.RecommendedRange
			}
			if recommendation != nil {
				msg += " Use " + *recommendation + "."
			}
			out["message"] = msg
		}
		return out
	}
	return nil
}

func codexFamily(slug string) string {
	if strings.HasPrefix(slug, "openai.gpt-") {
		return strings.TrimPrefix(slug, "openai.")
	}
	return slug
}

func applyCodexCatalog(provider object, catalog manifestCatalog) {
	models := providerRows(provider["models"])
	seen := make(map[string]bool, len(models))
	for i, model := range models {
		family := codexFamily(rawString(model, "slug"))
		seen[family] = true
		if model["isCustom"] == true {
			continue
		}
		for _, entry := range catalog.Models {
			if entry.Slug == family && entry.Status == "legacy" {
				models[i] = maps.Clone(model)
				models[i]["isLegacy"] = true
				break
			}
		}
	}
	provider["models"] = models
	cli, _, _ := strings.Cut(rawString(provider, "version"), "+")
	core, pre, _ := strings.Cut(cli, "-")
	version, ok := policyVersion(core)
	if !ok {
		return
	}
	var required []object
	for _, entry := range catalog.Models {
		minimum := rawString(asObject(asObject(entry.Adapter)["codex"]), "minVersion")
		target, ok := policyVersion(minimum)
		if !ok || entry.Status != "current" || seen[codexFamily(entry.Slug)] {
			continue
		}
		if c := slices.Compare(version[:], target[:]); c > 0 || c == 0 && pre == "" {
			continue
		}
		row := object{"slug": entry.Slug, "name": entry.Name, "minVersion": minimum}
		if entry.isNew() {
			row["badge"] = "new"
		}
		required = append(required, row)
	}
	if len(required) != 0 {
		provider["updateRequiredModels"] = required
	}
}
