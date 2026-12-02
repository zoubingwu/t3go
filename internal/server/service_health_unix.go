//go:build !windows

package server

import (
	"context"
	"os"
	"runtime"
	"strconv"
	"strings"
)

func decodeServiceUnit(raw []byte) string { return string(raw) }

func serviceProblems(ctx context.Context, _ string) []string {
	var problems []string
	uid := strconv.Itoa(os.Getuid())
	if runtime.GOOS == "darwin" {
		const label = "com.t3tools.t3code.service"
		domain := "gui/" + uid
		disabled, ok := serviceProbe(ctx, "launchctl", "print-disabled", domain)
		if ok && (strings.Contains(disabled, `"`+label+`" => disabled`) || strings.Contains(disabled, `"`+label+`" => true`)) {
			problems = append(problems, "service-disabled")
		}
		if _, loaded := serviceProbe(ctx, "launchctl", "print", domain+"/"+label); !loaded {
			problems = append(problems, "service-stopped")
		}
		return problems
	}
	_, manager := serviceProbe(ctx, "systemctl", "--user", "show-environment")
	if !manager {
		problems = append(problems, "user-manager-unavailable")
	}
	linger, ok := serviceProbe(ctx, "loginctl", "show-user", uid, "--property=Linger", "--value")
	switch {
	case ok && linger == "yes":
	case ok && linger == "no":
		problems = append(problems, "linger-disabled")
	default:
		problems = append(problems, "linger-unavailable")
	}
	if manager {
		if state, ok := serviceProbe(ctx, "systemctl", "--user", "is-enabled", "t3code.service"); !ok || state != "enabled" {
			problems = append(problems, "service-disabled")
		}
		if _, ok := serviceProbe(ctx, "systemctl", "--user", "is-active", "t3code.service"); !ok {
			problems = append(problems, "service-stopped")
		}
	}
	return problems
}
