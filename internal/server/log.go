package server

import (
	"fmt"
	"log/slog"
	"os"
	"strings"
)

func serverLogger(value string) (*slog.Logger, error) {
	var level slog.Level
	switch value {
	case "all", "trace", "debug":
		level = slog.LevelDebug
	case "info":
		level = slog.LevelInfo
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	case "fatal", "none":
		return slog.New(slog.DiscardHandler), nil
	default:
		return nil, fmt.Errorf("invalid --log-level %q (expected %s)", value, strings.Join(cliLogLevels, ", "))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})), nil
}
