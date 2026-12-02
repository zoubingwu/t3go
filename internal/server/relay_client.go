package server

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

const relayPinnedVersion = "2026.10.4"

var relayVersionPattern = regexp.MustCompile(`\b([0-9]{4})\.([0-9]{1,2})\.([0-9]+)\b`)

type relayVersion [3]int

func parseRelayVersion(text string) (relayVersion, bool) {
	parts := relayVersionPattern.FindStringSubmatch(text)
	var numbers relayVersion
	if parts == nil {
		return numbers, false
	}
	for i, part := range parts[1:] {
		n, err := strconv.Atoi(part)
		if err != nil {
			return numbers, false
		}
		numbers[i] = n
	}
	return numbers, true
}

type relayProbeKey struct {
	path           string
	size, modified int64
}

func (s *Server) relayCandidate(ctx context.Context, path, source string) object {
	file, err := os.Stat(path)
	if err != nil || !file.Mode().IsRegular() || runtime.GOOS != "windows" && file.Mode().Perm()&0111 == 0 {
		return nil
	}
	key := relayProbeKey{path, file.Size(), file.ModTime().UnixMilli()}
	version, _ := s.relayProbes.get(ctx, key, 16, func() (relayVersion, time.Duration, error) {
		probe, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(probe, path, "version")
		cmd.WaitDelay = 100 * time.Millisecond
		raw, err := cmd.Output()
		var exit *exec.ExitError
		if probe.Err() != nil || err != nil && !errors.As(err, &exit) {
			return relayVersion{}, 0, err
		}
		value, ok := parseRelayVersion(string(raw))
		if !ok {
			return value, 0, nil
		}
		return value, time.Duration(math.MaxInt64), nil
	})
	minimum := relayVersion{2026, 10, 3}
	if slices.Compare(version[:], minimum[:]) < 0 {
		return nil
	}
	return object{"status": "available", "source": source, "executablePath": path, "version": fmt.Sprintf("%d.%d.%d", version[0], version[1], version[2])}
}

func relayPlatform() (platform, arch, binary string) {
	platform, arch, binary = runtime.GOOS, runtime.GOARCH, "cloudflared"
	if platform == "windows" {
		platform, binary = "win32", "cloudflared.exe"
	}
	switch arch {
	case "amd64":
		arch = "x64"
	case "386":
		arch = "ia32"
	case "ppc64le":
		arch = "ppc64"
	}
	return
}

func (s *Server) relayClientStatus(ctx context.Context) object {
	missing := object{"status": "missing", "version": relayPinnedVersion}
	if override := strings.Trim(os.Getenv("T3CODE_CLOUDFLARED_PATH"), jsWhitespace); override != "" {
		if candidate := s.relayCandidate(ctx, override, "override"); candidate != nil {
			return candidate
		}
		return missing
	}
	platform, arch, binary := relayPlatform()
	root := filepath.Join(s.Base, "tools", "cloudflared")
	managed := func(version string) object {
		return s.relayCandidate(ctx, filepath.Join(root, version, platform+"-"+arch, binary), "managed")
	}
	if pinned := managed(relayPinnedVersion); pinned != nil {
		return pinned
	}
	type release struct {
		name    string
		version relayVersion
	}
	var older []release
	pinned, _ := parseRelayVersion(relayPinnedVersion)
	entries, _ := os.ReadDir(root)
	for _, entry := range entries {
		v, ok := parseRelayVersion(entry.Name())
		if ok && slices.Compare(v[:], pinned[:]) < 0 {
			older = append(older, release{entry.Name(), v})
		}
	}
	slices.SortStableFunc(older, func(a, b release) int { return slices.Compare(b.version[:], a.version[:]) })
	for _, entry := range older {
		if candidate := managed(entry.name); candidate != nil {
			return candidate
		}
	}
	pathValue := os.Getenv("PATH")
	if pathValue != "" {
		for _, dir := range strings.Split(pathValue, string(os.PathListSeparator)) {
			if dir == "" && platform != "win32" {
				dir, _ = os.Getwd()
			}
			dir = strings.TrimSuffix(strings.TrimPrefix(strings.Trim(dir, jsWhitespace), `"`), `"`)
			if dir != "" {
				if candidate := s.relayCandidate(ctx, filepath.Join(dir, binary), "path"); candidate != nil {
					return candidate
				}
			}
		}
	}
	if (arch == "arm64" || arch == "x64") && (platform == "linux" || platform == "darwin" || platform == "win32") {
		return missing
	}
	return object{"status": "unsupported", "platform": platform, "arch": arch, "version": relayPinnedVersion}
}
