package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

const registryURL = "https://cdn.agentclientprotocol.com/registry/v1/latest/registry.json"

var registryID = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)
var registryVersion = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.+_-]{0,127}$`)
var registryNpm = regexp.MustCompile(`^((?:@[A-Za-z0-9._-]+/)?[A-Za-z0-9][A-Za-z0-9._-]*)@v?([0-9]+\.[0-9]+\.[0-9]+(?:-[a-zA-Z0-9.-]+)?(?:\+[a-zA-Z0-9.-]+)?)$`)
var registryPython = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]*)(?:@|==)v?([0-9]+\.[0-9]+\.[0-9]+(?:-[a-zA-Z0-9.-]+)?(?:\+[a-zA-Z0-9.-]+)?)$`)

type registryAgent struct {
	ID, Name, Version, Description     string
	Authors                            []string
	License, Website, Repository, Icon *string
	Distribution                       struct {
		Binary   map[string]registryDist
		Npx, Uvx *registryDist
	}
}
type registryDist struct {
	Archive, Cmd, SHA256, Package string
	Args                          []string
	Env                           map[string]string
}

func (d registryDist) httpsArchive() bool {
	u, e := url.Parse(d.Archive)
	return e == nil && u.Scheme == "https" && u.Host != "" && u.User == nil
}

func (a registryAgent) dist(preference string) (kind, target string, d registryDist) {
	if preference == "" {
		preference = "auto"
	}
	arch := map[string]string{"arm64": "aarch64", "amd64": "x86_64"}[runtime.GOARCH]
	targets := []string{runtime.GOOS + "-" + arch}
	if runtime.GOOS == "windows" && runtime.GOARCH == "arm64" {
		targets = append(targets, "windows-x86_64")
	}
	if preference == "auto" || preference == "binary" {
		for _, t := range targets {
			if b, ok := a.Distribution.Binary[t]; ok && b.httpsArchive() {
				return "binary", t, b
			}
		}
	}
	if n := a.Distribution.Npx; n != nil && (preference == "auto" || preference == "npx") && registryNpm.MatchString(n.Package) {
		return "npx", "npm", *n
	}
	if u := a.Distribution.Uvx; u != nil && (preference == "auto" || preference == "uvx") && registryPython.MatchString(u.Package) {
		return "uvx", "python", *u
	}
	return "", "", d
}

func decodeRegistry(data []byte) ([]registryAgent, error) {
	var idx struct {
		Version string
		Agents  []json.RawMessage
	}
	if err := json.Unmarshal(data, &idx); err != nil || !registryVersion.MatchString(idx.Version) || idx.Agents == nil || len(idx.Agents) > 512 {
		return nil, errors.New("invalid ACP Registry index")
	}
	agents := make([]registryAgent, 0, len(idx.Agents))
	for _, raw := range idx.Agents {
		var a registryAgent
		if json.Unmarshal(raw, &a) == nil && registryID.MatchString(a.ID) && registryVersion.MatchString(a.Version) && a.Name != "" {
			agents = append(agents, a)
		}
	}
	return agents, nil
}

func (s *Server) registryAgents(ctx context.Context) ([]registryAgent, error) {
	path := filepath.Join(s.Base, "caches", "acp-registry", "registry.json")
	cached, _ := os.ReadFile(path)
	agents, _ := decodeRegistry(cached)
	if info, err := os.Stat(path); err == nil && agents != nil && time.Since(info.ModTime()) < time.Hour {
		return agents, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, registryURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode == 200 {
			data, e := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
			if e == nil && len(data) <= 1<<20 {
				if fresh, e := decodeRegistry(data); e == nil {
					if os.MkdirAll(filepath.Dir(path), 0700) == nil {
						_ = atomicFile(path, data)
					}
					return fresh, nil
				}
			}
		}
	}
	if agents != nil {
		return agents, nil
	}
	return nil, errors.New("could not load the official ACP Registry")
}
func (a registryAgent) rank(q string) int {
	if q == "" {
		return 100
	}
	id, name := a.ID, strings.ToLower(a.Name)
	if id == q || name == q {
		return 0
	}
	if strings.HasPrefix(id, q) || strings.HasPrefix(name, q) {
		return 10
	}
	terms := strings.Fields(q)
	tokens := strings.FieldsFunc(id+" "+name, func(r rune) bool { return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') })
	if !slices.ContainsFunc(terms, func(t string) bool {
		return !slices.ContainsFunc(tokens, func(s string) bool { return strings.HasPrefix(s, t) })
	}) {
		return 20
	}
	authors := strings.ToLower(strings.Join(a.Authors, " "))
	for i, text := range []string{id + " " + name, authors, id + " " + name + " " + authors + " " + strings.ToLower(a.Description)} {
		if !slices.ContainsFunc(terms, func(t string) bool { return !strings.Contains(text, t) }) {
			return 30 + i*10
		}
	}
	return -1
}

func (s *Server) searchRegistry(ctx context.Context, in object) (object, error) {
	agents, err := s.registryAgents(ctx)
	if err != nil {
		return nil, err
	}
	query := strings.ToLower(strings.TrimSpace(rawString(in, "query")))
	limit := 20
	if n, ok := in["limit"].(float64); ok {
		limit = int(n)
	}
	if limit < 1 || limit > 512 || len([]rune(query)) > 120 {
		return nil, errors.New("invalid ACP Registry search")
	}
	slices.SortStableFunc(agents, func(a, b registryAgent) int {
		return cmp.Or(cmp.Compare(a.rank(query), b.rank(query)), strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), strings.Compare(a.ID, b.ID))
	})
	result := []object{}
	for _, a := range agents {
		kind, _, dist := a.dist("auto")
		if a.rank(query) < 0 || kind == "" {
			continue
		}
		if kind != "binary" {
			manager := map[string]string{"npx": "npm", "uvx": "uv"}[kind]
			if _, err := exec.LookPath(manager); err != nil {
				continue
			}
		}
		integrity := "registry"
		if kind == "binary" && dist.SHA256 != "" {
			integrity = "sha256"
		}
		authors := a.Authors
		if authors == nil {
			authors = []string{}
		}
		result = append(result, object{"id": a.ID, "name": a.Name, "version": a.Version, "description": a.Description, "authors": authors, "license": a.License, "website": a.Website, "repository": a.Repository, "icon": a.Icon, "distribution": kind, "integrity": integrity})
		if len(result) == limit {
			break
		}
	}
	return object{"agents": result}, nil
}

func (s *Server) registryAgent(ctx context.Context, id string) (registryAgent, error) {
	if !registryID.MatchString(id) {
		return registryAgent{}, errors.New("ACP Registry requires a valid agent ID")
	}
	agents, err := s.registryAgents(ctx)
	if err != nil {
		return registryAgent{}, err
	}
	for _, a := range agents {
		if a.ID == id {
			return a, nil
		}
	}
	return registryAgent{}, fmt.Errorf("ACP Registry agent %q was not found", id)
}

func (s *Server) registryCommand(ctx context.Context, entry object, cwd string) (*exec.Cmd, error) {
	cfg := asObject(entry["config"])
	agent, err := s.registryAgent(ctx, rawString(cfg, "agentId"))
	if err != nil {
		return nil, err
	}
	kind, target, d := agent.dist(rawString(cfg, "distribution"))
	if kind == "" {
		return nil, errors.New("no compatible ACP Registry distribution")
	}
	bin := strings.TrimSpace(rawString(cfg, "commandPath"))
	if bin == "" {
		bin, err = s.installRegistry(ctx, agent, kind, target, d)
		if err != nil {
			return nil, err
		}
	}
	env := hostProviderEnvironment(map[string]string{})
	if err = setInstanceEnvironment(env, entry); err != nil {
		return nil, err
	}
	delete(env, "T3CODE_THREAD_MCP_TOKEN")
	maps.Copy(env, d.Env)
	if filepath.IsAbs(bin) {
		env["PATH"] = filepath.Dir(bin) + string(os.PathListSeparator) + env["PATH"]
	} else if resolved, ok := terminalShellPath(expandHome(bin), s.Cwd, env["PATH"]); ok {
		bin = resolved
	} else {
		return nil, fmt.Errorf("ACP executable %q was not found", bin)
	}
	cmd := exec.CommandContext(ctx, bin, d.Args...)
	cmd.Dir, cmd.Env = cwd, processEntries(env)
	isolateWorktreeProcess(cmd)
	return cmd, cmd.Err
}

func (s *Server) probeRegistry(ctx context.Context, entry, row object) {
	cfg := asObject(entry["config"])
	if rawString(cfg, "commandPath") == "" {
		a, err := s.registryAgent(ctx, rawString(cfg, "agentId"))
		if err != nil {
			row["status"], row["message"] = "error", err.Error()
			return
		}
		kind, target, _ := a.dist(rawString(cfg, "distribution"))
		if kind == "" {
			row["status"], row["message"] = "error", "No ACP Registry distribution supports this platform."
			return
		}
		if registryInstalled(filepath.Join(s.Base, "tools", a.ID, a.Version, target)) == "" {
			row["installed"], row["version"], row["status"], row["message"] = false, a.Version, "warning", "Prepare this ACP Registry agent to install its distribution."
			return
		}
	}
	s.probeLocalACP(ctx, "acpRegistry", entry, row)
}
