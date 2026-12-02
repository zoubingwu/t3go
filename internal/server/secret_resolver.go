package server

import (
	"context"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

const opPart = `[A-Za-z0-9._-](?:[A-Za-z0-9 ._-]*[A-Za-z0-9._-])?`

var (
	opAccount   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,252}$`)
	opReference = regexp.MustCompile(`^op://` + opPart + `(?:/` + opPart + `){2,3}(?:\?[a-z-]+=[A-Za-z0-9_-]+)?$`)
)

type cachedSecret struct{ account, value string }

type secretResolver struct {
	access chan struct{}
	values sync.Map
}

func secretLabel(providers, ref object) string {
	id := rawString(ref, "provider")
	if label := strings.Trim(rawString(asObject(providers[id]), "label"), jsWhitespace); label != "" {
		return label
	}
	return id
}

func (r *secretResolver) read(ctx context.Context, providers, ref object, fresh bool) string {
	id, path := rawString(ref, "provider"), rawString(ref, "reference")
	entry := asObject(providers[id])
	account := rawString(asObject(entry["config"]), "account")
	if entry["kind"] != "one_password" || !opAccount.MatchString(account) || len(path) > 1024 || !opReference.MatchString(path) {
		return ""
	}
	key := [2]string{id, path}
	cached := func() (string, bool) {
		entry, ok := r.values.Load(key)
		if !ok || entry.(cachedSecret).account != account {
			return "", false
		}
		return entry.(cachedSecret).value, true
	}
	if value, ok := cached(); ok && !fresh {
		return value
	}
	select {
	case r.access <- struct{}{}:
		defer func() { <-r.access }()
	case <-ctx.Done():
		return ""
	}
	old, hit := cached()
	if hit && !fresh {
		return old
	}

	probe, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probe, "op", "--cache=false", "read", "--account="+account, "--no-newline", path)
	isolateWorktreeProcess(cmd)
	out, diag := cappedOutput{limit: 8 << 20}, cappedOutput{limit: 8 << 20}
	cmd.Stdout, cmd.Stderr = &out, &diag
	value := ""
	if err := cmd.Run(); err == nil && !out.truncated && !diag.truncated && strings.Trim(out.b.String(), jsWhitespace) != "" {
		value = out.b.String()
	}
	if ctx.Err() == nil && (!fresh || value != "" || !hit) {
		r.values.Store(key, cachedSecret{account, value})
	}
	return value
}

func (s *Server) checkSecretSource(ctx context.Context, ref object) object {
	s.hostFiles.RLock()
	raw, _ := readSettingsData(s.settingsPath())
	s.hostFiles.RUnlock()
	providers := asObject(raw["secretProviders"])
	if s.secrets.read(ctx, providers, ref, true) != "" {
		return object{"_tag": "Resolved"}
	}
	return object{"_tag": "Failed", "detail": `Could not read this secret from "` + secretLabel(providers, ref) + `". Check the provider's settings and that its store is unlocked.`}
}

func (s *Server) reloadSettingsSecrets(ctx context.Context) {
	select {
	case s.secrets.access <- struct{}{}:
		defer func() { <-s.secrets.access }()
	case <-ctx.Done():
		return
	}
	s.hostFiles.RLock()
	raw, err := readSettingsData(s.settingsPath())
	s.hostFiles.RUnlock()
	if err != nil {
		s.secrets.values.Clear()
		return
	}
	visitServiceSecrets(raw, func(fields object, keys []string) {
		visitSecretFields(fields, keys, func(_ object, _ string, ref object) {
			s.secrets.values.Delete([2]string{rawString(ref, "provider"), rawString(ref, "reference")})
		})
	})
}
