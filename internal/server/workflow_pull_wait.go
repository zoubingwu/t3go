package server

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"
)

type workflowWatchClock struct{ last, withoutChecks time.Time }

func workflowPullStanding(detail object) object {
	checks := arrayField(detail, "checks")
	required := slices.ContainsFunc(checks, func(v any) bool { c := asObject(v); return c["placeholder"] != true && c["required"] == true })
	state := "none"
	for _, v := range checks {
		c := asObject(v)
		if c["placeholder"] == true || required && c["required"] != true {
			continue
		}
		if state == "none" {
			state = "passing"
		}
		switch c["status"] {
		case "pending":
			state = "pending"
		case "failure", "cancelled", "action-required":
			if state != "pending" {
				state = "failing"
			}
		}
	}
	return object{"state": detail["state"], "checks": state, "mergeability": detail["mergeability"], "url": detail["url"]}
}

type workflowPullWatch struct {
	run, name, token string
	watch            struct {
		Until       string
		PullRequest object
	}
}

func (s *Server) pollWorkflowPullWatches(ctx context.Context, clocks map[string]workflowWatchClock) error {
	rows, err := s.exportReaders.QueryContext(ctx, `SELECT run_id,name,token,watch_json FROM workflow_waits
	WHERE signalled_at IS NULL AND json_extract(watch_json,'$.kind')='pullRequest' ORDER BY opened_at,rowid`)
	if err != nil {
		return err
	}
	var waits []workflowPullWatch
	for rows.Next() {
		var w workflowPullWatch
		var raw []byte
		if err = rows.Scan(&w.run, &w.name, &w.token, &raw); err != nil {
			rows.Close()
			return err
		}
		if err = json.Unmarshal(raw, &w.watch); err != nil {
			rows.Close()
			return err
		}
		waits = append(waits, w)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	at := time.Now()
	live := map[string]bool{}
	for _, w := range waits {
		live[w.token] = true
		clock := clocks[w.token]
		if at.Sub(clock.last) < time.Minute {
			continue
		}
		clock.last = at
		clocks[w.token] = clock
		value, err := s.workflowPullStep(ctx, w.run, w.name, "pulls.read", object{"address": w.watch.PullRequest})
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			fmt.Fprintln(os.Stderr, "poll workflow pull request:", err)
			continue
		}
		standing := workflowPullStanding(asObject(value))
		if standing["checks"] != "none" {
			clock.withoutChecks = time.Time{}
		} else if clock.withoutChecks.IsZero() {
			clock.withoutChecks = at
		}
		clocks[w.token] = clock
		ready := standing["checks"] != "pending" && (standing["checks"] != "none" || at.Sub(clock.withoutChecks) >= 2*time.Minute)
		if standing["state"] == "open" && (w.watch.Until != "checks" || !ready) {
			continue
		}
		if _, err = s.wakeWorkflowToken(ctx, w.run, w.name, w.token, json.RawMessage(jsonValue(standing))); err != nil {
			return err
		}
		delete(clocks, w.token)
	}
	maps.DeleteFunc(clocks, func(token string, _ workflowWatchClock) bool { return !live[token] })
	return ctx.Err()
}
