package server

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

func option(value any) object {
	if value == nil {
		return object{"_tag": "None"}
	}
	return object{"_tag": "Some", "value": value}
}
func recordTime(nanos string) string {
	n, e := strconv.ParseInt(nanos, 10, 64)
	if e != nil {
		return ""
	}
	return iso(time.Unix(0, n))
}

type diagnosticRecord struct {
	localSpan
	TraceID, SpanID, StartTimeUnixNano string
	Events                             []struct {
		Name, TimeUnixNano string
		Attributes         object
	}
}
type occurrence struct {
	Name     string  `json:"name"`
	TraceID  string  `json:"traceId"`
	SpanID   string  `json:"spanId"`
	EndedAt  string  `json:"endedAt"`
	Duration float64 `json:"durationMs"`
	Cause    string  `json:"cause,omitempty"`
}
type rank struct {
	Name     string  `json:"name"`
	Count    int     `json:"count"`
	Failures int     `json:"failureCount"`
	Total    float64 `json:"totalDurationMs"`
	Max      float64 `json:"maxDurationMs"`
	Average  float64 `json:"averageDurationMs"`
}
type failureRank struct {
	Name    string `json:"name"`
	Cause   string `json:"cause"`
	Count   int    `json:"count"`
	Last    string `json:"lastSeenAt"`
	TraceID string `json:"traceId"`
	SpanID  string `json:"spanId"`
}

func ranked[T any](items []T, limit int, order func(T, T) int) []T {
	slices.SortStableFunc(items, order)
	return items[:min(limit, len(items))]
}

type diagnostics struct {
	records, invalid, failed, interrupted, slow int
	first, last                                 string
	ranks                                       map[string]*rank
	failures                                    map[[2]string]*failureRank
	levels                                      map[string]int
	slowest, latest                             []occurrence
	logs                                        []object
	rankOrder                                   []*rank
	failureOrder                                []*failureRank
}

func (d *diagnostics) add(line []byte) {
	if len(bytes.TrimSpace(line)) == 0 {
		return
	}
	var r diagnosticRecord
	if json.Unmarshal(line, &r) != nil || r.Name == nil || strings.TrimSpace(*r.Name) == "" || r.Duration == nil || r.TraceID == "" || r.SpanID == "" {
		d.invalid++
		return
	}
	end := recordTime(r.End)
	if end == "" {
		d.invalid++
		return
	}
	start := recordTime(r.StartTimeUnixNano)
	if start != "" && (d.first == "" || start < d.first) {
		d.first = start
	}
	d.last = max(d.last, end)
	d.records++
	item := occurrence{Name: *r.Name, TraceID: r.TraceID, SpanID: r.SpanID, Duration: *r.Duration, EndedAt: end}
	d.slowest = ranked(append(d.slowest, item), 10, func(a, b occurrence) int { return cmp.Compare(b.Duration, a.Duration) })
	stats := d.ranks[item.Name]
	if stats == nil {
		stats = &rank{Name: item.Name}
		d.ranks[item.Name] = stats
		d.rankOrder = append(d.rankOrder, stats)
	}
	stats.Count++
	stats.Total += item.Duration
	stats.Max = max(stats.Max, item.Duration)
	stats.Average = stats.Total / float64(stats.Count)
	if item.Duration >= 1000 {
		d.slow++
	}
	if r.Exit.Tag == "Interrupted" || r.Status.Message == "Interrupted" || r.Attributes["effect.fiber.interrupted"] == true {
		d.interrupted++
	}
	if r.Exit.Tag == "Failure" || r.Status.Code == "2" {
		d.failed++
		stats.Failures++
		cause := strings.TrimSpace(r.Status.Message)
		if r.Exit.Tag == "Failure" {
			cause = strings.TrimSpace(r.Exit.Cause)
		}
		if cause == "" {
			cause = "Failure"
		}
		item.Cause = cause
		d.latest = ranked(append(d.latest, item), 20, func(a, b occurrence) int { return cmp.Compare(b.EndedAt, a.EndedAt) })
		key := [2]string{item.Name, cause}
		failure := d.failures[key]
		if failure == nil {
			failure = &failureRank{Name: item.Name, Cause: cause}
			d.failures[key] = failure
			d.failureOrder = append(d.failureOrder, failure)
		}
		failure.Count++
		if end > failure.Last {
			failure.Last = end
			failure.TraceID = r.TraceID
			failure.SpanID = r.SpanID
		}
	}
	for _, ev := range r.Events {
		level := str(ev.Attributes, "effect.logLevel")
		if level == "" {
			continue
		}
		d.levels[level]++
		if !slices.Contains([]string{"warn", "warning", "error", "fatal"}, strings.ToLower(level)) {
			continue
		}
		seen := recordTime(ev.TimeUnixNano)
		if seen == "" {
			seen = end
		}
		msg := strings.TrimSpace(ev.Name)
		if msg == "" {
			msg = "Log event"
		}
		row := object{"spanName": item.Name, "traceId": item.TraceID, "spanId": item.SpanID, "seenAt": seen, "level": level, "message": msg}
		d.logs = ranked(append(d.logs, row), 20, func(a, b object) int { return cmp.Compare(str(b, "seenAt"), str(a, "seenAt")) })
	}
}
func (l *traceLog) diagnostics() object {
	d := diagnostics{ranks: map[string]*rank{}, failures: map[[2]string]*failureRank{}, levels: map[string]int{}, slowest: []occurrence{}, latest: []occurrence{}, logs: []object{}, rankOrder: []*rank{}, failureOrder: []*failureRank{}}
	paths := []string{}
	found := false
	var problem, partial, first, last any
	readAt := now()
	for i := l.files; i >= 0; i-- {
		p := l.path
		if i > 0 {
			p = fmt.Sprintf("%s.%d", p, i)
		}
		paths = append(paths, p)
		f, e := os.Open(p)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e == nil {
			reader := bufio.NewScanner(f)
			reader.Buffer(make([]byte, 65536), 16<<20)
			for reader.Scan() {
				d.add(reader.Bytes())
			}
			e = errors.Join(reader.Err(), f.Close())
			if e == nil {
				found = true
			}
		}
		if e != nil && problem == nil {
			problem = object{"kind": "trace-file-read-failed", "message": e.Error()}
		}
	}
	if found && problem != nil {
		partial = true
	}
	if !found && problem == nil {
		problem = object{"kind": "trace-file-not-found", "message": "No local trace files were found."}
	}
	if d.first != "" {
		first = d.first
	}
	if d.last != "" {
		last = d.last
	}
	top := ranked(d.rankOrder, 10, func(a, b *rank) int { return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(b.Max, a.Max)) })
	failures := ranked(d.failureOrder, 10, func(a, b *failureRank) int { return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(b.Last, a.Last)) })
	return object{"traceFilePath": l.path, "scannedFilePaths": paths, "readAt": readAt, "recordCount": d.records, "parseErrorCount": d.invalid, "firstSpanAt": option(first), "lastSpanAt": option(last), "failureCount": d.failed, "interruptionCount": d.interrupted, "slowSpanThresholdMs": 1000, "slowSpanCount": d.slow, "logLevelCounts": d.levels, "topSpansByCount": top, "slowestSpans": d.slowest, "commonFailures": failures, "latestFailures": d.latest, "latestWarningAndErrorLogs": d.logs, "partialFailure": option(partial), "error": option(problem)}
}
