package server

import (
	"cmp"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

//go:embed thread_title_prompts.json
var titlePromptData []byte
var titlePrompts struct {
	Initial, InitialCustom, Regenerate, RegenerateCustom string
	Schema                                               json.RawMessage
}

func init() {
	if err := json.Unmarshal(titlePromptData, &titlePrompts); err != nil {
		panic(err)
	}
}

func (s *Server) generateConversationTitle(id, request, payload string) error {
	var effect struct {
		Kind struct{ Type, MessageID string }
	}
	if err := json.Unmarshal([]byte(payload), &effect); err != nil {
		return err
	}
	t, err := threadRow(s.exportReaders, id)
	if err != nil {
		return err
	}
	if asObject(t["titleRegeneration"])["requestId"] != request {
		return nil
	}
	title, problem := s.conversationTitle(t, effect.Kind.Type, effect.Kind.MessageID)
	if err := s.ctx.Err(); err != nil {
		return err
	}
	return s.finishConversationTitle(id, request, effect.Kind.Type, title, problem)
}

func (s *Server) conversationTitle(t object, phase, messageID string) (string, error) {
	project := rawString(t, "projectId")
	var root, projectTitle string
	err := s.exportReaders.QueryRowContext(s.ctx, "SELECT workspace_root,title FROM projection_projects WHERE project_id=? AND deleted_at IS NULL", project).Scan(&root, &projectTitle)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errors.New("This thread's project no longer exists.")
	}
	if err != nil {
		return "", err
	}
	rows, err := storedObjects(s.exportReaders, "", `SELECT payload_json FROM orchestration_v2_projection_messages WHERE thread_id=? AND streaming=0 AND role IN ('user','assistant') AND (?='' OR message_id=?) ORDER BY created_at,rowid`, t["id"], messageID, messageID)
	if err != nil {
		return "", err
	}
	message, files := conversationTitleContext(rows, phase)
	if message == "" && len(files) == 0 {
		return "", errors.New("This thread has no messages to title yet.")
	}
	settings, err := s.threadLaunchSettings(project, nil)
	if err != nil {
		return "", err
	}
	instructions := strings.TrimSpace(rawString(settings, "threadTitleInstructions"))
	template, custom := titlePrompts.Regenerate, titlePrompts.RegenerateCustom
	if phase == "initial" {
		template, custom = titlePrompts.Initial, titlePrompts.InitialCustom
	}
	if instructions != "" {
		template = custom
	}
	prompt := strings.NewReplacer(`"{{previous}}"`, jsJSON(t["title"]), `"{{project}}"`, jsJSON(projectTitle), "{{instructions}}", instructions, "{{message}}", message).Replace(template)
	if len(files) > 0 {
		var lines []string
		for _, f := range files {
			lines = append(lines, fmt.Sprintf("- %s (%s, %v bytes)", f["name"], f["mimeType"], f["sizeBytes"]))
		}
		prompt += "\n\nAttachment metadata:\n" + utf16Prefix(strings.Join(lines, "\n"), 4000)
	}
	cwd := rawString(t, "worktreePath")
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		cwd = root
	}
	model := asObject(settings["textGenerationModelSelection"])
	if !projectProviderEnabled(settings, project, rawString(model, "instanceId")) {
		return "", errors.New("The selected provider is disabled for this project.")
	}
	result, err := s.generateStructuredText(s.ctx, cwd, root, prompt, "ThreadTitleOutput", titlePrompts.Schema, model, settings)
	if err != nil {
		return "", err
	}
	return sanitizeGeneratedTitle(rawString(result, "title"))
}

func sanitizeGeneratedTitle(title string) (string, error) {
	var nested struct{ Title *string }
	if json.Unmarshal([]byte(title), &nested) == nil && nested.Title != nil {
		title = *nested.Title
	}
	title, _, _ = strings.Cut(strings.TrimSpace(title), "\n")
	title = strings.TrimSpace(title)
	if len(title) >= 2 && (title[0] == '\'' || title[0] == '"' || title[0] == 96) && title[0] == title[len(title)-1] && !strings.Contains(title[1:len(title)-1], title[:1]) {
		title = title[1 : len(title)-1]
	}
	title = strings.Join(strings.Fields(title), " ")
	if strings.EqualFold(title, "title") {
		return "", errors.New(`The model returned the placeholder title "title".`)
	}
	if jsLength(title) > 120 {
		title = strings.TrimSpace(utf16Prefix(title, 117)) + "..."
	}
	return cmp.Or(title, "New thread"), nil
}

func (s *Server) finishConversationTitle(id, request, phase, title string, problem error) error {
	tx, err := s.db.BeginTx(s.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	thread, err := threadRow(tx, id)
	if err != nil {
		return err
	}
	if asObject(thread["titleRegeneration"])["requestId"] != request {
		return nil
	}
	ts := now()
	c := sidebarCommand{id: request + ":title-complete", op: "thread.title.regeneration.complete", thread: id}
	outcome := object{"status": "unchanged", "requestId": request, "completedAt": ts}
	if problem != nil {
		lines := strings.Split(strings.TrimSpace(problem.Error()), "\n")
		detail := cmp.Or(strings.TrimSpace(lines[len(lines)-1]), "Title generation failed.")
		if jsLength(detail) > 300 {
			detail = utf16Prefix(detail, 299) + "…"
		}
		outcome["status"], outcome["message"] = "failed", detail
	} else if title != "New thread" && (phase == "initial" || title != strings.TrimSpace(rawString(thread, "title"))) {
		outcome["status"] = "renamed"
		thread["title"], thread["titleRenamed"] = title, false
		c.provider = &providerCommand{apply: &providerEffect{Type: applyThreadTitle, Title: title}}
	}
	if phase == "regenerate" {
		thread["lastTitleRegeneration"] = outcome
	}
	thread["updatedAt"], thread["titleRegeneration"] = ts, nil
	change := threadChange{"thread.metadata-updated", ts, thread, changeMeta(nil, nil, thread["providerInstanceId"], nil), thread}
	if _, err := c.commitChanges(tx, []threadChange{change}, ts, 0); err != nil {
		return err
	}
	s.signalStream("shell", false)
	s.signalStream("thread/"+id, false)
	return nil
}
