package server

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type DesktopBootstrap struct {
	Mode                                                                                string
	Host, T3Home, DesktopBootstrapToken, DesktopBootstrapSecret, DesktopReadinessSecret *string
	Port, TailscaleServePort                                                            *int
	NoBrowser, TailscaleServeEnabled                                                    *bool
}

func ReadDesktopBootstrap(ctx context.Context, fd int) (*DesktopBootstrap, error) {
	if fd < 0 {
		return nil, nil
	}
	f := launcherFile(fd, "desktop-bootstrap", false)
	if f == nil {
		return nil, nil
	}
	defer f.Close()
	type result struct {
		line    string
		err     error
		present bool
	}
	done := make(chan result, 1)
	go func() {
		s := bufio.NewScanner(f)
		s.Buffer(make([]byte, 4096), 4<<20)
		if s.Scan() {
			done <- result{line: s.Text(), present: true}
		} else {
			done <- result{err: s.Err()}
		}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(time.Second):
		return nil, nil
	case r := <-done:
		if r.err != nil {
			return nil, fmt.Errorf("Failed to read bootstrap envelope from file descriptor %d.", fd)
		}
		if !r.present {
			return nil, nil
		}
		var b DesktopBootstrap
		var fields object
		bad := fmt.Errorf("Failed to decode bootstrap envelope from file descriptor %d.", fd)
		if json.Unmarshal([]byte(r.line), &fields) != nil {
			return nil, bad
		}
		// Only exact schema keys are accepted. encoding/json's struct decoder folds case.
		assignString := func(key string) *string {
			value, ok := fields[key].(string)
			if !ok {
				return nil
			}
			return &value
		}
		assignBool := func(key string) *bool {
			value, ok := fields[key].(bool)
			if !ok {
				return nil
			}
			return &value
		}
		assignPort := func(key string) *int {
			value, ok := fields[key].(float64)
			if !ok || !safeInteger(value) || value < 1 || value > 65535 {
				return nil
			}
			port := int(value)
			return &port
		}
		b.Mode, b.Host, b.T3Home = rawString(fields, "mode"), assignString("host"), assignString("t3Home")
		b.NoBrowser, b.TailscaleServeEnabled = assignBool("noBrowser"), assignBool("tailscaleServeEnabled")
		b.Port, b.TailscaleServePort = assignPort("port"), assignPort("tailscaleServePort")
		b.DesktopBootstrapToken = assignString("desktopBootstrapToken")
		b.DesktopBootstrapSecret, b.DesktopReadinessSecret = assignString("desktopBootstrapSecret"), assignString("desktopReadinessSecret")
		if b.Mode != "desktop" || b.Host == nil || b.NoBrowser == nil || b.Port == nil || b.TailscaleServePort == nil || b.TailscaleServeEnabled == nil || b.DesktopBootstrapToken == nil {
			return nil, bad
		}
		for _, key := range []string{"t3Home", "desktopBootstrapSecret", "desktopReadinessSecret", "resourceMonitorPath", "otlpTracesUrl", "otlpMetricsUrl", "otlpLogsUrl"} {
			if v, ok := fields[key]; ok {
				val, ok := v.(string)
				if !ok || key == "resourceMonitorPath" && strings.TrimSpace(val) == "" {
					return nil, bad
				}
			}
		}
		for _, key := range []string{"desktopAppUpdate", "shellEnvironmentPrepared"} {
			if v, ok := fields[key]; ok {
				if _, ok := v.(bool); !ok {
					return nil, bad
				}
			}
		}
		for _, key := range []string{"desktopTelemetryFd", "desktopTelemetryControlFd", "desktopBrowserFd", "desktopBrowserControlFd"} {
			if v, ok := fields[key]; ok {
				n, ok := v.(float64)
				if !ok || !safeInteger(n) || n <= 0 {
					return nil, bad
				}
			}
		}
		return &b, nil
	}
}

func desktopMAC(key, value string) string {
	m := hmac.New(sha256.New, []byte(key))
	m.Write([]byte(value))
	return hex.EncodeToString(m.Sum(nil))
}
func (s *Server) acceptDesktopToken(input string) bool {
	b := s.Desktop
	if b == nil || input == "" {
		return false
	}
	if b.DesktopBootstrapSecret != nil {
		window := time.Now().UnixMilli() / (12 * 60 * 60 * 1000)
		for _, idx := range []int64{window - 1, window, window + 1} {
			want := desktopMAC(*b.DesktopBootstrapSecret, "t3-desktop-bootstrap:"+strconv.FormatInt(idx, 10))
			if hmac.Equal([]byte(want), []byte(input)) {
				return true
			}
		}
		return false
	}
	at, _ := time.Parse(time.RFC3339Nano, s.started)
	return time.Since(at) < 24*time.Hour && hmac.Equal([]byte(input), []byte(*b.DesktopBootstrapToken))
}

var exactLauncherVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-((0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(\.(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*))?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)

func validLauncherContext(m object) bool {
	v := rawString(m, "childVersion")
	p := m["protocol"]
	if p != float64(3) && p != float64(4) || !exactLauncherVersion.MatchString(v) {
		return false
	}
	update, ok := m["update"]
	if !ok {
		return true
	}
	u := asObject(update)
	from, to := rawString(u, "fromVersion"), rawString(u, "targetVersion")
	if strings.TrimSpace(rawString(u, "id")) == "" || !exactLauncherVersion.MatchString(from) || !exactLauncherVersion.MatchString(to) {
		return false
	}
	switch u["status"] {
	case "pending":
		return v == to && strings.TrimSpace(rawString(u, "dbPath")) != ""
	case "committed", "rolled-back", "failed":
		if _, ok := u["reason"]; ok && strings.TrimSpace(rawString(u, "reason")) == "" {
			return false
		}
		if u["status"] == "committed" {
			return v == to
		}
		return v == from
	}
	return false
}
func serviceLauncherChannel(version string) (*os.File, error) {
	raw, ok := os.LookupEnv("T3_SERVICE_LAUNCHER_CONTEXT")
	if !ok {
		return nil, nil
	}
	fd, e := strconv.Atoi(os.Getenv("NODE_CHANNEL_FD"))
	if e != nil || fd < 3 {
		return nil, nil
	}
	f := launcherFile(fd, "service-launcher", true)
	if f == nil {
		return nil, nil
	}
	// Node consumes this variable during startup. Descendants must not mistake a reused fd for their supervisor.
	os.Unsetenv("NODE_CHANNEL_FD")
	var m object
	if json.Unmarshal([]byte(raw), &m) != nil || !validLauncherContext(m) {
		f.Close()
		return nil, errors.New("The service launcher supplied invalid startup context.")
	}
	if rawString(m, "childVersion") != version {
		f.Close()
		return nil, errors.New("The service launcher started a different t3 version.")
	}
	return f, nil
}
func watchLauncher(ctx context.Context, channel *os.File, cancel context.CancelFunc, desktop bool, ppid int) {
	if channel != nil {
		go func() {
			s := bufio.NewScanner(channel)
			for s.Scan() {
				var m object
				if json.Unmarshal(s.Bytes(), &m) == nil && rawString(m, "type") == "stop" {
					cancel()
					return
				}
			}
		}()
	}
	if desktop && runtime.GOOS != "windows" && ppid > 1 {
		go func() {
			for waitStorage(ctx, 2*time.Second) {
				if os.Getppid() != ppid {
					cancel()
					return
				}
			}
		}()
	}
}
