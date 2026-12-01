package server

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

func option(value any) object {
	if value == nil {
		return object{"_tag": "None"}
	}
	return object{"_tag": "Some", "value": value}
}

type traceMillis int64

const noTraceTime traceMillis = math.MinInt64

func (v traceMillis) MarshalJSON() ([]byte, error) {
	return json.Marshal(iso(time.UnixMilli(int64(v))))
}

func recordTime(value any) traceMillis {
	raw, ok := value.(string)
	if !ok || strings.Trim(raw, jsWhitespace) == "" {
		return noTraceTime
	}
	n, ok := traceBigInt(raw)
	if !ok {
		return noTraceTime
	}
	n.Quo(n, nanosPerMilli)
	if !n.IsInt64() || n.Int64() < -8640000000000000 || n.Int64() > 8640000000000000 {
		return noTraceTime
	}
	return traceMillis(n.Int64())
}

type occurrence struct {
	Name     string      `json:"name"`
	TraceID  string      `json:"traceId"`
	SpanID   string      `json:"spanId"`
	EndedAt  traceMillis `json:"endedAt"`
	Duration float64     `json:"durationMs"`
	Cause    string      `json:"cause,omitempty"`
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
	Name    string      `json:"name"`
	Cause   string      `json:"cause"`
	Count   int         `json:"count"`
	Last    traceMillis `json:"lastSeenAt"`
	TraceID string      `json:"traceId"`
	SpanID  string      `json:"spanId"`
}

func ranked[T any](items []T, limit int, order func(T, T) int) []T {
	slices.SortStableFunc(items, order)
	return items[:min(limit, len(items))]
}

type diagnostics struct {
	records, invalid, failed, interrupted, slow int
	first, last                                 traceMillis
	ranks                                       map[string]*rank
	failures                                    map[string]*failureRank
	levels                                      map[string]int
	levelOrder                                  []string
	slowest, latest                             []occurrence
	logs                                        []object
	rankOrder                                   []*rank
	failureOrder                                []*failureRank
}

func (d *diagnostics) add(line []byte) {
	if len(bytes.Trim(line, jsWhitespace)) == 0 {
		return
	}
	row := traceObject(line)
	name := rawString(row, "name")
	n, _ := row["durationMs"].(json.Number)
	duration, ok := traceFinite(string(n))
	end := recordTime(row["endTimeUnixNano"])
	item := occurrence{
		Name:     strings.Trim(name, jsWhitespace),
		TraceID:  strings.Trim(rawString(row, "traceId"), jsWhitespace),
		SpanID:   strings.Trim(rawString(row, "spanId"), jsWhitespace),
		Duration: duration, EndedAt: end,
	}
	if item.Name == "" || item.TraceID == "" || item.SpanID == "" || !ok || end == noTraceTime {
		d.invalid++
		return
	}
	start := recordTime(row["startTimeUnixNano"])
	if start != noTraceTime && (d.first == noTraceTime || start < d.first) {
		d.first = start
	}
	d.last = max(d.last, end)
	d.records++
	d.slowest = ranked(append(d.slowest, item), 10, func(a, b occurrence) int { return cmp.Compare(b.Duration, a.Duration) })
	stats := d.ranks[name]
	if stats == nil {
		stats = &rank{Name: item.Name}
		d.ranks[name] = stats
		d.rankOrder = append(d.rankOrder, stats)
	}
	stats.Count++
	stats.Total += item.Duration
	stats.Max = max(stats.Max, item.Duration)
	stats.Average = stats.Total / float64(stats.Count)
	if item.Duration >= 1000 {
		d.slow++
	}
	exit, status := asObject(row["exit"]), asObject(row["status"])
	if exit["_tag"] == "Interrupted" || status["message"] == "Interrupted" || asObject(row["attributes"])["effect.fiber.interrupted"] == true {
		d.interrupted++
	}
	if exit["_tag"] == "Failure" || status["code"] == "2" {
		d.failed++
		stats.Failures++
		cause := strings.Trim(rawString(status, "message"), jsWhitespace)
		if exit["_tag"] == "Failure" {
			cause = strings.Trim(rawString(exit, "cause"), jsWhitespace)
		}
		if cause == "" {
			cause = "Failure"
		}
		item.Cause = cause
		d.latest = ranked(append(d.latest, item), 20, func(a, b occurrence) int { return cmp.Compare(b.EndedAt, a.EndedAt) })
		key := name + "\x00" + cause
		failure := d.failures[key]
		if failure == nil {
			failure = &failureRank{Last: noTraceTime}
			d.failures[key] = failure
			d.failureOrder = append(d.failureOrder, failure)
		}
		failure.Name, failure.Cause = item.Name, cause
		failure.Count++
		if end > failure.Last {
			failure.Last = end
			failure.TraceID = item.TraceID
			failure.SpanID = item.SpanID
		}
	}
	for _, raw := range arrayField(row, "events") {
		ev := asObject(raw)
		level := rawString(asObject(ev["attributes"]), "effect.logLevel")
		if strings.Trim(level, jsWhitespace) == "" {
			continue
		}
		if d.levels[level] == 0 {
			d.levelOrder = append(d.levelOrder, level)
		}
		d.levels[level]++
		if !slices.Contains([]string{"warn", "warning", "error", "fatal"}, strings.ToLower(level)) {
			continue
		}
		seen := recordTime(ev["timeUnixNano"])
		if seen == noTraceTime {
			seen = end
		}
		msg := strings.Trim(rawString(ev, "name"), jsWhitespace)
		if msg == "" {
			msg = "Log event"
		}
		row := object{"spanName": item.Name, "traceId": item.TraceID, "spanId": item.SpanID, "seenAt": seen, "level": level, "message": msg}
		d.logs = ranked(append(d.logs, row), 20, func(a, b object) int { return cmp.Compare(b["seenAt"].(traceMillis), a["seenAt"].(traceMillis)) })
	}
}

func emptyDiagnostics() diagnostics {
	return diagnostics{
		first: noTraceTime, last: noTraceTime,
		ranks: map[string]*rank{}, rankOrder: []*rank{},
		failures: map[string]*failureRank{}, failureOrder: []*failureRank{},
		levels: map[string]int{}, logs: []object{},
		slowest: []occurrence{}, latest: []occurrence{},
	}
}

func (l *traceLog) diagnostics() object {
	d := emptyDiagnostics()
	paths := []string{}
	found := false
	var problem, partial, first, last any
	readAt := now()
	for i := l.files; i >= 0; i-- {
		p := l.path
		if i > 0 {
			p = fmt.Sprintf("%s.%d", p, i)
		}
		paths = append(paths, strings.Trim(p, jsWhitespace))
		read, e := streamTraceFile(p, d.add)
		found = found || read
		if e != nil && problem == nil {
			problem = object{"kind": "trace-file-read-failed", "message": fmt.Sprintf("Failed to read local trace file '%s'.", p)}
		}
	}
	if !found {
		d = emptyDiagnostics()
		if problem == nil {
			problem = object{"kind": "trace-file-not-found", "message": "No local trace files were found."}
		}
	} else if problem != nil {
		partial = true
	}
	if d.first != noTraceTime {
		first = d.first
	}
	if d.last != noTraceTime {
		last = d.last
	}
	top := ranked(d.rankOrder, 10, func(a, b *rank) int { return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(b.Max, a.Max)) })
	failures := ranked(d.failureOrder, 10, func(a, b *failureRank) int { return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(b.Last, a.Last)) })
	levels := make(map[string]int, len(d.levelOrder))
	for _, level := range d.levelOrder {
		levels[strings.Trim(level, jsWhitespace)] = d.levels[level]
	}
	return object{
		"traceFilePath": strings.Trim(l.path, jsWhitespace), "scannedFilePaths": paths, "readAt": readAt,
		"recordCount": d.records, "parseErrorCount": d.invalid,
		"firstSpanAt": option(first), "lastSpanAt": option(last),
		"failureCount": d.failed, "interruptionCount": d.interrupted,
		"slowSpanThresholdMs": 1000, "slowSpanCount": d.slow,
		"logLevelCounts": levels, "latestWarningAndErrorLogs": d.logs,
		"topSpansByCount": top, "slowestSpans": d.slowest,
		"commonFailures": failures, "latestFailures": d.latest,
		"partialFailure": option(partial), "error": option(problem),
	}
}
