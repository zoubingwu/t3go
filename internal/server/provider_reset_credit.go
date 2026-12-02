package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/google/uuid"
	"t3go/internal/codex"
)

type creditRedemption struct {
	gate    chan struct{}
	pending string
}

func creditSetupError(id, detail string, cause object) error {
	e := object{"_tag": "ProviderSetupError", "instanceId": id, "operation": "consume-reset-credit", "detail": detail}
	if cause != nil {
		e["cause"] = cause
	}
	return &rpcFailure{e}
}

func creditDriverError(id, driver, detail string, cause object) error {
	return creditSetupError(id, detail, namedCause("ProviderDriverError", fmt.Sprintf("Provider driver '%s' failed to create instance '%s': %s", driver, id, detail), cause))
}

func (s *Server) redeemCodexCredit(ctx context.Context, id string, settings object, home string) (string, error) {
	v, _ := s.credits.LoadOrStore(home, &creditRedemption{gate: make(chan struct{}, 1)})
	account := v.(*creditRedemption)
	select {
	case account.gate <- struct{}{}:
		defer func() { <-account.gate }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if account.pending == "" {
		account.pending = uuid.NewString()
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	const method = "account/rateLimitResetCredit/consume"
	const failed = "Codex could not redeem the reset credit."
	cmd, err := s.configuredCodexProcess(ctx, settings, id, codexAppServerArgs)
	var result object
	if err == nil {
		var client *codex.Client
		client, err = codex.Open(cmd, s.UpstreamVersion, nil)
		if err == nil {
			defer client.Close()
			result, err = client.Call(method, object{"idempotencyKey": account.pending})
		}
	}
	if err != nil {
		var rpc *codex.RequestError
		var cause object
		switch {
		case ctx.Err() == context.DeadlineExceeded:
			cause = namedCause("TimeoutError", "Operation timed out", nil)
		case errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist):
			cfg := asObject(asObject(asObject(settings["providerInstances"])[id])["config"])
			bin := cmp.Or(str(cfg, "binaryPath"), "codex")
			args := codexAppServerArgs(providerArgs(cmp.Or(os.Getenv("T3CODE_CODEX_LAUNCH_ARGS"), str(cfg, "launchArgs"))))
			platform := namedCause("PlatformError", "NotFound: ChildProcess.spawn ("+displayCommand(bin, args)+")", namedCause("Error", "spawn "+bin+" ENOENT", nil))
			cause = namedCause("CodexAppServerSpawnError", "Failed to spawn Codex App Server process for command: "+bin+" app-server", platform)
		case errors.As(err, &rpc):
			_, message, ok := strings.Cut(rpc.Message, ": ")
			if !ok {
				message = rpc.Message
			}
			cause = namedCause("CodexAppServerRequestError", message, object{"code": rpc.Code, "message": message})
		default:
			cause = namedCause("Error", err.Error(), nil)
		}
		return "", creditDriverError(id, "codex", failed, cause)
	}
	outcome := str(result, "outcome")
	switch outcome {
	case "reset", "alreadyRedeemed", "noCredit", "nothingToReset":
		account.pending = ""
		return outcome, nil
	default:
		message := "Expected V2ConsumeAccountRateLimitResetCreditResponse__ConsumeAccountRateLimitResetCreditOutcome"
		if _, ok := result["outcome"]; !ok {
			message = "Missing key"
		}
		cause := namedCause("SchemaError", message+"\n  at [\"outcome\"]", nil)
		return "", creditDriverError(id, "codex", failed, namedCause("CodexAppServerRequestError", "Invalid payload for method '"+method+"' during 'decode-payload'", cause))
	}
}

func (s *Server) refreshAfterCredit(ctx context.Context, id, driver, outcome string) error {
	s.mu.Lock()
	before := str(asObject(s.providers.byID[id]["usageLimits"]), "checkedAt")
	s.mu.Unlock()
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second << (attempt - 1)):
			}
		}
		rows, err := s.refreshProviderRegistry(ctx, object{"instanceId": id}, true)
		if err != nil {
			return err
		}
		if outcome != "reset" {
			return nil
		}
		for _, row := range rows {
			limits := asObject(row["usageLimits"])
			if row["instanceId"] == id && str(limits, "checkedAt") != "" && limits["checkedAt"] != before && asObject(limits["unavailable"])["reason"] != "probeFailed" {
				return nil
			}
		}
	}
	return creditDriverError(id, driver, "The reset was applied, but Codex could not confirm the new limits. Refresh to check.", nil)
}

func (s *Server) consumeResetCredit(ctx context.Context, input object) (object, error) {
	if input["sourceId"] != nil {
		return s.consumeHubCredit(ctx, input)
	}
	settings, err := s.runtimeSettings()
	if err != nil {
		return nil, err
	}
	id := str(input, "instanceId")
	p := configuredProvider(settings, id)
	if p.driver == "" {
		return nil, creditSetupError(id, "Provider instance not found.", nil)
	}
	if !p.enabled {
		return nil, creditSetupError(id, "This provider is disabled.", nil)
	}
	cfg := asObject(asObject(asObject(settings["providerInstances"])[id])["config"])
	outcome := "noCredit"
	switch {
	case p.driver == "codex" && cfg["setupMode"] != "managed":
		home := p.key
		if v := str(cfg, "shadowHomePath"); v != "" {
			home = absDir(expandHome(v))
		}
		outcome, err = s.redeemCodexCredit(ctx, id, settings, home)
	case p.driver == "claudeAgent":
		// A provider without a reported eligible grant returns noCredit and refreshes.
	default:
		return nil, creditSetupError(id, "This provider does not bank reset credits.", nil)
	}
	if err == nil {
		err = s.refreshAfterCredit(ctx, id, p.driver, outcome)
	}
	return object{"outcome": outcome}, err
}
