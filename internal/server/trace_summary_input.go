package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"math"
	"math/big"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var traceDecimal = regexp.MustCompile(`^[+-]?(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:[Ee][+-]?[0-9]+)?$`)
var nanosPerMilli = big.NewInt(1_000_000)

func traceFinite(s string) (float64, bool) {
	if !traceDecimal.MatchString(s) {
		return 0, false
	}
	n, _ := strconv.ParseFloat(s, 64)
	return n, !math.IsInf(n, 0)
}

type traceWindow struct {
	ms    float64
	nanos *big.Int
}

// Effect rounds fractional duration strings to the nearest nanosecond, ties away from zero.
func traceSince(raw string, now time.Time) (*traceWindow, bool) {
	s := strings.Trim(raw, jsWhitespace)
	if s == "Infinity" {
		return &traceWindow{ms: math.Inf(-1)}, true
	}
	if s == "-Infinity" {
		return &traceWindow{ms: math.Inf(1)}, true
	}
	m := shortDuration.FindStringSubmatch(s)
	if m != nil {
		n, _ := strconv.ParseFloat(m[1], 64)
		if math.IsInf(n, 0) || n >= 1e21 {
			return nil, false
		}
		m[1] = strconv.FormatFloat(n, 'f', -1, 64)
	} else {
		m = longDuration.FindStringSubmatch(s)
		if m == nil {
			return nil, false
		}
		m[2] = strings.TrimSuffix(m[2], "s")
	}
	scale := map[string]int64{"nano": 1, "micro": 1000, "ms": 1e6, "milli": 1e6, "s": 1e9, "second": 1e9, "m": 60e9, "minute": 60e9, "h": 3600e9, "hour": 3600e9, "d": 86400e9, "day": 86400e9, "w": 604800e9, "week": 604800e9}[strings.ToLower(m[2])]
	v, _ := new(big.Rat).SetString(m[1])
	v.Mul(v, new(big.Rat).SetInt64(scale))
	delta, _ := new(big.Int).SetString(v.FloatString(0), 10)
	cutoff := new(big.Int).Mul(big.NewInt(now.UnixMilli()), nanosPerMilli)
	cutoff.Sub(cutoff, delta)
	ms, _ := new(big.Rat).SetFrac(delta, nanosPerMilli).Float64()
	return &traceWindow{float64(now.UnixMilli()) - ms, cutoff}, true
}

type summaryEnd struct {
	ms      float64
	printed int64
	exact   *big.Int
}

func traceBigInt(s string) (*big.Int, bool) {
	n := strings.Trim(s, jsWhitespace)
	if n == "" {
		n = "0"
	}
	base := 10
	if len(n) > 2 && n[0] == '0' && strings.ContainsRune("xXoObB", rune(n[1])) && !strings.Contains(n, "_") {
		base = 0
	}
	return new(big.Int).SetString(n, base)
}

func traceEnd(s string) (summaryEnd, bool) {
	exact, integer := traceBigInt(s)
	var ms float64
	if integer {
		f, _ := exact.Float64()
		ms = f / 1e6
	} else {
		f, ok := traceFinite(s)
		if !ok {
			return summaryEnd{}, false
		}
		ms = f / 1e6
	}
	if math.Abs(ms) > 8640000000000000 {
		return summaryEnd{}, false
	}
	printed := int64(ms)
	if integer {
		printed = new(big.Int).Quo(exact, nanosPerMilli).Int64()
	}
	return summaryEnd{ms, printed, exact}, true
}

func (w *traceWindow) includes(end summaryEnd) bool {
	if w == nil {
		return true
	}
	if w.nanos != nil && end.exact != nil {
		return end.exact.Cmp(w.nanos) >= 0
	}
	return end.ms >= w.ms
}

func traceObject(line []byte) object {
	var row object
	if !json.Valid(line) {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(line))
	d.UseNumber()
	if d.Decode(&row) != nil {
		return nil
	}
	return row
}

// Read the CLI's span schema independently of the more detailed Diagnostics view.
func decodeSummarySpan(line []byte) (localSpan, summaryEnd, bool) {
	var span localSpan
	row := traceObject(line)
	name, named := row["name"].(string)
	num, numeric := row["durationMs"].(json.Number)
	duration, finite := traceFinite(string(num))
	raw, stamped := row["endTimeUnixNano"].(string)
	if !named || !numeric || !finite || !stamped {
		return span, summaryEnd{}, false
	}
	end, ok := traceEnd(raw)
	if !ok {
		return span, end, false
	}
	span.Name, span.Duration = &name, &duration
	if raw, present := row["exit"]; present {
		tag, valid := asObject(raw)["_tag"].(string)
		if !valid {
			return span, end, false
		}
		span.Exit.Tag = tag
	}
	if raw, present := row["status"]; present {
		status, valid := raw.(object)
		if !valid {
			return span, end, false
		}
		for key, v := range status {
			if key != "code" && key != "message" {
				continue
			}
			s, valid := v.(string)
			if !valid {
				return span, end, false
			}
			if key == "code" {
				span.Status.Code = s
			} else {
				span.Status.Message = s
			}
		}
	}
	if raw, present := row["attributes"]; present {
		span.Attributes, ok = raw.(object)
		if !ok {
			return span, end, false
		}
	}
	return span, end, true
}

func streamTraceFile(path string, add func([]byte)) (bool, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	for first := true; ; first = false {
		line, err := r.ReadBytes('\n')
		if first {
			line = bytes.TrimPrefix(line, []byte{0xef, 0xbb, 0xbf})
		}
		if len(line) > 0 {
			add(line)
		}
		if err == io.EOF {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
}
