package server

import (
	"database/sql"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"modernc.org/sqlite"
)

func migrateMessageSearch(tx *sql.Tx, id int, script string) error {
	if id == 69 {
		create, fill, ok := strings.Cut(script, "-- create search triggers")
		if !ok {
			return errors.New("invalid search index migration")
		}
		if _, err := tx.Exec(create); err != nil {
			var sq *sqlite.Error
			if errors.As(err, &sq) && sq.Code() == 1 {
				return nil
			}
			return err
		}
		if err := installSearchTriggers(tx, false); err != nil {
			return err
		}
		_, err := tx.Exec(fill)
		return err
	}
	alter, _, ok := strings.Cut(script, "-- replace search triggers")
	if !ok {
		return errors.New("invalid search trigger migration")
	}
	if alter != "" {
		if _, err := tx.Exec(alter); err != nil {
			return err
		}
	}
	var hasIndex bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='orchestration_v2_message_search')").Scan(&hasIndex); err != nil {
		return err
	}
	if hasIndex {
		if err := installSearchTriggers(tx, true); err != nil {
			return err
		}
	}
	if id == 81 {
		return backfillReadableMessages(tx)
	}
	return nil
}

func installSearchTriggers(tx *sql.Tx, replace bool) error {
	if replace {
		if _, err := tx.Exec(`DROP TRIGGER orchestration_v2_message_search_insert;
   DROP TRIGGER orchestration_v2_message_search_update;
   DROP TRIGGER orchestration_v2_message_search_delete;`); err != nil {
			return err
		}
	}
	var readable bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('orchestration_v2_projection_messages') WHERE name='search_text')").Scan(&readable); err != nil {
		return err
	}
	file := "migrations/message_search_original.sql"
	if readable {
		file = "migrations/message_search_readable.sql"
	}
	raw, err := migrationFiles.ReadFile(file)
	if err != nil {
		return err
	}
	_, err = tx.Exec(string(raw))
	return err
}

func backfillReadableMessages(tx *sql.Tx) error {
	after := ""
	for {
		rows, err := tx.Query(`SELECT message_id,json_extract(payload_json,'$.text')
   FROM orchestration_v2_projection_messages WHERE message_id>?
   AND payload_json LIKE '%t3-citation://%' AND json_type(payload_json,'$.text')='text'
   ORDER BY message_id LIMIT 500`, after)
		if err != nil {
			return err
		}
		type change struct{ id, text string }
		var changes []change
		count := 0
		for rows.Next() {
			var text string
			if err := rows.Scan(&after, &text); err != nil {
				rows.Close()
				return err
			}
			if result := readableMessage(text); result != text {
				changes = append(changes, change{after, result})
			}
			count++
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, row := range changes {
			if _, err := tx.Exec("UPDATE orchestration_v2_projection_messages SET search_text=? WHERE message_id=?", row.text, row.id); err != nil {
				return err
			}
		}
		if count < 500 {
			return nil
		}
	}
}

const citationOpen = "[Assistant quote]("
const jsWhitespace = " \t\n\v\f\r\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff"

var citationLink = regexp.MustCompile(`\[Assistant quote\]\(t3-citation://v1/[^)` + jsWhitespace + `]+\)`)
var labelLink = regexp.MustCompile(`(!?\[)([^\]\n]*)(\]\([^)` + jsWhitespace + `]*\))`)
var escapedLabel = regexp.MustCompile(`\\([\\*_~&])|&#9[13];`)
var citationOffset = regexp.MustCompile(`^[0-9]{1,16}$`)

func jsLength(value string) int {
	n := 0
	for _, r := range value {
		n += utf16.RuneLen(r)
	}
	return n
}
func messageSearchText(text string) any {
	if readable := readableMessage(text); readable != text {
		return readable
	}
	return nil
}

func readableMessage(value string) string {
	text := citationLink.ReplaceAllStringFunc(value, readableCitation)
	return labelLink.ReplaceAllStringFunc(text, func(link string) string {
		label := labelLink.FindStringSubmatch(link)[2]
		decoded := escapedLabel.ReplaceAllStringFunc(label, func(escape string) string {
			switch escape {
			case "&#91;":
				return "["
			case "&#93;":
				return "]"
			default:
				return escape[1:]
			}
		})
		if decoded == label {
			return link
		}
		return decoded
	})
}

type assistantCitation struct {
	Version       int     `json:"version"`
	EnvironmentID string  `json:"environmentId"`
	ThreadID      string  `json:"threadId"`
	MessageID     string  `json:"messageId"`
	Text          string  `json:"text"`
	Comment       *string `json:"comment,omitempty"`
	Start         int64   `json:"start"`
	End           int64   `json:"end"`
	Prefix        string  `json:"prefix"`
	Suffix        string  `json:"suffix"`
}

func readableCitation(link string) string {
	c := parseCitation(link)
	if c == nil {
		return link
	}
	if c.Comment != nil {
		return c.Text + "\nComment: " + *c.Comment
	}
	return c.Text
}
func parseCitation(link string) *assistantCitation {
	href := link[len(citationOpen) : len(link)-1]
	if jsLength(href) > 9*(8000+8000+3*4096+2*32)+1000 {
		return nil
	}
	u, err := url.Parse(href)
	if err != nil || u.Host != "v1" || u.Fragment != "" {
		return nil
	}
	parts := strings.Split(strings.TrimPrefix(u.EscapedPath(), "/"), "/")
	if len(parts) != 3 {
		return nil
	}
	for i, part := range parts {
		id, err := url.PathUnescape(part)
		if err != nil || !utf8.ValidString(id) || id == "." || id == ".." {
			return nil
		}
		id = strings.Trim(id, jsWhitespace)
		parts[i] = id
		if id == "" || jsLength(id) > 4096 {
			return nil
		}
	}
	params := citationParams(u.RawQuery)
	if len(params) != 5 && len(params) != 6 {
		return nil
	}
	for _, key := range []string{"text", "prefix", "suffix", "start", "end"} {
		if len(params[key]) != 1 {
			return nil
		}
	}
	comment, present := params["comment"]
	if present && (len(comment) != 1 || jsLength(comment[0]) > 8000) || !present && len(params) != 5 {
		return nil
	}
	first, last := params.Get("start"), params.Get("end")
	if !citationOffset.MatchString(first) || !citationOffset.MatchString(last) {
		return nil
	}
	start, _ := strconv.ParseInt(first, 10, 64)
	end, _ := strconv.ParseInt(last, 10, 64)
	text := params.Get("text")
	if end <= start || end > 9007199254740991 || jsLength(text) > 8000 || strings.Trim(text, jsWhitespace) == "" || jsLength(params.Get("prefix")) > 32 || jsLength(params.Get("suffix")) > 32 {
		return nil
	}
	c := &assistantCitation{Version: 1, EnvironmentID: parts[0], ThreadID: parts[1], MessageID: parts[2], Text: text, Start: start, End: end, Prefix: params.Get("prefix"), Suffix: params.Get("suffix")}
	if present {
		c.Comment = &comment[0]
	}
	return c
}

// Web URLSearchParams keeps stray percent signs and treats ';' like ordinary text.
func citationParams(query string) url.Values {
	decode := func(input string) string {
		if decoded, err := url.QueryUnescape(input); err == nil {
			return strings.ToValidUTF8(decoded, "�")
		}
		var result strings.Builder
		for i := 0; i < len(input); i++ {
			switch input[i] {
			case '+':
				result.WriteByte(' ')
			case '%':
				if i+3 <= len(input) {
					if decoded, err := url.PathUnescape(input[i : i+3]); err == nil && len(decoded) == 1 {
						result.WriteByte(decoded[0])
						i += 2
						continue
					}
				}
				result.WriteByte('%')
			default:
				result.WriteByte(input[i])
			}
		}
		return strings.ToValidUTF8(result.String(), "�")
	}
	params := url.Values{}
	for part := range strings.SplitSeq(query, "&") {
		if part != "" {
			key, val, _ := strings.Cut(part, "=")
			params.Add(decode(key), decode(val))
		}
	}
	return params
}
