package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type cloneProgress struct {
	stage           string
	percent, detail any
}

var clonePercent = regexp.MustCompile(`(?s):\s+(\d+)%\s+\(\d+/\d+\)(.*)$`)

func parseCloneProgress(line string) (cloneProgress, bool) {
	for _, item := range []struct{ prefix, stage string }{
		{"remote: Enumerating objects", "counting"}, {"remote: Counting objects", "counting"}, {"remote: Compressing objects", "counting"}, {"Receiving objects", "receiving"}, {"Resolving deltas", "resolving"}, {"Updating files", "checkout"}, {"Checking out files", "checkout"}, {"Filtering content", "checkout"},
	} {
		if !strings.HasPrefix(line, item.prefix) {
			continue
		}
		p := cloneProgress{stage: item.stage}
		if m := clonePercent.FindStringSubmatch(line); m != nil {
			tail := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(m[2]), ", done."))
			if tail == "" || strings.HasPrefix(tail, ",") {
				if n, err := strconv.ParseFloat(m[1], 64); err == nil {
					p.percent = int(min(100, n))
				}
				if detail := strings.TrimSpace(strings.TrimPrefix(tail, ",")); detail != "" && detail != "done." {
					p.detail = clampProgressText(detail, 200)
				}
			}
		}
		return p, true
	}
	return cloneProgress{}, false
}

func clampProgressText(value string, limit int) string {
	if jsLength(value) <= limit {
		return value
	}
	return utf16Prefix(value, limit-1) + "…"
}

func watchCloneLFS(ctx context.Context, dest string, t *cloneDiagnostics) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var previous int64
	dir := filepath.Join(dest, ".git", "lfs", "incomplete")
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			entries, _ := os.ReadDir(dir)
			var size int64
			for _, e := range entries {
				info, err := os.Stat(filepath.Join(dir, e.Name()))
				if err != nil {
					size = 0
					break
				}
				size += info.Size()
			}
			if size > 0 && size != previous {
				var percent any
				if n := t.filter.Load(); n > 0 {
					percent = int(n - 1)
				}
				amount := fmt.Sprintf("%.1f MiB", float64(size)/(1<<20))
				if size >= 1<<30 {
					amount = fmt.Sprintf("%.2f GiB", float64(size)/(1<<30))
				}
				t.onProgress(cloneProgress{"checkout", percent, "Downloading Git LFS objects: " + amount + " in progress"})
			}
			previous = size
		}
	}
}
