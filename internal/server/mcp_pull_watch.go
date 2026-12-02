package server

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"slices"
	"sync"

	"github.com/google/uuid"
)

//go:embed mcp_pull_watch_tools.json
var pullWatchSchema []byte

var pullWatchTools = sync.OnceValue(func() []object {
	var tools []object
	if err := json.Unmarshal(pullWatchSchema, &tools); err != nil {
		panic(err)
	}
	return tools
})

func (s *Server) mcpWatchVisible(ctx context.Context, thread string) bool {
	if thread == "" {
		return true
	}
	var sub bool
	err := s.exportReaders.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM orchestration_v2_projection_threads WHERE thread_id=? AND json_extract(payload_json,'$.lineage.relationshipToParent')='subagent')`, thread).Scan(&sub)
	return err == nil && !sub
}

func watchedPull(thread object, key threadPullKey) object {
	links := storedPullLinks(thread)
	i := pullLinkIndex(links, key)
	if i >= 0 && visiblePullLink(links[i]) {
		return asObject(links[i])
	}
	return nil
}

func (w mcpPullLinkWriter) setWatching(ctx context.Context, args object, name string) object {
	thread := w.thread
	project, err := projectFrom(w.s.exportReaders, rawString(thread, "projectId"))
	if err != nil {
		return mcpTextError("Could not read this thread's project.")
	}
	target, why := w.s.resolveLinkedPull(ctx, project, args)
	if why != "" {
		return mcpTextError(why)
	}
	watching := name == "watch_pull_request"
	if watching && asObject(thread["lineage"])["relationshipToParent"] == "subagent" {
		return mcpTextError("This thread is a subagent, so it cannot watch pull requests. Its parent thread owns the pull request: finish your task and report back instead.")
	}
	link := watchedPull(thread, target.key)
	wasWatching := link["watch"] != nil
	result := target.identity()
	result["wasWatching"] = wasWatching
	encode := func() object {
		return mcpToolResult(mcpResultJSON(storageContracts.Roots["peer-result:"+name], result))
	}
	cmd := target.identity()
	delete(cmd, "url")
	threadID := rawString(thread, "id")
	cmd["threadId"], cmd["type"], cmd["commandId"] = threadID, "thread.pull-request.watch", "server:mcp-pr-watch:"+threadID+":"+uuid.NewString()
	cmd["watching"] = watching
	if watching {
		cmd["link"] = object{"url": target.url, "source": "agent"}
		if until := args["until"]; until != nil {
			cmd["until"] = until
		}
		state := rawString(asObject(link["snapshot"]), "state")
		if !wasWatching && state != "merged" {
			ref := target.identity()
			ref["projectId"] = thread["projectId"]
			r, err := w.s.pullRequestReader(ctx, "summary", ref)
			if err == nil {
				var raw object
				raw, err = r.readActionSummary(ctx, target.key.number)
				if err == nil {
					summary := githubSummaryReading(raw, target.key.host)
					state = rawString(summary, "state")
					if state == "open" {
						cmd["checksPending"] = summary["checksState"] == "pending"
						if v := summary["checksState"]; v != nil {
							result["checksState"] = v
						}
					}
				}
			}
			var f *rpcFailure
			if err != nil && (!errors.As(err, &f) || f.value["_tag"] != "PullRequestOperationError") {
				return mcpPullFailure(err)
			}
			if err != nil {
				state = ""
			}
		}
		if state == "merged" || !wasWatching && state == "closed" {
			result["watching"], result["state"] = false, state
			result["next"] = "This PR is already " + state + ", so there is nothing to watch. Report that and end your turn."
			return encode()
		}
	}
	if _, err := w.s.changeThreadAs(cmd, &w.limits); err != nil {
		return mcpTextError(err.Error())
	}
	current, err := threadRow(w.s.exportReaders, threadID)
	if err != nil {
		return mcpTextError(err.Error())
	}
	result["watching"] = watchedPull(current, target.key)["watch"] != nil
	if result["checksState"] == "passing" {
		result["next"] = "Checks already pass on this head, so no wake will come for them. Act on that now; the watch still wakes you on later changes."
	}
	return encode()
}

func newPullWatch(link, cmd object, ts string) object {
	w := object{"startedAt": ts, "headSha": nil, "failedChecks": []any{}, "passed": false, "passedChecks": []any{},
		"conflicting": false, "awaitingBaseline": "all", "remarksThrough": ts, "remarkIds": []any{}, "wakes": 0}
	ended := asObject(link["endedWatch"])
	if ended != nil {
		delete(w, "awaitingBaseline")
		for _, k := range []string{"headSha", "failedChecks", "passed", "passedChecks", "conflicting", "rebaseRequired", "awaitingBaseline", "owedChecks", "awaitingApproval", "approvalAnnounced", "checksAwaitedSince"} {
			if v, ok := ended[k]; ok {
				w[k] = v
			}
		}
	}
	pending, ok := cmd["checksPending"].(bool)
	if !ok {
		pending = asObject(link["snapshot"])["checksState"] == "pending" || ended["checksPending"] == true
	}
	if pending {
		w["checksPending"] = true
	}
	return w
}

func setThreadPullWatch(thread, cmd object, ts string) (string, object, string, error) {
	const event = "thread.pull-request-synced"
	key := storedPullKey(cmd)
	links := storedPullLinks(thread)
	i := pullLinkIndex(links, key)
	link := watchedPull(thread, key)
	if link == nil {
		source := asObject(cmd["link"])
		if cmd["watching"] != true || source == nil {
			return event, thread, "", nil
		}
		link = key.link(rawString(source, "url"), source["source"], ts)
		if i >= 0 {
			old := asObject(links[i])
			for _, k := range []string{"endedWatch", "repositoryWebUrl"} {
				if v, ok := old[k]; ok {
					link[k] = v
				}
			}
			links = slices.Delete(links, i, i+1)
		}
		if url := source["repositoryWebUrl"]; url != nil {
			link["repositoryWebUrl"] = url
		}
		links = append(links, link)
	}
	watch := asObject(link["watch"])
	if cmd["watching"] == true {
		if watch == nil {
			watch = newPullWatch(link, cmd, ts)
		} else if cmd["until"] == nil || cmd["until"] == watch["until"] || cmd["until"] == "checks" && watch["until"] == nil {
			return event, thread, "", nil
		}
		if cmd["until"] == "merged" {
			watch["until"] = "merged"
		} else if cmd["until"] == "checks" {
			delete(watch, "until")
		}
		link["watch"] = watch
		delete(link, "endedWatch")
	} else if watch != nil {
		link["endedWatch"] = watch
		delete(link, "watch")
	} else {
		return event, thread, "", nil
	}
	thread["pullRequests"], thread["updatedAt"] = links, ts
	return event, thread, "", nil
}
