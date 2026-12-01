package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"

	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
)

var (
	cafePull      = regexp.MustCompile(`^/([^/]+/[^/]+)/pulls?/([0-9]+)(?:/|$)`)
	githubPull    = regexp.MustCompile(`^/([^/]+/[^/]+)/pull/([0-9]+)(?:/|$)`)
	gitlabPull    = regexp.MustCompile(`^/([^/]+(?:/[^/]+)+)/-/merge_requests/([0-9]+)(?:/|$)`)
	bitbucketPull = regexp.MustCompile(`^/([^/]+/[^/]+)/pull-requests/([0-9]+)(?:/|$)`)
	forgejoPull   = regexp.MustCompile(`^/([^/]+(?:/[^/]+)+)/pulls/([0-9]+)(?:/|$)`)
	azurePull     = regexp.MustCompile(`^/((?:[^/]+/)*_git/[^/]+)/pullrequest/([0-9]+)(?:/|$)`)
	azureSSHRepo  = regexp.MustCompile(`^(?:ssh\.dev\.azure\.com|vs-ssh\.visualstudio\.com)/v3/([^/]+)/([^/]+)/([^/]+)$`)
	azureOldRepo  = regexp.MustCompile(`^([^.]+)\.visualstudio\.com/(?:defaultcollection/)?([^/]+)/_git/([^/]+)$`)
)

type legacyPull struct {
	repository, url string
	number          float64
}

func parseLegacyPull(raw string, strict bool) (legacyPull, bool) {
	var fields map[string]any
	if json.Unmarshal([]byte(raw), &fields) != nil {
		return legacyPull{}, false
	}
	repository, _ := fields["repository"].(string)
	link, _ := fields["url"].(string)
	number, _ := fields["number"].(float64)
	trim := func(s string) string { return strings.Trim(s, jsWhitespace) }
	if trim(repository) == "" || trim(link) == "" || number < 1 || math.Trunc(number) != number {
		return legacyPull{}, false
	}
	if strict {
		project, _ := fields["projectId"].(string)
		if trim(project) == "" || number > 9007199254740991 {
			return legacyPull{}, false
		}
		repository = trim(repository)
		link = trim(link)
	}
	return legacyPull{repository, link, number}, true
}
func canonicalLegacyRepo(key string) string {
	key = azureSSHRepo.ReplaceAllString(key, "dev.azure.com/$1/$2/_git/$3")
	return azureOldRepo.ReplaceAllString(key, "dev.azure.com/$1/$2/_git/$3")
}

// Only links that carried an authority or canonicalized to Azure overrode the saved repository.
func (p legacyPull) key() (string, string) {
	fallback := strings.ToLower(strings.Trim(p.repository, jsWhitespace))
	u, err := weburl.Parse(p.url)
	if err != nil || u.Hostname() == "" {
		return "unknown", fallback
	}
	host := strings.ToLower(u.Hostname())
	if u.Scheme() != "http" && u.Scheme() != "https" {
		return host, fallback
	}
	var match []string
	authority := false
	path := u.Pathname()
	hasLabel := func(apex, label string) bool {
		return host == apex || strings.HasSuffix(host, "."+apex) || strings.Contains("."+host+".", "."+label+".")
	}
	if host == "git.cafe" || host == "staging.git.cafe" {
		match = cafePull.FindStringSubmatch(path)
	} else {
		if hasLabel("github.com", "github") {
			match = githubPull.FindStringSubmatch(path)
		}
		if match == nil {
			match = forgejoPull.FindStringSubmatch(path)
			authority = match != nil
		}
		if match == nil {
			match = gitlabPull.FindStringSubmatch(path)
		}
		if match == nil && hasLabel("bitbucket.org", "bitbucket") {
			match = bitbucketPull.FindStringSubmatch(path)
		}
	}
	if match == nil {
		match = azurePull.FindStringSubmatch(u.Pathname())
		authority = u.Port() != ""
	}
	if match == nil {
		return host, fallback
	}
	n, err := strconv.ParseFloat(match[2], 64)
	if err != nil || n > 9007199254740991 || n != p.number {
		return host, fallback
	}
	repo := strings.ToLower(match[1])
	if !authority && !strings.HasPrefix(canonicalLegacyRepo(host+"/"+repo), "dev.azure.com/") {
		return host, fallback
	}
	if authority {
		host = strings.ToLower(u.Host())
	}
	h, r, _ := strings.Cut(canonicalLegacyRepo(host+"/"+repo), "/")
	return h, r
}

func backfillV1PullRequests(tx *sql.Tx, script string) error {
	schema, _, _ := strings.Cut(script, "-- backfill v1 pull requests")
	if _, err := tx.Exec(schema); err != nil {
		return err
	}
	rows, err := tx.Query("SELECT thread_id,updated_at,linked_pull_request_json FROM projection_threads WHERE linked_pull_request_json IS NOT NULL")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, at, raw string
		if err := rows.Scan(&id, &at, &raw); err != nil {
			return err
		}
		p, ok := parseLegacyPull(raw, false)
		if !ok {
			continue
		}
		host, repo := p.key()
		if _, err := tx.Exec(`INSERT OR IGNORE INTO projection_thread_pull_requests(thread_id,host,repository,number,url,source,linked_at,snapshot_json,stack_json) VALUES(?,?,?,?,?,'manual',?,NULL,NULL)`, id, host, repo, p.number, p.url, at); err != nil {
			return err
		}
	}
	return rows.Err()
}

func canonicalizePullRequests(tx *sql.Tx, script string) error {
	q := migrationQueries(script)
	for _, source := range []struct {
		read, update string
		start        any
	}{{"threads", "update_thread", ""}, {"events", "update_event", int64(0)}} {
		after := source.start
		for {
			rows, err := tx.Query(q[source.read], after)
			if err != nil {
				return err
			}
			type update struct {
				key     any
				payload string
			}
			var batch []update
			for rows.Next() {
				var id, at any
				var raw string
				if err := rows.Scan(&id, &raw, &at); err != nil {
					rows.Close()
					return err
				}
				p, ok := parseLegacyPull(raw, true)
				date, isString := at.(string)
				if !ok || !isString {
					rows.Close()
					return errors.New("invalid historical linked pull request")
				}
				host, repo := p.key()
				// The official encoder preserves this field order, including explicit nulls.
				var encoded string
				if err := tx.QueryRow(`SELECT json_array(json_object('host',?,'repository',?,'number',?,'url',?,'source','manual','linkedAt',?,'snapshot',NULL,'stack',NULL))`, host, repo, int64(p.number), p.url, date).Scan(&encoded); err != nil {
					rows.Close()
					return err
				}
				batch = append(batch, update{id, encoded})
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			for _, row := range batch {
				if _, err := tx.Exec(q[source.update], row.payload, row.key); err != nil {
					return err
				}
				after = row.key
			}
			if len(batch) < 500 {
				break
			}
		}
	}
	return nil
}
