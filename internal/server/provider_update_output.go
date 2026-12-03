package server

import (
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

type providerUpdateOutput struct {
	cappedOutput
	partial  string
	progress *atomic.Pointer[string]
}

func (o *providerUpdateOutput) Write(data []byte) (int, error) {
	n, err := o.cappedOutput.Write(data)
	chunk := o.partial + string(data)
	start := 0
	for i, r := range chunk {
		if r != '\r' && r != '\n' {
			continue
		}
		line := strings.Join(strings.Fields(setupTerminalControl.ReplaceAllString(chunk[start:i], "")), " ")
		if line != "" {
			if jsLength(line) > 200 {
				line = utf16Prefix(line, 199) + "…"
			}
			o.progress.Store(&line)
		}
		start = i + 1
	}
	o.partial = chunk[max(start, len(chunk)-4096):]
	return n, err
}

func runProviderInstaller(cmd *exec.Cmd, running func(string)) (any, string) {
	var progress atomic.Pointer[string]
	stdout := providerUpdateOutput{cappedOutput: cappedOutput{limit: 10000}, progress: &progress}
	stderr := providerUpdateOutput{cappedOutput: cappedOutput{limit: 10000}, progress: &progress}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	done := make(chan error, 1)
	go func() { done <- cmd.Run() }()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			if line := progress.Swap(nil); line != nil {
				running(*line)
			}
		case err := <-done:
			var streams []string
			for _, stream := range []string{stderr.b.String(), stdout.b.String()} {
				if text := strings.TrimSpace(stream); text != "" {
					streams = append(streams, text)
				}
			}
			var output any
			if len(streams) > 0 {
				output = utf16Prefix(strings.Join(streams, "\n\n"), 10000)
			}
			if err == nil {
				return output, ""
			}
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				return output, providerUpdateFailure(exit.ExitCode(), streams)
			}
			return output, err.Error()
		}
	}
}

func providerUpdateFailure(code int, streams []string) string {
	summary := fmt.Sprintf("Update command exited with code %d", code)
	var fallback string
	for _, stream := range streams {
		lines := strings.FieldsFunc(stream, func(r rune) bool { return r == '\n' || r == '\r' })
		for _, line := range slices.Backward(lines) {
			line = strings.Join(strings.Fields(line), " ")
			if line == "" {
				continue
			}
			if fallback == "" {
				fallback = line
			}
			if lower := strings.ToLower(line); strings.Contains(lower, "error") || strings.Contains(lower, "fail") {
				return summary + ": " + utf16Prefix(line, 200)
			}
		}
	}
	if fallback != "" {
		return summary + ": " + utf16Prefix(fallback, 200)
	}
	return summary + "."
}
