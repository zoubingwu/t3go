package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

type textModelCacheEntry struct {
	config [32]byte
	models []object
}

type textAPI struct{ kind, endpoint, label, key string }

func textGeneratorError(message string) error {
	return &rpcFailure{object{"_tag": "TextGeneratorError", "detail": message}}
}

func (s *Server) generatorConfig(input object) (object, object, error) {
	if s.policy != nil {
		if _, ok := policyGet(s.policy.data, []string{"limits", "providers", "allowedDrivers"}); ok {
			return nil, nil, textGeneratorError("Your organization's provider policy turns off text generators.")
		}
	}
	s.hostFiles.RLock()
	defer s.hostFiles.RUnlock()
	raw, err := readSettingsData(s.settingsPath())
	readError := textGeneratorError("Couldn't read this environment's settings.")
	if err != nil {
		return nil, nil, readError
	}
	id := rawString(input, "id")
	saved := asObject(asObject(raw["textGenerators"])[id])
	if saved != nil {
		decoded, ok := decodeStoredShape(storageContracts.Roots["TextGeneratorConfig"], saved, "")
		if !ok || !validPolicySettingValue("textGenerators", object{id: decoded}) {
			return nil, nil, readError
		}
		saved = asObject(decoded)
		if saved["apiKey"] == secretMarker {
			data, err := s.readSlot("text-generator-" + slotPart(id) + "-" + slotPart("apiKey"))
			if err != nil {
				return nil, nil, readError
			}
			saved["apiKey"] = string(data)
		}
	}
	cfg := asObject(input["config"])
	if cfg == nil {
		cfg = saved
	} else if cfg["apiKey"] == secretMarker {
		cfg = maps.Clone(cfg)
		cfg["apiKey"] = ""
		if saved != nil && saved["baseUrl"] == cfg["baseUrl"] {
			cfg["apiKey"] = saved["apiKey"]
		}
	}
	if cfg == nil {
		return nil, nil, textGeneratorError("That text generator no longer exists.")
	}
	return cfg, asObject(raw["secretProviders"]), nil
}

var cheapTextModel = regexp.MustCompile(`(?i)haiku|mini|flash|nano`)

func (s *Server) listTextGeneratorModels(ctx context.Context, input object) (object, error) {
	cfg, providers, err := s.generatorConfig(input)
	if err != nil {
		return nil, err
	}
	id := rawString(input, "id")
	signature := sha256.Sum256([]byte(jsonValue(cfg)))
	test := input["test"] == true
	if input["config"] == nil && input["refresh"] != true && !test {
		if entry, ok := s.textModels.Load(id); ok && entry.(textModelCacheEntry).config == signature {
			return object{"models": entry.(textModelCacheEntry).models}, nil
		}
	}
	if ref := asObject(cfg["apiKey"]); ref != nil {
		provider := rawString(ref, "provider")
		label := rawString(asObject(providers[provider]), "label")
		if label == "" {
			label = provider
		}
		return nil, textGeneratorError(fmt.Sprintf("Could not read the credential from the secret provider %q. Unlock or fix it in Settings, then try again.", label))
	}
	api := textAPI{kind: rawString(cfg, "kind"), endpoint: strings.TrimRight(rawString(cfg, "baseUrl"), "/"), label: rawString(cfg, "label"), key: rawString(cfg, "apiKey")}
	if api.label == "" {
		api.label = "The model API"
		if u, err := weburl.Parse(api.endpoint); err == nil {
			api.label = u.Host()
		}
	}
	models, err := api.models(ctx)
	if err != nil {
		return nil, err
	}
	if !test {
		s.textModels.Store(id, textModelCacheEntry{config: signature, models: models})
		return object{"models": models}, nil
	}
	model := rawString(input, "model")
	if model == "" {
		if len(models) == 0 {
			return nil, textGeneratorError(api.label + " lists no models to test with.")
		}
		model = rawString(models[0], "id")
		for _, m := range models {
			if cheapTextModel.MatchString(rawString(m, "id")) {
				model = rawString(m, "id")
				break
			}
		}
	}
	if err := api.testModel(ctx, model); err != nil {
		return nil, err
	}
	return object{"models": models, "testedModel": model}, nil
}

var textAPIClient = http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("model API redirect") }}

func (api textAPI) request(ctx context.Context, path, shape string, body object) (object, error) {
	method := http.MethodGet
	var data []byte
	if body != nil {
		method = http.MethodPost
		data, _ = json.Marshal(body)
	}
	reach := textGeneratorError("Couldn't reach " + api.label + ". Check the base URL and your connection.")
	endpoint, err := weburl.Parse(api.endpoint + path)
	if err != nil {
		return nil, reach
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint.Href(false), bytes.NewReader(data))
	if err != nil {
		return nil, reach
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if api.kind == "anthropic" {
		req.Header.Set("x-api-key", api.key)
		req.Header.Set("anthropic-version", "2023-06-01")
	} else if api.key != "" {
		req.Header.Set("Authorization", "Bearer "+api.key)
	}
	response, err := textAPIClient.Do(req)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, textGeneratorError(api.label + " took too long to respond.")
		}
		return nil, reach
	}
	defer response.Body.Close()
	var value object
	raw, err := io.ReadAll(response.Body)
	if err == nil {
		err = json.Unmarshal(raw, &value)
	}
	if ctx.Err() == context.DeadlineExceeded {
		return nil, textGeneratorError(api.label + " took too long to respond.")
	}
	if status := response.StatusCode; status < 200 || status >= 300 {
		reason := map[int]string{401: "rejected the API key", 403: "rejected the API key", 404: "couldn't find that model or endpoint", 429: "is rate-limiting requests"}[status]
		if reason == "" {
			reason = fmt.Sprintf("returned HTTP %d", status)
		}
		if msg := strings.Trim(rawString(asObject(value["error"]), "message"), jsWhitespace); err == nil && msg != "" {
			return nil, textGeneratorError(api.label + " " + reason + ": " + utf16Prefix(msg, 300))
		}
		return nil, textGeneratorError(api.label + " " + reason + ".")
	}
	if err == nil {
		if v, ok := decodeStoredShape(storageContracts.Roots[shape], value, ""); ok {
			return asObject(v), nil
		}
	}
	return nil, textGeneratorError(api.label + " returned a reply T3 Code couldn't read.")
}

func (api textAPI) models(parent context.Context) ([]object, error) {
	ctx, cancel := context.WithTimeout(parent, 25*time.Second)
	defer cancel()
	rows := []object{}
	positions := map[string]int{}
	after := ""
	anthropic := api.kind == "anthropic"
	for range 10 {
		path, shape, name := "/models", "OpenAIModelList", "name"
		if anthropic {
			path, shape, name = "/models?limit=1000", "AnthropicModelPage", "display_name"
			if after != "" {
				path += "&after_id=" + url.QueryEscape(after)
			}
		}
		result, err := api.request(ctx, path, shape, nil)
		if err != nil {
			return nil, err
		}
		for _, row := range providerRows(result["data"]) {
			id := strings.Trim(rawString(row, "id"), jsWhitespace)
			if id == "" {
				continue
			}
			label := strings.Trim(rawString(row, name), jsWhitespace)
			if label == "" {
				label = id
			}
			m := object{"id": id, "name": label}
			if i, ok := positions[id]; ok && anthropic {
				rows[i] = m
			} else {
				positions[id] = len(rows)
				rows = append(rows, m)
			}
		}
		next := rawString(result, "last_id")
		if !anthropic || result["has_more"] != true || next == "" || next == after {
			break
		}
		after = next
	}
	order := collate.New(language.AmericanEnglish)
	slices.SortStableFunc(rows, func(a, b object) int { return order.CompareString(rawString(a, "id"), rawString(b, "id")) })
	return rows, nil
}

func (api textAPI) testModel(parent context.Context, model string) error {
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	body := object{"model": model, "messages": []object{{"role": "user", "content": "Reply with OK."}}}
	path, shape := "/chat/completions", "ChatCompletion"
	if api.kind == "anthropic" {
		path, shape = "/messages", "AnthropicMessage"
		body["max_tokens"] = 8192
	}
	reply, err := api.request(ctx, path, shape, body)
	if err != nil {
		return err
	}
	var text string
	limit := false
	if api.kind == "anthropic" {
		limit = reply["stop_reason"] == "max_tokens"
		var b strings.Builder
		for _, block := range providerRows(reply["content"]) {
			if block["type"] == "text" {
				b.WriteString(rawString(block, "text"))
			}
		}
		text = b.String()
	} else if choices := providerRows(reply["choices"]); len(choices) > 0 {
		limit = choices[0]["finish_reason"] == "length"
		text = rawString(asObject(choices[0]["message"]), "content")
	}
	if limit {
		return textGeneratorError(api.label + " reached its output limit.")
	}
	if strings.Trim(text, jsWhitespace) == "" {
		return textGeneratorError(api.label + " returned no text.")
	}
	return nil
}
