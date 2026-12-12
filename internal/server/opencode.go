package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

type openCodeServer struct {
	legacy    bool
	directory string
	version   string
	local     bool
	base      string
	password  string
}

var openCodeHTTP = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}}

type openCodeHTTPError int

func (e openCodeHTTPError) Error() string {
	return fmt.Sprintf("the OpenCode server returned HTTP %d", e)
}

func configuredOpenCode(cfg object) (openCodeServer, error) {
	u, err := url.Parse(strings.TrimSpace(rawString(cfg, "serverUrl")))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return openCodeServer{}, errors.New("Invalid OpenCode server URL.")
	}
	return openCodeServer{base: strings.TrimRight(u.String(), "/"), password: rawString(cfg, "serverPassword")}, nil
}

func (s openCodeServer) sendRequest(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.base+path, body)
	if err != nil {
		return nil, err
	}
	if s.password != "" {
		req.SetBasicAuth("opencode", s.password)
	}
	if s.legacy && s.directory != "" {
		q := req.URL.Query()
		q.Set("directory", s.directory)
		req.URL.RawQuery = q.Encode()
	}
	if path == "/api/event" || path == "/event" {
		req.Header.Set("Accept", "text/event-stream")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return openCodeHTTP.Do(req)
}

func (s openCodeServer) request(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	resp, err := s.sendRequest(ctx, method, path, body)
	if err != nil {
		return nil, errors.New("Could not reach the OpenCode server.")
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, errors.New("The OpenCode server rejected the server password.")
	}
	return nil, openCodeHTTPError(resp.StatusCode)
}

func (s openCodeServer) get(ctx context.Context, path string, out any) error {
	resp, err := s.request(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return errors.New("The server returned an invalid OpenCode response.")
	}
	return nil
}

type openCodeVariant struct{ ID string }

func openCodeModelOptions(provider string, variants []openCodeVariant) []object {
	if len(variants) == 0 {
		return []object{}
	}
	preferred := []string{}
	switch {
	case len(variants) == 1:
		preferred = []string{variants[0].ID}
	case provider == "anthropic" || strings.HasPrefix(provider, "google"):
		preferred = []string{"high"}
	case provider == "openai" || provider == "opencode" || provider == "opencode-go":
		preferred = []string{"medium", "high"}
	}
	selected := "t3:default"
	for _, candidate := range preferred {
		if slices.ContainsFunc(variants, func(v openCodeVariant) bool { return v.ID == candidate }) {
			selected = candidate
			break
		}
	}
	options := []object{}
	if selected == "t3:default" {
		options = append(options, object{"id": selected, "label": "Default"})
	}
	for _, variant := range variants {
		label := variant.ID
		if label == "xhigh" {
			label = "Extra High"
		} else {
			words := strings.FieldsFunc(label, func(r rune) bool { return r == '-' || r == '_' || r == '/' })
			for i, word := range words {
				runes := []rune(word)
				words[i] = strings.ToUpper(string(runes[0])) + string(runes[1:])
			}
			label = strings.Join(words, " ")
		}
		option := object{"id": variant.ID, "label": label}
		if selected == variant.ID {
			option["isDefault"] = true
		}
		options = append(options, option)
	}
	return []object{{"id": "variant", "label": "Reasoning", "type": "select", "options": options, "currentValue": selected}}
}

func (s *Server) probeOpenCode(ctx context.Context, instance string, entry, row object) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	row["status"] = "error"
	client, release, err := s.openCodeConnection(ctx, instance, entry)
	if err != nil {
		row["message"] = err.Error()
		row["usageLimits"] = openCodeUsageFailure(row, workspaceUsageError)
		return
	}
	defer release()
	row["installed"], row["version"] = true, client.version
	if client.legacy {
		row["usageLimits"] = openCodeLocalUsage(ctx, entry, row)
		client.directory = s.Cwd
		client.probeLegacyCatalog(ctx, row)
		return
	}
	var catalog struct {
		Data []struct {
			ID, Name, ProviderID string
			Variants             []openCodeVariant
		}
	}
	query := ""
	if strings.TrimSpace(rawString(asObject(entry["config"]), "serverUrl")) == "" {
		query = "?" + url.Values{"location[directory]": {s.Cwd}}.Encode()
	}
	row["usageLimits"] = client.workspaceUsage(ctx, query, entry, row)
	if err := client.get(ctx, "/api/model"+query, &catalog); err != nil || catalog.Data == nil {
		row["message"] = "OpenCode could not load its model list."
		return
	}
	var providers struct{ Data []struct{ ID, Name string } }
	names := map[string]string{}
	namesCtx, done := context.WithTimeout(ctx, 3*time.Second)
	if client.get(namesCtx, "/api/provider"+query, &providers) == nil {
		for _, p := range providers.Data {
			names[p.ID] = p.Name
		}
	}
	done()
	models := make([]object, 0, len(catalog.Data))
	for _, m := range catalog.Data {
		if m.ProviderID == "" || m.ID == "" {
			continue
		}
		model := object{"slug": m.ProviderID + "/" + m.ID, "name": cmp.Or(m.Name, m.ID), "isCustom": false, "capabilities": object{"optionDescriptors": openCodeModelOptions(m.ProviderID, m.Variants)}}
		if sub := cmp.Or(names[m.ProviderID], m.ProviderID); !strings.EqualFold(sub, "OpenCode") {
			model["subProvider"] = sub
		}
		models = append(models, model)
	}
	slices.SortStableFunc(models, func(a, b object) int {
		return strings.Compare(strings.ToLower(rawString(a, "name")), strings.ToLower(rawString(b, "name")))
	})
	row["models"] = models
	if len(models) == 0 {
		row["status"], row["message"] = "warning", "OpenCode 2 is running, but it did not list any models yet."
		return
	}
	noun := "models"
	if len(models) == 1 {
		noun = "model"
	}
	row["status"], row["auth"] = "ready", object{"status": "authenticated"}
	row["message"] = fmt.Sprintf("OpenCode %s lists %d %s.", client.version, len(models), noun)
}
