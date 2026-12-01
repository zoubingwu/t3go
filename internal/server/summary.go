package server

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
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

func traceRound(v float64) float64 {
	n := math.Floor(v)
	if v-n >= 0.5 {
		return n + 1
	}
	return n
}
func formatMS(ms float64) string {
	if n := traceRound(ms); n < 1000 {
		if n == 0 {
			return "0ms"
		}
		return jsJSON(n) + "ms"
	}
	return jsJSON(traceRound(ms/100)/10) + "s"
}
func traceFixed1(v float64) string {
	if v >= 1e21 {
		return jsJSON(v)
	}
	return new(big.Rat).SetFloat64(v).FloatString(1)
}
func traceSummary(out io.Writer, file string, window *traceWindow, limit, backups int) error {
	byName := map[string]*spanStats{}
	var stats []*spanStats
	skipped, total := 0, 0
	var first, last float64
	var firstDate, lastDate int64
	add := func(line []byte) {
		if len(bytes.Trim(line, jsWhitespace)) == 0 {
			return
		}
		s, end, ok := decodeSummarySpan(line)
		if !ok {
			skipped++
			return
		}
		if !window.includes(end) {
			return
		}
		if total == 0 {
			first, last = end.ms, end.ms
			firstDate, lastDate = end.printed, end.printed
		}
		first, last = min(first, end.ms), max(last, end.ms)
		firstDate, lastDate = min(firstDate, end.printed), max(lastDate, end.printed)
		total++
		st := byName[*s.Name]
		if st == nil {
			st = &spanStats{name: *s.Name}
			byName[st.name] = st
			stats = append(stats, st)
		}
		st.ms = append(st.ms, *s.Duration)
		if s.Exit.Tag == "Interrupted" || s.Attributes["effect.fiber.interrupted"] == true || s.Status.Message == "Interrupted" {
			st.interrupts++
		}
		if s.Exit.Tag == "Failure" || s.Status.Code == "2" {
			st.failed++
		}
	}
	for i := max(0, backups); i >= 0; i-- {
		name := file
		if i > 0 {
			name = fmt.Sprintf("%s.%d", file, i)
		}
		if _, err := streamTraceFile(name, add); err != nil {
			return fmt.Errorf("Failed to read local trace file '%s'.", name)
		}
	}
	skip := ""
	if skipped == 1 {
		skip = "Skipped 1 line that is not a span."
	} else if skipped > 1 {
		skip = fmt.Sprintf("Skipped %d lines that are not spans.", skipped)
	}
	if total == 0 {
		suffix := ""
		if window != nil {
			suffix = " in that window"
		}
		fmt.Fprintf(out, "No spans found in %s or its rotated files%s.", file, suffix)
		if skip != "" {
			fmt.Fprint(out, " ", skip)
		}
		fmt.Fprintln(out)
		return nil
	}
	minutes := (last - first) / 60_000
	plural := "spans"
	if total == 1 {
		plural = "span"
	}
	fmt.Fprintf(out, "%d %s ended from %s to %s (%s min).\n", total, plural, iso(time.UnixMilli(firstDate)), iso(time.UnixMilli(lastDate)), strings.TrimSuffix(traceFixed1(minutes), ".0"))
	if skip != "" {
		fmt.Fprintln(out, skip)
	}
	fmt.Fprintln(out)
	order := collate.New(language.AmericanEnglish)
	slices.SortStableFunc(stats, func(a, b *spanStats) int {
		if len(a.ms) != len(b.ms) {
			return len(b.ms) - len(a.ms)
		}
		return order.CompareString(a.name, b.name)
	})
	rows := [][]string{{"span", "count", "/min", "p50", "p90", "max", "interrupted", "failed"}}
	for _, v := range stats[:min(limit, len(stats))] {
		slices.Sort(v.ms)
		n := len(v.ms)
		rate := "-"
		if minutes > 0 {
			r := float64(n) / minutes
			rate = traceFixed1(r)
			if r < 0.1 {
				rate = "<0.1"
			}
		}
		rows = append(rows, []string{v.name, strconv.Itoa(n), rate, formatMS(v.ms[(n-1)/2]), formatMS(v.ms[(9*n-1)/10]), formatMS(v.ms[n-1]), strconv.Itoa(v.interrupts), strconv.Itoa(v.failed)})
	}
	widths := make([]int, len(rows[0]))
	for _, row := range rows {
		for i, cell := range row {
			widths[i] = max(widths[i], jsLength(cell))
		}
	}
	for _, row := range rows {
		for i, cell := range row {
			pad := strings.Repeat(" ", widths[i]-jsLength(cell))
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
