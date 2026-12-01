package server

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type spanStats struct {
	name               string
	ms                 []float64
	interrupts, failed int
}
type localSpan struct {
	Name     *string
	Duration *float64 `json:"durationMs"`
	End      string   `json:"endTimeUnixNano"`
	Exit     struct {
		Tag   string `json:"_tag"`
		Cause string `json:"cause"`
	}
	Status     struct{ Code, Message string }
	Attributes map[string]any
}

func formatMS(ms float64) string {
	if math.Round(ms) < 1000 {
		return fmt.Sprintf("%.0fms", math.Round(ms))
	}
	return strconv.FormatFloat(math.Round(ms/100)/10, 'f', -1, 64) + "s"
}
func TraceSummary(out io.Writer, base, since string, limit int) error {
	if limit <= 0 {
		return errors.New("limit must be positive")
	}
	var cutoff int64
	if since != "" {
		duration, e := time.ParseDuration(since)
		if e != nil || duration < 0 {
			return fmt.Errorf("invalid time window %q", since)
		}
		cutoff = time.Now().Add(-duration).UnixNano()
	}
	file := os.Getenv("T3CODE_TRACE_FILE")
	if file == "" {
		file = filepath.Join(base, "userdata", "logs", "server.trace.ndjson")
	}
	byName := map[string]*spanStats{}
	skipped, total := 0, 0
	var first, last int64
	for i := envNumber("T3CODE_TRACE_MAX_FILES", 10); i >= 0; i-- {
		name := file
		if i > 0 {
			name = fmt.Sprintf("%s.%d", file, i)
		}
		f, e := os.Open(name)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return e
		}
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 64<<10), 16<<20)
		for scanner.Scan() {
			if len(strings.TrimSpace(scanner.Text())) == 0 {
				continue
			}
			var s localSpan
			if json.Unmarshal(scanner.Bytes(), &s) != nil || s.Name == nil || s.Duration == nil {
				skipped++
				continue
			}
			end, e := strconv.ParseInt(s.End, 10, 64)
			if e != nil {
				skipped++
				continue
			}
			if since != "" && end < cutoff {
				continue
			}
			if total == 0 || end < first {
				first = end
			}
			if total == 0 || end > last {
				last = end
			}
			total++
			st := byName[*s.Name]
			if st == nil {
				st = &spanStats{name: *s.Name}
				byName[*s.Name] = st
			}
			st.ms = append(st.ms, *s.Duration)
			if s.Exit.Tag == "Interrupted" || s.Attributes["effect.fiber.interrupted"] == true || s.Status.Message == "Interrupted" {
				st.interrupts++
			}
			if s.Exit.Tag == "Failure" || s.Status.Code == "2" {
				st.failed++
			}
		}
		e = errors.Join(scanner.Err(), f.Close())
		if e != nil {
			return e
		}
	}
	skip := ""
	if skipped == 1 {
		skip = "Skipped 1 line that is not a span."
	} else if skipped > 1 {
		skip = fmt.Sprintf("Skipped %d lines that are not spans.", skipped)
	}
	if total == 0 {
		window := ""
		if since != "" {
			window = " in that window"
		}
		fmt.Fprintf(out, "No spans found in %s or its rotated files%s.", file, window)
		if skip != "" {
			fmt.Fprint(out, " ", skip)
		}
		fmt.Fprintln(out)
		return nil
	}
	minutes := float64(last-first) / float64(time.Minute)
	plural := "spans"
	if total == 1 {
		plural = "span"
	}
	fmt.Fprintf(out, "%d %s ended from %s to %s (%s min).\n", total, plural, iso(time.Unix(0, first)), iso(time.Unix(0, last)), strings.TrimSuffix(fmt.Sprintf("%.1f", minutes), ".0"))
	if skip != "" {
		fmt.Fprintln(out, skip)
	}
	fmt.Fprintln(out)
	stats := make([]*spanStats, 0, len(byName))
	for _, stat := range byName {
		stats = append(stats, stat)
	}
	slices.SortFunc(stats, func(a, b *spanStats) int {
		if len(a.ms) != len(b.ms) {
			return len(b.ms) - len(a.ms)
		}
		return strings.Compare(a.name, b.name)
	})
	rows := [][]string{{"span", "count", "/min", "p50", "p90", "max", "interrupted", "failed"}}
	for _, v := range stats[:min(limit, len(stats))] {
		slices.Sort(v.ms)
		n := len(v.ms)
		rate := "-"
		if minutes > 0 {
			r := float64(n) / minutes
			rate = fmt.Sprintf("%.1f", r)
			if r < 0.1 {
				rate = "<0.1"
			}
		}
		rows = append(rows, []string{v.name, strconv.Itoa(n), rate, formatMS(v.ms[(n-1)/2]), formatMS(v.ms[(9*n-1)/10]), formatMS(v.ms[n-1]), strconv.Itoa(v.interrupts), strconv.Itoa(v.failed)})
	}
	widths := make([]int, len(rows[0]))
	for _, row := range rows {
		for i, cell := range row {
			widths[i] = max(widths[i], utf8.RuneCountInString(cell))
		}
	}
	for _, row := range rows {
		for i, cell := range row {
			pad := strings.Repeat(" ", widths[i]-utf8.RuneCountInString(cell))
			if i == 0 {
				fmt.Fprint(out, cell, pad)
			} else {
				fmt.Fprint(out, "  ", pad, cell)
			}
		}
		fmt.Fprintln(out)
	}
	if n := len(stats) - limit; n > 0 {
		names := "names"
		if n == 1 {
			names = "name"
		}
		fmt.Fprintf(out, "\n%d more span %s. Use --limit to show more.\n", n, names)
	}
	return nil
}
