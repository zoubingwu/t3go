package server

import (
	"cmp"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/google/uuid"
)

type pullWatchNews struct{ text, outcome, summary string }

const watchClosing = "Look into each item and act on it as your task requires. This PR stays linked and watched, so do not link, watch, or list it again. End your turn when you are done, and T3 Code wakes you on the next change. When you hand the work back to the user, call unwatch_pull_request first so the thread returns to their inbox."

func terminalPullNews(link, detail object) pullWatchNews {
	number, url := jsJSON(link["number"]), rawString(link, "url")
	state := rawString(detail, "state")
	how, outcome, extra := "was closed without merging", "updated", " If it is reopened, call watch_pull_request to watch it again."
	if state == "merged" {
		how, outcome, extra = "was merged into "+rawString(detail, "baseBranch"), "completed", ""
		if by := rawString(asObject(detail["mergedBy"]), "login"); by != "" {
			how += " by " + by
		}
		if sha := rawString(detail, "mergeCommitSha"); sha != "" {
			how += " as " + sha[:min(7, len(sha))]
		}
	}
	return pullWatchNews{"Pull request #" + number + " (" + url + ") " + how + ", so T3 Code stopped watching it." + extra, outcome, "#" + number + ": " + state + ", stopped watching"}
}

func evaluateWatchChecks(link, detail object) (object, pullWatchNews) {
	w := asObject(link["watch"])
	if state := detail["state"]; state == "closed" || state == "merged" {
		return nil, terminalPullNews(link, detail)
	}
	next := maps.Clone(w)
	head := cmp.Or(rawString(detail, "headSha"), rawString(w, "headSha"))
	moved := w["headSha"] != nil && w["headSha"] != head
	baseline := w["awaitingBaseline"] != nil && !moved
	if head != "" {
		next["headSha"] = head
	}
	checks := providerRows(detail["checks"])
	if len(checks) == 0 {
		return next, pullWatchNews{}
	}
	var required, fresh []object
	failed := []any{}
	pending, unknown, approval := false, false, false
	for _, c := range checks {
		if c["placeholder"] == true {
			unknown = true
			continue
		}
		if c["required"] == true {
			required = append(required, c)
		}
		switch c["status"] {
		case "pending":
			pending = true
		case "action-required":
			approval = true
		case "failure", "cancelled":
			failed = append(failed, c["name"])
			if moved || !slices.Contains(arrayField(w, "failedChecks"), c["name"]) {
				fresh = append(fresh, c)
			}
		}
	}
	if len(fresh) > 0 && baseline && w["checksPending"] != true {
		fresh = nil
	}
	next["failedChecks"] = failed
	if !unknown || pending {
		next["checksPending"] = pending
	}
	if head != "" && !unknown {
		delete(next, "awaitingBaseline")
	}
	gate := required
	if len(gate) == 0 {
		gate = checks
	}
	passed := !approval && !slices.ContainsFunc(gate, func(c object) bool {
		return c["status"] == "failure" || c["status"] == "cancelled" || c["status"] == "pending"
	})
	var names, lines []string
	commit := ""
	if head != "" {
		commit = " on " + head[:min(7, len(head))]
	}
	if len(fresh) > 0 {
		names = append(names, "checks failed")
		lines = append(lines, "- Checks failed"+commit+":")
		for _, c := range fresh[:min(10, len(fresh))] {
			info := "  - " + rawString(c, "name")
			if c["status"] != "failure" {
				info += " (" + rawString(c, "status") + ")"
			}
			if u := rawString(c, "url"); u != "" {
				info += " " + u
			}
			lines = append(lines, info)
		}
		if len(fresh) > 10 {
			lines = append(lines, fmt.Sprintf("  - and %d more", len(fresh)-10))
		}
	}
	if !unknown || !passed {
		next["passed"] = passed
		gateNames := []any{}
		if passed {
			for _, c := range gate {
				gateNames = append(gateNames, c["name"])
			}
		}
		next["passedChecks"] = gateNames
		grew := len(required) > 0 && len(arrayField(w, "passedChecks")) > 0 && slices.ContainsFunc(gateNames, func(v any) bool { return !slices.Contains(arrayField(w, "passedChecks"), v) })
		if passed && (moved || w["passed"] != true || grew) && (!baseline || w["checksPending"] == true && !pending && len(failed) == 0) {
			kind := "check"
			if len(gate) != 1 {
				kind = "checks"
			}
			if len(required) > 0 {
				kind = "required " + kind
			}
			names = append(names, "checks passed")
			lines = append(lines, fmt.Sprintf("- All %d %s passed%s.", len(gate), kind, commit))
		}
	}
	if len(lines) == 0 {
		return next, pullWatchNews{}
	}
	number := jsJSON(link["number"])
	outcome := "completed"
	if len(fresh) > 0 {
		outcome = "failed"
	}
	text := "Update on pull request #" + number + " (" + rawString(link, "url") + "), which T3 Code is watching for you:\n" + strings.Join(lines, "\n") + "\n\n" + watchClosing
	next["wakes"] = 0
	return next, pullWatchNews{text, outcome, "#" + number + ": " + strings.Join(names, ", ")}
}

func (w *pullSyncSweep) observeWatchedPulls(r githubDiscussionRequest, g pullSyncGroup, entries []pullSyncEntry) error {
	var detail object
	for _, e := range entries {
		if e.settled || e.link["watch"] == nil {
			continue
		}
		if detail == nil {
			repo, checks, err := r.coreChecks(w.server.ctx, g.key.number)
			if err != nil {
				return err
			}
			detail = r.details(repo, checks, "")
		}
		next, news := evaluateWatchChecks(e.link, detail)
		if err := w.server.recordPullWatch(g.key, e, next, news); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) recordPullWatch(key threadPullKey, e pullSyncEntry, next object, news pullWatchNews) error {
	before := asObject(e.link["watch"])
	if reflect.DeepEqual(before, next) && news.text == "" {
		return nil
	}
	lock := s.lockQueue(e.thread)
	defer lock.Unlock()
	tx, err := s.db.BeginTx(s.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	thread, err := threadRow(tx, e.thread)
	if err != nil {
		return err
	}
	link := watchedPull(thread, key)
	if thread["archivedAt"] != nil || thread["deletedAt"] != nil || thread["settledAt"] != nil || thread["settledOverride"] == "settled" || !reflect.DeepEqual(link["watch"], before) {
		return nil
	}
	if next == nil {
		link["endedWatch"] = before
		delete(link, "watch")
	} else {
		link["watch"] = next
	}
	uid, ts := uuid.NewString(), now()
	c := sidebarCommand{thread: e.thread, id: "server:pr-watch:" + e.thread + ":" + uid, op: "thread.pull-request-watch.sync"}
	change := threadChange{"thread.pull-request-link-updated", ts, link, changeMeta(nil, nil, thread["providerInstanceId"], nil), thread}
	seq, err := c.applyChangeBatch(tx, []threadChange{change}, ts, 0)
	if err != nil {
		return err
	}
	var start *turn
	if news.text != "" {
		stamp := object{"host": key.host, "repository": key.repository, "number": key.number, "watchStartedAt": before["startedAt"], "headSha": next["headSha"]}
		if next == nil {
			stamp["watchEnded"] = true
		}
		notification := object{"source": object{"kind": "monitor", "pullRequest": stamp}, "outcome": news.outcome, "summary": news.summary}
		input := object{"type": "message.dispatch", "commandId": c.id, "threadId": e.thread, "messageId": "message:pr-watch:" + uid, "text": news.text, "notification": notification, "attachments": []any{}, "createdBy": "agent", "creationSource": "server", "dispatchMode": object{"type": "queue_after_active"}}
		start, seq, err = s.recordServerNotice(tx, c, input, ts, seq)
		if err != nil {
			return err
		}
	}
	if _, err = c.receipt(tx, ts, seq, nil); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if start != nil {
		s.startTurn(start, news.text, nil)
	}
	s.signalStream("shell", false)
	s.signalStream("thread/"+e.thread, false)
	s.settlement.wakeThread(e.thread)
	return nil
}
