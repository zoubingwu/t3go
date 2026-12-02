package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"
)

func validatePaletteProjects(p object) error {
	if v, exists := p["projectIds"]; exists {
		ids, ok := v.([]any)
		if !ok {
			return fmt.Errorf("Expected array\n  at [\"projectIds\"]")
		}
		for i, v := range ids {
			id, ok := v.(string)
			if !ok {
				return fmt.Errorf("Expected string\n  at [\"projectIds\"][%d]", i)
			}
			id = strings.Trim(id, jsWhitespace)
			if id == "" {
				return fmt.Errorf("Expected a non-blank string\n  at [\"projectIds\"][%d]", i)
			}
			ids[i] = id
		}
	}
	return nil
}

func validateThreadSearch(p object) error {
	q, err := inputString(p, "query", true, false, 200)
	if err != nil {
		return err
	}
	if jsLength(q) < 2 {
		return fmt.Errorf("Expected a value with a length of at least 2\n  at [\"query\"]")
	}
	p["query"] = q
	if v, exists := p["limit"]; exists {
		n, ok := v.(float64)
		switch {
		case !ok:
			return fmt.Errorf("Expected number\n  at [\"limit\"]")
		case math.Trunc(n) != n:
			return fmt.Errorf("Expected an integer\n  at [\"limit\"]")
		case n < 1 || n > 50:
			return fmt.Errorf("Expected a value between 1 and 50\n  at [\"limit\"]")
		}
	}
	if _, exists := p["olderSettledBefore"]; exists {
		if _, err = inputString(p, "olderSettledBefore", false, false, 0); err != nil {
			return err
		}
	}
	if err = validatePaletteProjects(p); err != nil {
		return err
	}
	if _, exists := p["environmentLabel"]; exists {
		if _, err = inputString(p, "environmentLabel", false, false, 0); err != nil {
			return err
		}
	}
	if v, exists := p["titlesOnly"]; exists {
		if _, ok := v.(bool); !ok {
			return fmt.Errorf("Expected boolean\n  at [\"titlesOnly\"]")
		}
	}
	return nil
}

const paletteVisibleThread = `t.deleted_at IS NULL AND t.archived_at IS NULL
 AND json_extract(t.payload_json,'$.lineage.relationshipToParent') IS NOT 'subagent'
 AND json_extract(t.payload_json,'$.lineage.sideChat') IS NOT 1`
const paletteReadable = `coalesce(m.search_text,json_extract(m.payload_json,'$.text'))`
const paletteFolded = `replace(replace(` + paletteReadable + `,'’',''''),'‘','''')`
const palettePlaceholder = `CASE WHEN substr(json_extract(m.payload_json,'$.text'),1,11)='Ultrathink:' COLLATE NOCASE
 THEN ltrim(substr(json_extract(m.payload_json,'$.text'),12),'` + jsWhitespace + `') ELSE json_extract(m.payload_json,'$.text') END COLLATE BINARY
 <> '[User attached one or more files without additional text. Respond using the conversation context and the attached files.]'`
const paletteLatestUser = `(SELECT u.updated_at FROM orchestration_v2_projection_messages u
 WHERE u.thread_id=t.thread_id AND u.role='user' AND coalesce(json_extract(u.payload_json,'$.createdBy'),'user')='user'
 ORDER BY u.updated_at DESC,u.message_id DESC LIMIT 1)`

var accentSpellings = func() map[rune]string {
	forms := make(map[rune]string)
	for r := rune(0xc0); r < 0x1f00; r++ {
		if r == 0x250 {
			r = 0x1e00
		}
		f := foldPaletteText(string(r))
		if len(f) == 1 && f[0] >= 'a' && f[0] <= 'z' {
			forms[rune(f[0])] += string(r)
		}
	}
	return forms
}()

// SQLite lower() folds ASCII. The upstream scan only tests the accent GLOB
// when the stored text has a UTF-8 lead byte shared by accented Latin letters.
var hasPaletteLatin = func() string {
	var leads [256]bool
	for _, forms := range accentSpellings {
		for _, r := range forms {
			leads[string(r)[0]] = true
		}
	}
	var tests []string
	for lead, used := range leads {
		if used {
			tests = append(tests, fmt.Sprintf("instr(CAST(%s AS BLOB),x'%02x')>0", paletteFolded, lead))
		}
	}
	return strings.Join(tests, " OR ")
}()

func paletteGlob(token string) string {
	var b strings.Builder
	b.WriteByte('*')
	for _, r := range token {
		f := foldPaletteText(string(r))
		if len(f) == 1 && f[0] >= 'a' && f[0] <= 'z' {
			fmt.Fprintf(&b, "[%s%s%s]", f, strings.ToUpper(f), accentSpellings[rune(f[0])])
		} else if strings.ContainsRune("*?[", r) {
			fmt.Fprintf(&b, "[%c]", r)
		} else {
			b.WriteRune(r)
		}
	}
	b.WriteByte('*')
	return b.String()
}
func shortPaletteSpellings(token string) []string {
	prefixes := []string{""}
	for _, r := range token {
		value := string(r)
		plain := withoutMarks(norm.NFD.String(value))
		upper := cases.Upper(language.Und)
		var next []string
		for _, p := range prefixes {
			for _, f := range []string{value, upper.String(value), plain, upper.String(plain)} {
				v := p + f
				if !slices.Contains(next, v) {
					next = append(next, v)
				}
			}
		}
		prefixes = next
	}
	return prefixes
}

type searchMessage struct {
	thread, project, id, source, text, created string
	nullDate                                   bool
}
type paletteHit struct {
	searchMessage
	quality, score, picked float64
	count, offset          int
}

type messageSearchOptions struct {
	project     string
	excluded    []string
	ignorePicks bool
}

func paletteStatement(q paletteQuery, indexed bool, opts messageSearchOptions) (string, []any) {
	tokens := []string{}
	if !indexed {
		tokens = append(tokens, q.long...)
	}
	spellings := [][]string{}
	for _, w := range q.short {
		if hasNonASCII(w) {
			spellings = append(spellings, shortPaletteSpellings(w))
		} else {
			tokens = append(tokens, w)
		}
	}
	substrings := []object{}
	for _, w := range tokens {
		substrings = append(substrings, object{"word": w, "glob": paletteGlob(w)})
	}
	const messages = "orchestration_v2_projection_messages"
	const idx = "orchestration_v2_message_search"
	from := messages + " m"
	rowid := "m.rowid"
	filter := `m.streaming=0 AND (m.role='assistant' OR (m.role='user' AND coalesce(json_extract(m.payload_json,'$.createdBy'),'user')='user'))
 AND m.rowid>(SELECT coalesce(max(rowid),0)-20000 FROM ` + messages + `)`
	args := []any{opts.project, opts.project, jsonValue(opts.excluded)}
	if indexed {
		words := make([]string, 0, len(q.long))
		for _, w := range q.long {
			words = append(words, "\""+strings.ReplaceAll(w, "\"", "\"\"")+"\"")
		}
		expression := strings.Join(words, " ")
		if q.exact && len(words) > 1 {
			expression = fmt.Sprintf("NEAR(%s, %d)", expression, jsLength(strings.Join(q.words, " "))+(len(q.words)-1)*16)
		}
		rowid = idx + ".rowid"
		from = idx + " JOIN " + messages + " m ON m.rowid=" + rowid
		filter = idx + " MATCH ? AND " + rowid + ">=coalesce((SELECT rowid FROM " + idx + " WHERE " + idx + " MATCH ? ORDER BY rowid DESC LIMIT 1 OFFSET 9999),0)"
		args = append(args, expression, expression)
	}
	limit := 2000
	if q.exact && len(q.words) > 1 {
		limit = 10000
	}
	args = append(args, jsonValue(substrings), jsonValue(spellings), limit)
	return `WITH eligible AS MATERIALIZED (
 SELECT t.thread_id,t.project_id FROM orchestration_v2_projection_threads t JOIN projection_projects p ON p.project_id=t.project_id
 WHERE p.deleted_at IS NULL AND (?='' OR t.project_id=?) AND t.thread_id NOT IN (SELECT value FROM json_each(?) WHERE value IS NOT NULL) AND ` + paletteVisibleThread + `)
 SELECT m.thread_id,e.project_id,m.message_id,m.role,` + paletteReadable + `,m.created_at FROM ` + from + `
 JOIN eligible e ON e.thread_id=m.thread_id WHERE ` + filter + ` AND ` + palettePlaceholder + `
 AND m.message_id NOT LIKE 'async-answer:%'
 AND NOT EXISTS (SELECT 1 FROM orchestration_v2_projection_runs r WHERE r.run_id=m.run_id AND (r.status='rolled_back' OR
 (r.status='cancelled' AND NOT EXISTS (SELECT 1 FROM orchestration_v2_projection_turn_items i WHERE i.thread_id=m.thread_id
 AND i.type IN ('user_message','assistant_message') AND json_valid(i.payload_json) AND json_extract(i.payload_json,'$.messageId')=+m.message_id
 AND i.run_id=r.run_id AND (json_extract(i.payload_json,'$.inputIntent') IS NOT 'queued_turn' OR json_extract(r.payload_json,'$.startedAt') IS NOT NULL)))))
 AND NOT EXISTS (SELECT 1 FROM json_each(?) w WHERE instr(lower(` + paletteFolded + `),json_extract(w.value,'$.word'))=0
 AND NOT ((` + hasPaletteLatin + `) AND ` + paletteFolded + ` GLOB json_extract(w.value,'$.glob')))
 AND NOT EXISTS (SELECT 1 FROM json_each(?) w WHERE NOT EXISTS (SELECT 1 FROM json_each(w.value) f WHERE instr(` + paletteFolded + `,f.value)>0))
 ORDER BY ` + rowid + ` DESC LIMIT ?`, args
}

// Keep the two fixed query plans on the database handle. Release the first
// snapshot before preparing on the pool, then recheck the index in the snapshot
// that reads the hits. A doctor rebuild can change the index in between.
func (s *Server) readPaletteRows(ctx context.Context, q paletteQuery, opts messageSearchOptions) ([]searchMessage, error) {
	const hasIndex = "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='orchestration_v2_message_search')"
	for {
		tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return nil, err
		}
		var indexed bool
		if err = tx.QueryRowContext(ctx, hasIndex).Scan(&indexed); err != nil || len(q.long) == 0 {
			tx.Rollback()
			return nil, err
		}
		indexed = indexed && !slices.ContainsFunc(q.long, func(w string) bool { return utf8.RuneCountInString(w) < 3 })
		slot := &s.paletteScan
		if indexed {
			slot = &s.paletteIndex
		}
		query, args := paletteStatement(q, indexed, opts)
		stmt := slot.Load()
		if stmt == nil {
			tx.Rollback()
			stmt, err = s.exportReaders.PrepareContext(ctx, query)
			if err != nil {
				var stillIndexed bool
				if indexed && s.exportReaders.QueryRowContext(ctx, hasIndex).Scan(&stillIndexed) == nil && !stillIndexed {
					continue
				}
				return nil, err
			}
			if !slot.CompareAndSwap(nil, stmt) {
				stmt.Close()
			}
			continue
		}
		messages, err := collectPaletteHits(ctx, tx, stmt, args)
		if err != nil {
			tx.Rollback()
			return nil, err
		}
		return messages, tx.Commit()
	}
}

func collectPaletteHits(ctx context.Context, tx *sql.Tx, stmt *sql.Stmt, args []any) ([]searchMessage, error) {
	rows, err := tx.StmtContext(ctx, stmt).QueryContext(ctx, args...)
	if err != nil {
		return nil, paletteExecutionError{err}
	}
	defer rows.Close()
	var result []searchMessage
	for rows.Next() {
		var r searchMessage
		var ts sql.NullString
		var text any
		if err := rows.Scan(&r.thread, &r.project, &r.id, &r.source, &text, &ts); err != nil {
			return nil, err
		}
		path := fmt.Sprintf("[%d]", len(result))
		if r.id, err = paletteID(r.id, path+`["messageId"]`); err != nil {
			return nil, err
		}
		if r.thread, err = paletteID(r.thread, path+`["threadId"]`); err != nil {
			return nil, err
		}
		if r.project, err = paletteID(r.project, path+`["projectId"]`); err != nil {
			return nil, err
		}
		if r.source != "user" && r.source != "assistant" {
			return nil, paletteDecodeError(`Expected "user" | "assistant"`, path+`["source"]`)
		}
		var ok bool
		if r.text, ok = text.(string); !ok {
			return nil, paletteDecodeError("Expected string", path+`["text"]`)
		}
		r.created, r.nullDate = ts.String, !ts.Valid
		result = append(result, r)
	}
	if err := rows.Err(); err != nil {
		return nil, paletteExecutionError{err}
	}
	return result, nil
}

type paletteExecutionError struct{ error }

type paletteSchemaError string

func (e paletteSchemaError) Error() string { return string(e) }

func paletteDecodeError(issue, path string) error {
	return paletteSchemaError(issue + "\n  at " + path)
}

func paletteID(value, path string) (string, error) {
	value = strings.Trim(value, jsWhitespace)
	if value == "" {
		return "", paletteDecodeError("Expected a non-blank string", path)
	}
	return value, nil
}

func paletteFailure(err error) error {
	if schema, ok := err.(paletteSchemaError); ok {
		return &rpcFailure{object{"_tag": "OrchestrationSearchThreadsError", "message": "Failed to search threads", "cause": namedCause("ThreadSearchError", "Thread search decode failed.", namedCause("SchemaError", schema.Error(), nil))}}
	}
	sqlCause := sqliteFailure(err)
	if e, ok := err.(paletteExecutionError); ok {
		sqlCause = sqliteFailure(e.error)
		sqlCause["message"] = "Failed to execute statement"
		asObject(sqlCause["cause"])["message"] = "Failed to execute statement"
	}
	return &rpcFailure{object{"_tag": "OrchestrationSearchThreadsError", "message": "Failed to search threads", "cause": namedCause("ThreadSearchError", "Thread search query failed.", sqlCause)}}
}

type paletteUse struct {
	boost, pick float64
	exact       bool
}

func paletteUsage(activity string, opens object, query string, now float64) paletteUse {
	decay := func(at float64) float64 { return math.Exp2(-max(0, now-at) / (14 * 86400_000)) }
	recency := 0.0
	if at, ok := legacyTime(activity); ok {
		recency = decay(float64(at))
	}
	score, _ := opens["score"].(float64)
	opened, _ := opens["openedAt"].(float64)
	u := paletteUse{boost: min(2.5, 1+recency+0.5*math.Log2(1+score*decay(opened)))}
	for _, v := range arrayField(opens, "picks") {
		p := asObject(v)
		at, _ := p["at"].(float64)
		value := rawString(p, "query")
		exact := value == query
		if now-at > 21*86400_000 || !exact && (jsLength(query) < 3 || !strings.HasPrefix(value, query)) {
			continue
		}
		if exact && !u.exact || exact == u.exact && at > u.pick {
			u.pick, u.exact = at, exact
		}
	}
	return u
}

func decodePaletteOpens(raw sql.NullString) object {
	if !raw.Valid {
		return nil
	}
	var o object
	if json.Unmarshal([]byte(raw.String), &o) != nil {
		return nil
	}
	if score, ok := o["score"].(float64); !ok || score < 0 {
		return nil
	}
	if _, ok := o["openedAt"].(float64); !ok {
		return nil
	}
	if picks, ok := o["picks"].([]any); !ok || len(picks) > 3 {
		return nil
	}
	for _, v := range arrayField(o, "picks") {
		p := asObject(v)
		if query, ok := p["query"].(string); !ok || jsLength(query) > 32 {
			return nil
		}
		if _, ok := p["at"].(float64); !ok {
			return nil
		}
	}
	return o
}

func (s *Server) paletteMessages(ctx context.Context, query string, limit int, opts messageSearchOptions) ([]object, error) {
	q := tokenizePaletteQuery(query)
	messages, err := s.readPaletteRows(ctx, q, opts)
	if err != nil {
		return nil, err
	}
	match := newMessageMatcher(q)
	best := map[string]*paletteHit{}
	ordered := []*paletteHit{}
	ids := []string{}
	for _, row := range messages {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		row.text = tokenInHook.ReplaceAllString(labelLink.ReplaceAllString(row.text, "${2}"), "${1}[withheld]")
		quality, offset := match.match(row.text)
		if quality == 0 {
			continue
		}
		h := best[row.thread]
		if h == nil {
			h = &paletteHit{}
			best[row.thread] = h
			ordered = append(ordered, h)
			ids = append(ids, row.thread)
		}
		if quality < h.quality {
			continue
		}
		if quality > h.quality {
			h.count = 0
		}
		h.count++
		if quality > h.quality || row.source == "user" && h.source != "user" || row.source == h.source && row.created > h.created {
			h.searchMessage, h.quality, h.offset = row, quality, offset
		}
	}
	results := []object{}
	if len(ids) == 0 {
		return results, nil
	}
	rows, err := s.exportReaders.QueryContext(ctx, `SELECT t.thread_id,json_extract(t.payload_json,'$.opens'),`+paletteLatestUser+` FROM orchestration_v2_projection_threads t WHERE t.thread_id IN (SELECT value FROM json_each(?))`, jsonValue(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := float64(time.Now().UnixMilli())
	pick := pickedQuery(query)
	for rows.Next() {
		var id string
		var opened, activity sql.NullString
		if err = rows.Scan(&id, &opened, &activity); err != nil {
			return nil, err
		}
		h := best[id]
		use := paletteUsage(activity.String, decodePaletteOpens(opened), pick, now)
		h.score = (1 + math.Log2(1+float64(h.count))) * use.boost
		if !opts.ignorePicks {
			h.picked = use.pick
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if (a.quality >= 0.8) != (b.quality >= 0.8) {
			return a.quality >= 0.8
		}
		if a.picked != b.picked {
			return a.picked > b.picked
		}
		if a.quality != b.quality {
			return a.quality > b.quality
		}
		if a.score != b.score {
			return a.score > b.score
		}
		return a.created > b.created
	})
	for _, h := range ordered {
		if h.score == 0 {
			continue
		}
		var ts any = h.created
		if h.nullDate {
			ts = nil
		}
		results = append(results, object{"hits": h.count, "threadId": h.thread, "projectId": h.project, "messageId": h.id, "source": h.source, "snippet": messageSnippet(h.text, h.offset), "messageCreatedAt": ts, "quality": h.quality})
		if len(results) == limit {
			break
		}
	}
	return results, nil
}

const paletteOlderWhere = paletteVisibleThread + `
 AND json_extract(t.payload_json,'$.settledOverride')='settled' AND json_extract(t.payload_json,'$.settledAt') < ?
 AND (? IS NULL OR t.project_id IN (SELECT value FROM json_each(?)))`

func palettePRField(value any, key, path string) (any, error) {
	if value == nil {
		return nil, nil
	}
	raw, ok := value.(string)
	if !ok {
		return nil, paletteDecodeError("Expected string | null", path)
	}
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return nil, paletteDecodeError("Expected a valid JSON string", path)
	}
	decode := func(schema string, item any, at string) (any, error) {
		root := storageContracts.Roots[schema]
		if decoded, ok := decodeStoredShape(root, item, ""); ok {
			return decoded, nil
		}
		return nil, paletteSchemaError(settingShapeError(root, item, at).Error())
	}
	if key != "pullRequests" {
		return decode("ThreadLinkedPullRequest", v, path)
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, paletteDecodeError("Expected array", path)
	}
	for i, item := range arr {
		decoded, err := decode("ThreadPullRequestLink", item, fmt.Sprintf("%s[%d]", path, i))
		if err != nil {
			return nil, err
		}
		arr[i] = decoded
	}
	return arr, nil
}

func (s *Server) olderPaletteIDs(ctx context.Context, p object, messages []object) ([]string, error) {
	var projects any
	if ids, ok := p["projectIds"]; ok {
		projects = jsonValue(ids)
	}
	before := rawString(p, "olderSettledBefore")
	query := rawString(p, "query")
	pick := pickedQuery(query)
	now := float64(time.Now().UnixMilli())
	rows, err := s.exportReaders.QueryContext(ctx, `SELECT t.thread_id,json_extract(t.payload_json,'$.title'),json_extract(t.payload_json,'$.branch'),
	json_extract(t.payload_json,'$.pullRequests'),json_extract(t.payload_json,'$.linkedPullRequest'),json_extract(t.payload_json,'$.branchPullRequest'),
	json_extract(t.payload_json,'$.opens'),json_extract(t.payload_json,'$.createdAt'),p.title,`+paletteLatestUser+` FROM orchestration_v2_projection_threads t
 JOIN projection_projects p ON p.project_id=t.project_id WHERE p.deleted_at IS NULL AND `+paletteOlderWhere, before, projects, projects)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var subjects []paletteSubject
	for rows.Next() {
		var id, project string
		var created, title, branch, links, linked, branchPR, storedOpens any
		var at sql.NullString
		if err = rows.Scan(&id, &title, &branch, &links, &linked, &branchPR, &storedOpens, &created, &project, &at); err != nil {
			return nil, err
		}
		path := fmt.Sprintf("[%d]", len(subjects))
		if id, err = paletteID(id, path+`["id"]`); err != nil {
			return nil, err
		}
		if _, ok := title.(string); !ok {
			return nil, paletteDecodeError("Expected string", path+`["title"]`)
		}
		if _, ok := branch.(string); branch != nil && !ok {
			return nil, paletteDecodeError("Expected string | null", path+`["branch"]`)
		}
		t := object{"id": id, "title": title, "branch": branch}
		for _, pair := range []struct {
			key    string
			stored any
		}{{"pullRequests", links}, {"linkedPullRequest", linked}, {"branchPullRequest", branchPR}} {
			t[pair.key], err = palettePRField(pair.stored, pair.key, settingPath(path, pair.key))
			if err != nil {
				return nil, err
			}
		}
		opensText, valid := storedOpens.(string)
		if storedOpens != nil && !valid {
			return nil, paletteDecodeError("Expected string | null", path+`["opens"]`)
		}
		opens := sql.NullString{String: opensText, Valid: valid}
		createdAt, ok := created.(string)
		if !ok {
			return nil, paletteDecodeError("Expected string", path+`["createdAt"]`)
		}
		activity := at.String
		if !at.Valid {
			activity = createdAt
		}
		subjects = append(subjects, paletteSubjectFor(t, project, rawString(p, "environmentLabel"), paletteUsage(activity, decodePaletteOpens(opens), pick, now)))
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	ids, err := rankPaletteTitles(ctx, query, subjects, 15)
	if err != nil {
		return nil, err
	}
	var candidates []string
	for _, m := range messages {
		id := rawString(m, "threadId")
		if !slices.Contains(ids, id) {
			candidates = append(candidates, id)
		}
	}
	if len(candidates) == 0 {
		return ids, nil
	}
	matched, err := s.exportReaders.QueryContext(ctx, `SELECT t.thread_id FROM orchestration_v2_projection_threads t WHERE `+paletteOlderWhere+` AND t.thread_id IN (SELECT value FROM json_each(?))`, before, projects, projects, jsonValue(candidates))
	if err != nil {
		return nil, err
	}
	defer matched.Close()
	set := map[string]bool{}
	for matched.Next() {
		var id string
		if err = matched.Scan(&id); err != nil {
			return nil, err
		}
		set[id] = true
	}
	if err = matched.Err(); err != nil {
		return nil, err
	}
	n := 0
	for _, id := range candidates {
		if set[id] {
			ids = append(ids, id)
			n++
			if n == 5 {
				break
			}
		}
	}
	return ids, nil
}

func (s *Server) searchThreads(ctx context.Context, p object) (object, error) {
	messages := []object{}
	var err error
	if p["titlesOnly"] != true {
		limit := 50
		if n, ok := p["limit"].(float64); ok {
			limit = int(n)
		}
		messages, err = s.paletteMessages(ctx, rawString(p, "query"), limit, messageSearchOptions{})
		if err != nil {
			return nil, paletteFailure(err)
		}
	}
	result := object{"matches": messages}
	if _, ok := p["olderSettledBefore"]; !ok {
		return result, nil
	}
	ids, err := s.olderPaletteIDs(ctx, p, messages)
	if err != nil {
		return nil, paletteFailure(err)
	}
	tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, paletteFailure(err)
	}
	defer tx.Rollback()
	page, err := readSettledShells(ctx, tx, ids)
	if err != nil {
		return nil, paletteFailure(err)
	}
	result["threads"], result["snapshotSequence"] = page["threads"], page["snapshotSequence"]
	if err = tx.Commit(); err != nil {
		return nil, paletteFailure(err)
	}
	return result, nil
}
