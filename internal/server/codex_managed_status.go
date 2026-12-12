package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os/exec"
	"slices"
	"time"

	"t3go/internal/codex"
)

func (s *Server) probeManagedCodex(ctx context.Context, id string, cfg, base object) {
	base["setup"] = object{"canAuthenticate": true, "canInstall": true}
	shared, home, err := s.managedCodexHomes(id, cfg)
	if err == nil {
		paths := object{"homePath": shared, "shadowHomePath": nil}
		if home != shared {
			paths["shadowHomePath"] = home
		}
		base["runtimePaths"] = paths
	}
	if base["enabled"] != true {
		return
	}
	install := s.managedInstallation(ctx)
	auth := object{"status": "unauthenticated"}
	base["auth"], base["models"] = auth, []object{}
	if install.path == "" {
		base["message"] = "Set up Codex to get started."
		return
	}
	base["installed"], base["version"] = true, install.version
	store := chatAccountStore{s.dir, id}
	a, _ := store.load()
	saved := a.session(str(a.credentials, "activeClientId"))
	if saved == nil {
		base["message"] = "Sign in with ChatGPT to use Codex."
		return
	}
	auth["label"] = "ChatGPT"
	if email := str(saved, "email"); email != "" {
		auth["email"] = email
	}
	if !slices.Contains(arrayField(saved, "scopes"), any("chatgpt.tokens.use.direct")) {
		base["message"] = "Signed in with ChatGPT, but token sharing is disabled. Sign in again and enable token sharing, or use another provider."
		return
	}
	auth["status"], auth["profileId"], auth["subscriptionSharing"] = "authenticated", saved["clientId"], true
	usage := object{"checkedAt": base["checkedAt"], "windows": []object{}, "unavailable": object{"reason": "unsupported", "message": "ChatGPT tracks subscription usage across connected apps. Open Usage settings with the account you connected to Codex."}, "externalUsage": object{"label": "ChatGPT usage", "url": "https://chatgpt.com/#settings/Usage"}}
	base["message"], base["usageLimits"] = "Could not check Codex right now. Retry, or reconnect in provider settings.", usage
	ctrl, err := s.chatController(id, "models")
	if err != nil {
		return
	}
	profile := chatProfile(saved)
	probe := codex.Discover(ctx, s.UpstreamVersion, true, nil, func(ctx context.Context) (*exec.Cmd, error) { return s.codexCommand(ctx, id) })
	creds, err := ctrl.access(ctx, profile)
	if err != nil {
		return
	}
	models, err := managedChatModels(ctx, str(creds, "accessToken"), providerRows(probe["models"]))
	if err != nil {
		return
	}
	auth["type"] = "chatgpt"
	delete(base, "message")
	maps.Copy(base, probe)
	usage["checkedAt"] = base["checkedAt"]
	base["models"], base["auth"], base["usageLimits"] = models, auth, usage
	base["slashCommands"] = slices.DeleteFunc(slices.Clone(providerRows(base["slashCommands"])), func(cmd object) bool { return cmd["name"] == "feedback" })
}

func managedChatModels(ctx context.Context, token string, native []object) ([]object, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", chatResource+"/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := chatHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	var catalog struct {
		Models []struct {
			Slug       string `json:"slug"`
			Name       string `json:"display_name"`
			Visibility string `json:"visibility"`
			Default    string `json:"default_reasoning_level"`
			Efforts    []struct {
				Effort string `json:"effort"`
			} `json:"supported_reasoning_levels"`
		} `json:"models"`
	}
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&catalog) != nil || catalog.Models == nil {
		return nil, errors.New("Could not read the ChatGPT model catalog.")
	}
	result := []object{}
	for _, m := range catalog.Models {
		if m.Slug == "" || m.Name == "" || m.Visibility == "" {
			return nil, errors.New("Invalid ChatGPT model catalog.")
		}
		if m.Visibility != "list" {
			continue
		}
		row := object{"capabilities": nil}
		if i := slices.IndexFunc(native, func(n object) bool { return n["slug"] == m.Slug }); i >= 0 {
			row = maps.Clone(native[i])
		}
		if row["capabilities"] == nil && m.Default != "" && m.Efforts != nil {
			efforts := make([]any, 0, len(m.Efforts))
			for _, level := range m.Efforts {
				efforts = append(efforts, object{"reasoningEffort": level.Effort})
			}
			row["capabilities"] = codex.DiscoveryModel(object{"model": m.Slug, "defaultReasoningEffort": m.Default, "supportedReasoningEfforts": efforts}, "")["capabilities"]
		}
		row["name"], row["slug"], row["isCustom"] = m.Name, m.Slug, false
		result = append(result, row)
	}
	return result, nil
}
