package server

import "strings"

func issueTimeline(closing, items []any) ([]any, []any) {
	links, events := []any{}, []any{}
	byKey := map[string]int{}
	add := func(row object, closes bool) {
		if row == nil {
			return
		}
		repo := rawString(asObject(row["repository"]), "nameWithOwner")
		key := strings.ToLower(repo) + "#" + jsJSON(row["number"])
		state := strings.ToLower(str(row, "state"))
		if state != "closed" && state != "merged" {
			state = "open"
		}
		link := object{"repository": repo, "number": row["number"], "title": row["title"], "url": row["url"], "state": state, "isDraft": row["isDraft"] == true, "closesIssue": closes}
		if i, ok := byKey[key]; ok {
			if closes {
				links[i] = link
			}
			return
		}
		byKey[key] = len(links)
		links = append(links, link)
	}
	for _, v := range closing {
		add(asObject(v), true)
	}
	for _, v := range items {
		row := asObject(v)
		source := asObject(row["source"])
		if row["__typename"] == "CrossReferencedEvent" && source["__typename"] == "PullRequest" {
			add(source, false)
		}
		if event := issueEvent(row); event != nil {
			events = append(events, event)
		}
	}
	return links, events
}

func issueEvent(row object) object {
	id, at := githubText(row, "id"), githubText(row, "createdAt")
	if id == nil || at == nil {
		return nil
	}
	e := object{"id": id, "createdAt": at, "actor": githubIssueActor(asObject(row["actor"])), "detail": nil}
	switch row["__typename"] {
	case "ClosedEvent":
		e["kind"] = "closed"
	case "ReopenedEvent":
		e["kind"] = "reopened"
	case "LabeledEvent", "UnlabeledEvent", "AssignedEvent", "UnassignedEvent":
		e["kind"] = strings.ToLower(strings.TrimSuffix(str(row, "__typename"), "Event"))
		if e["kind"] == "assigned" || e["kind"] == "unassigned" {
			e["detail"] = githubText(asObject(row["assignee"]), "login")
		} else {
			e["detail"] = githubText(asObject(row["label"]), "name")
		}
	case "RenamedTitleEvent":
		e["kind"], e["detail"] = "renamed", githubText(row, "currentTitle")
	case "CrossReferencedEvent":
		e["kind"] = "referenced"
		s := asObject(row["source"])
		repo := githubText(asObject(s["repository"]), "nameWithOwner")
		num, _ := s["number"].(float64)
		if (s["__typename"] == "PullRequest" || s["__typename"] == "Issue") && repo != nil && num > 0 {
			e["detail"] = repo.(string) + "#" + jsJSON(num)
			if url := githubText(s, "url"); url != nil {
				kind := "issue"
				if s["__typename"] == "PullRequest" {
					kind = "pull-request"
				}
				e["reference"] = object{"repository": repo, "number": num, "kind": kind, "url": url}
			}
		}
	default:
		return nil
	}
	return e
}
