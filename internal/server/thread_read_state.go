package server

import (
	"database/sql"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"
)

func normPaletteQuery(input string) string {
	return norm.NFC.String(strings.Trim(input, jsWhitespace+"\"'`“”‘’"))
}

func pickedQuery(input string) string {
	text := foldPaletteText(normPaletteQuery(input))
	text = strings.Join(strings.FieldsFunc(text, paletteSpace), " ")
	return strings.Trim(utf16Prefix(text, 32), jsWhitespace)
}

func foldPaletteText(text string) string {
	text = strings.Map(func(r rune) rune {
		if r < 128 || r > 0xffff {
			return r
		}
		folded := strings.Map(func(x rune) rune {
			if unicode.IsMark(x) {
				return -1
			}
			return unicode.ToLower(x)
		}, norm.NFKD.String(string(r)))
		if utf8.RuneCountInString(folded) != 1 {
			return r
		}
		x, _ := utf8.DecodeRuneInString(folded)
		switch x {
		case 'ς':
			return 'σ'
		case '‘', '’':
			return '\''
		}
		return x
	}, text)
	return cases.Lower(language.Und).String(text)
}

func recordThreadOpen(previous object, at int64, search string) object {
	pick := pickedQuery(search)
	picks := []any{}
	if pick != "" {
		picks = append(picks, object{"query": pick, "at": at})
	}
	for _, entry := range arrayField(previous, "picks") {
		p := asObject(entry)
		when, _ := p["at"].(float64)
		if float64(at)-when > 21*24*60*60*1000 || pick != "" && p["query"] == pick {
			continue
		}
		picks = append(picks, p)
		if pick != "" && len(picks) == 3 {
			break
		}
	}
	opened, _ := previous["openedAt"].(float64)
	score, _ := previous["score"].(float64)
	age := float64(at) - opened
	if previous != nil && age < 10*60*1000 {
		return object{"openedAt": opened, "score": score, "picks": picks}
	}
	return object{"openedAt": at, "score": 1 + score*math.Exp2(-max(0, age)/(14*24*60*60*1000)), "picks": picks}
}

func (c sidebarCommand) updateReadState(tx *sql.Tx, t, input object, ts string) (kind string, payload object, detail string, err error) {
	millis, _ := legacyTime(ts)
	if c.op == "thread.mark-unread" {
		var completed sql.NullString
		err = tx.QueryRow(`SELECT r.completed_at FROM orchestration_v2_projection_threads t LEFT JOIN orchestration_v2_projection_runs r ON r.run_id=(`+presentedShellRun+`) WHERE t.thread_id=?`, c.thread).Scan(&completed)
		if err != nil {
			return
		}
		end, ok := legacyTime(completed.String)
		if !ok {
			return "", nil, "Thread " + c.thread + " has no completed run to mark unread.", nil
		}
		t["lastVisitedAt"] = iso(time.UnixMilli(end - 1))
		if wake, ok := legacyTime(rawString(t, "snoozedUntil")); ok && wake <= millis {
			t["lastSnoozeWakeAt"] = t["snoozedUntil"]
			t["snoozedUntil"], t["snoozedAt"] = nil, nil
		}
		return "thread.marked-unread", t, "", nil
	}
	visited := rawString(input, "visitedAt")
	v, ok := legacyTime(visited)
	if !ok {
		return "", nil, "Thread " + c.thread + " visit time " + visited + " is not a valid timestamp.", nil
	}
	last, has := legacyTime(rawString(t, "lastVisitedAt"))
	forward := !has || v > last
	if !forward && input["opened"] != true {
		return "", nil, "", nil
	}
	if forward {
		t["lastVisitedAt"] = iso(time.UnixMilli(v))
	}
	payload = object{"lastVisitedAt": t["lastVisitedAt"]}
	if input["opened"] == true {
		opens := recordThreadOpen(asObject(t["opens"]), millis, rawString(input, "searchQuery"))
		t["opens"], payload["opens"] = opens, opens
	}
	return "thread.visit-recorded", payload, "", nil
}
