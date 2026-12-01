package server

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Effect treats zone-less ISO timestamps as UTC. The release also accepts
// partial dates, midnight written as 24:00, and days that roll into March.
var isoDateInput = regexp.MustCompile(`^([+-][0-9]{6}|[0-9]{4})(?:-([0-9]{2})(?:-([0-9]{2}))?)?(?:[Tt ]([0-9]{2}):([0-9]{2})(?::([0-9]{2})(?:\.([0-9]+))?)?([Zz]|[+-][0-9]{2}:?[0-9]{2})?)?$`)

func legacyTime(s string) (int64, bool) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil && strings.HasSuffix(s, "Z") {
		return t.UnixMilli(), true
	}
	if m := isoDateInput.FindStringSubmatch(s); m != nil {
		return isoDateMillis(m)
	}
	for _, layout := range []string{"1/2/2006", time.RFC1123Z, time.RFC1123} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UnixMilli(), true
		}
	}
	return 0, false
}

func isoDateMillis(m []string) (int64, bool) {
	num := func(s string, fallback int) int {
		if s == "" {
			return fallback
		}
		n, _ := strconv.Atoi(s)
		return n
	}
	if m[1] == "-000000" {
		return 0, false
	}
	y, month, day := num(m[1], 0), num(m[2], 1), num(m[3], 1)
	h, min, sec := num(m[4], 0), num(m[5], 0), num(m[6], 0)
	if month < 1 || month > 12 || day < 1 || day > 31 || min >= 60 || sec >= 60 || h > 24 || h == 24 && (min != 0 || sec != 0 || strings.Trim(m[7], "0") != "") {
		return 0, false
	}
	var offset int
	if z := m[8]; len(z) > 1 {
		hh, mm := num(z[1:3], 0), num(z[len(z)-2:], 0)
		if hh > 23 || mm > 59 {
			return 0, false
		}
		offset = hh*60 + mm
		if z[0] == '-' {
			offset = -offset
		}
	}
	fraction := num((m[7] + "000")[:3], 0)
	ms := time.Date(y, time.Month(month), day, h, min-offset, sec, fraction*1e6, time.UTC).UnixMilli()
	return ms, ms >= -8640000000000000 && ms <= 8640000000000000
}
