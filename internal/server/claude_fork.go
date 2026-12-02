package server

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/google/uuid"
)

func claudeTranscriptPath(home, session string) (string, error) {
	if _, err := uuid.Parse(session); err != nil {
		return "", err
	}
	projects := filepath.Join(home, "projects")
	dirs, err := os.ReadDir(projects)
	if err != nil {
		return "", err
	}
	for _, dir := range dirs {
		if !dir.IsDir() {
			continue
		}
		path := filepath.Join(projects, dir.Name(), session+".jsonl")
		info, err := os.Lstat(path)
		if err == nil && info.Mode().IsRegular() {
			return path, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("Claude session %s not found", session)
}

func remapClaudeForkMessage(row object, ids map[string]string, source, target, id, parent string) string {
	row["parentUuid"] = nil
	if parent != "" {
		row["parentUuid"] = parent
	}
	if row["logicalParentUuid"] != nil {
		logical := ids[rawString(row, "logicalParentUuid")]
		row["logicalParentUuid"] = nil
		if logical != "" {
			row["logicalParentUuid"] = logical
		}
	}
	next := uuid.NewString()
	ids[id] = next
	row["uuid"], row["sessionId"], row["isSidechain"] = next, target, false
	row["forkedFrom"] = object{"sessionId": source, "messageUuid": id}
	for _, key := range []string{"teamName", "agentName", "sessionKind", "slug", "sourceToolAssistantUUID", "summarizedTurnPromptUuids", "droppedPromptUuids", "turnAttributionKey"} {
		delete(row, key)
	}
	return next
}

// Copy the native history before starting the child, so the CLI can resume it by ID.
func forkClaudeTranscript(ctx context.Context, home, source, cursor, target string) (string, string, error) {
	path, err := claudeTranscriptPath(home, source)
	if err != nil {
		return "", "", err
	}
	in, err := os.OpenFile(path, os.O_RDONLY|nofollowFlag|nonblockFlag, 0)
	if err != nil {
		return "", "", err
	}
	defer in.Close()
	dir := filepath.Dir(path)
	out, err := os.CreateTemp(dir, ".t3go-fork-*")
	if err != nil {
		return "", "", err
	}
	defer os.Remove(out.Name())
	defer out.Close()
	writer := bufio.NewWriter(out)
	enc := json.NewEncoder(writer)
	ids := map[string]string{}
	var head, title, firstPrompt string
	var suppressed bool
	var extras []object
	lines := bufio.NewScanner(in)
	lines.Buffer(make([]byte, 65536), 64<<20)
	for lines.Scan() {
		if err := ctx.Err(); err != nil {
			return "", "", err
		}
		var row object
		if json.Unmarshal(lines.Bytes(), &row) != nil || row["isSidechain"] == true {
			continue
		}
		id := rawString(row, "uuid")
		switch row["type"] {
		case "custom-title":
			title = rawString(row, "customTitle")
			continue
		case "history-suppression":
			suppressed = true
			continue
		case "tools-used", "content-replacement", "atis-latch", "relocated":
			if row["sessionId"] == source {
				row["sessionId"] = target
				extras = append(extras, row)
			}
			continue
		case "user", "assistant", "system", "attachment", "progress":
		default:
			continue
		}
		if head != "" || id == "" {
			continue
		}
		parent := ids[rawString(row, "parentUuid")]
		if row["type"] == "progress" {
			ids[id] = parent
			continue
		}
		if firstPrompt == "" && row["type"] == "user" {
			firstPrompt = rawString(asObject(row["message"]), "content")
		}
		next := remapClaudeForkMessage(row, ids, source, target, id, parent)
		if id == cursor {
			head, row["timestamp"] = next, now()
		}
		if err := enc.Encode(row); err != nil {
			return "", "", err
		}
	}
	if err := lines.Err(); err != nil {
		return "", "", err
	}
	if head == "" {
		return "", "", fmt.Errorf("message %s not found in Claude session %s", cursor, source)
	}
	if suppressed {
		extras = append(extras, object{"type": "history-suppression", "sessionId": target, "cause": "fork_inherit", "ts": now()})
	}
	title = cmp.Or(title, firstPrompt, "Forked session")
	extras = append(extras, object{"type": "custom-title", "sessionId": target, "customTitle": title + " (fork)", "uuid": uuid.NewString(), "timestamp": now()})
	for _, row := range extras {
		if err := enc.Encode(row); err != nil {
			return "", "", err
		}
	}
	if err := writer.Flush(); err != nil {
		return "", "", err
	}
	if err := out.Close(); err != nil {
		return "", "", err
	}
	path = filepath.Join(dir, target+".jsonl")
	if err := os.Rename(out.Name(), path); err != nil {
		return "", "", err
	}
	return path, head, nil
}
