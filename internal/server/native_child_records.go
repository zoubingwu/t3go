package server

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

type nativeProto map[uint64][][]byte

// The trajectory contains unrelated step types. Only length-delimited fields
// are needed to follow a planner call to its recorded launches and results.
func parseNativeProto(b []byte) (nativeProto, bool) {
	p := nativeProto{}
	for len(b) > 0 {
		key, n := binary.Uvarint(b)
		if n <= 0 {
			return nil, false
		}
		b = b[n:]
		var size uint64
		switch key % 8 {
		case 0:
			_, n = binary.Uvarint(b)
			if n <= 0 {
				return nil, false
			}
			size = uint64(n)
		case 1:
			size = 8
		case 5:
			size = 4
		case 2:
			size, n = binary.Uvarint(b)
			if n <= 0 {
				return nil, false
			}
			b = b[n:]
		default:
			return nil, false
		}
		if size > uint64(len(b)) {
			return nil, false
		}
		if key%8 == 2 {
			p[key/8] = append(p[key/8], b[:size])
		}
		b = b[size:]
	}
	return p, true
}
func (p nativeProto) first(key uint64) []byte {
	if v := p[key]; len(v) > 0 {
		return v[0]
	}
	return nil
}
func (p nativeProto) text(key uint64) (string, bool) {
	b := p.first(key)
	return string(b), utf8.Valid(b)
}

type invokeRecord struct {
	call     string
	hasCall  bool
	launches []childLaunch
	children []nativeChild
}

func parseInvoke(b []byte) *invokeRecord {
	top, ok := parseNativeProto(b)
	if !ok || len(top[143]) == 0 {
		return nil
	}
	invoke, ok := parseNativeProto(top.first(143))
	if !ok {
		return nil
	}
	meta, ok := parseNativeProto(top.first(5))
	if !ok {
		return nil
	}
	call, ok := parseNativeProto(meta.first(4))
	if !ok {
		return nil
	}
	id, ok := call.text(1)
	if !ok {
		return nil
	}
	r := &invokeRecord{call: id, hasCall: len(call[1]) != 0}
	for _, spec := range invoke[9] {
		entry, ok := parseNativeProto(spec)
		if !ok {
			return nil
		}
		role, valid := entry.text(2)
		prompt, ok := entry.text(3)
		if !valid || !ok {
			return nil
		}
		r.launches = append(r.launches, childLaunch{role, prompt})
	}
	for _, result := range invoke[10] {
		entry, ok := parseNativeProto(result)
		if !ok {
			return nil
		}
		child, valid := entry.text(1)
		uri, ok := entry.text(2)
		if !valid || !ok || !nativeChildID.MatchString(child) {
			return nil
		}
		r.children = append(r.children, nativeChild{id: child, logURI: &uri})
	}
	return r
}
func (r *invokeRecord) complete() []nativeChild {
	if r == nil || len(r.children) != len(r.launches) || len(r.children) > 16 {
		return nil
	}
	for i, l := range r.launches {
		r.children[i].role, r.children[i].prompt = l.role, l.prompt
	}
	return r.children
}

var nativePlannerID = regexp.MustCompile(`^(.+):([0-9]+)$`)

func plannerIndex(task, session string) (int64, bool) {
	m := nativePlannerID.FindStringSubmatch(task)
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseInt(m[2], 10, 64)
	if err != nil || m[1] != session {
		return -1, true
	}
	return n, true
}

func plannerCalls(ctx context.Context, db *sql.DB, idx int64) ([]string, error) {
	var b []byte
	err := db.QueryRowContext(ctx, "SELECT step_payload FROM steps WHERE idx=? AND typeof(step_payload)='blob' AND step_format=0 AND length(step_payload)<=?", idx, nativeStepBytes).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	top, ok := parseNativeProto(b)
	if !ok {
		return nil, nil
	}
	p, ok := parseNativeProto(top.first(20))
	if !ok {
		return nil, nil
	}
	var calls []string
	for _, field := range p[7] {
		call, ok := parseNativeProto(field)
		if !ok {
			return nil, nil
		}
		id, valid := call.text(1)
		name, ok := call.text(2)
		if !valid || !ok {
			return nil, nil
		}
		if name == "invoke_subagent" && len(call[1]) > 0 {
			calls = append(calls, id)
		}
	}
	return calls, nil
}

const nativeCut = "[Earlier output truncated]\n\n"

func boundNativeLaunch(s string) string {
	if jsLength(s) <= 8000 {
		return s
	}
	units := utf16.Encode([]rune(s))
	return nativeCut + string(utf16.Decode(units[len(units)-8000:]))
}
func (r *invokeRecord) matches(batch childBatch) bool {
	roles := make([]string, len(r.launches))
	prompts := make([]string, len(r.launches))
	for i, l := range r.launches {
		roles[i] = boundNativeLaunch(l.role)
		prompts[i] = boundNativeLaunch(l.prompt)
		if len(roles) != 1 {
			prompts[i] = roles[i] + "\n" + prompts[i]
		}
	}
	return batch.title == strings.Join(roles, ", ") && batch.prompt == strings.Join(prompts, "\n\n")
}

func storedNativeChildren(ctx context.Context, root *os.Root, q *nativeChildQuery) ([]nativeChild, error) {
	rel := filepath.Join("antigravity-acp", "conversations", q.session+".db")
	if _, ok := nativeProfileEntry(root, rel, false); !ok {
		return nil, nil
	}
	db, err := sql.Open("sqlite", sqliteFileURI(filepath.Join(root.Name(), rel), "ro"))
	if err != nil {
		return nil, err
	}
	defer db.Close()
	idx, indexed := plannerIndex(q.batch.task, q.session)
	call := ""
	claimed := map[string]bool{}
	if indexed {
		if idx < 0 {
			return nil, nil
		}
		ids, err := plannerCalls(ctx, db, idx)
		if err != nil || len(ids) != 1 {
			return nil, err
		}
		call = ids[0]
	} else {
		// A text match needs all candidates, including sibling batches, to be readable.
		var count, total, largest, other int64
		err = db.QueryRowContext(ctx, "SELECT count(*),coalesce(sum(length(step_payload)),0),coalesce(max(length(step_payload)),0),coalesce(sum(step_format!=0),0) FROM steps WHERE step_type=127").Scan(&count, &total, &largest, &other)
		if err != nil || count > 200 || total > 8<<20 || largest > nativeStepBytes || other != 0 {
			return nil, err
		}
		for _, s := range q.siblings {
			if s.title == q.batch.title && s.prompt == q.batch.prompt {
				return nil, nil
			}
			n, indexed := plannerIndex(s.task, q.session)
			if !indexed {
				title, _ := s.title.(string)
				if title == "Antigravity subagent batch" || strings.Contains(title, nativeCut) || strings.Contains(s.prompt, nativeCut) && (s.title == nil || s.title == q.batch.title) {
					return nil, nil
				}
			} else if n >= 0 {
				ids, err := plannerCalls(ctx, db, n)
				if err != nil || len(ids) == 0 {
					return nil, err
				}
				for _, v := range ids {
					claimed[v] = true
				}
			}
		}
	}
	query := "SELECT coalesce(length(step_payload),0),CASE WHEN typeof(step_payload)='blob' AND length(step_payload)<=? THEN step_payload END FROM steps WHERE step_type=127"
	args := []any{nativeStepBytes}
	if indexed {
		query += " AND step_format=0 AND idx>?"
		args = append(args, idx)
	}
	rows, err := db.QueryContext(ctx, query+" ORDER BY idx", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var matched *invokeRecord
	count, total := 0, 0
	for rows.Next() {
		var size int
		var b []byte
		if err := rows.Scan(&size, &b); err != nil {
			return nil, err
		}
		count++
		total += size
		if count > 200 || total > 8<<20 || size > nativeStepBytes {
			return nil, nil
		}
		record := parseInvoke(b)
		if indexed {
			if record != nil && record.hasCall && record.call == call {
				return record.complete(), nil
			}
			continue
		}
		if record == nil {
			return nil, nil
		}
		if (!record.hasCall || !claimed[record.call]) && record.matches(q.batch) {
			if matched != nil {
				return nil, nil
			}
			matched = record
		}
	}
	return matched.complete(), rows.Err()
}
func nativeDatabaseCause(err error) object {
	// Node's native SQLite error exposes the engine's diagnostic without the Go driver's prefix and code.
	msg := err.Error()
	if _, rest, ok := strings.Cut(msg, ": "); ok {
		msg = rest
	}
	if i := strings.LastIndex(msg, " ("); i >= 0 && strings.HasSuffix(msg, ")") {
		msg = msg[:i]
	}
	return namedCause("Error", msg, nil)
}
