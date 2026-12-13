package server

import (
	"database/sql"
	"errors"
	"fmt"
	"hash/maphash"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

var launchEscapes = strings.NewReplacer("+", "%20", "%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*")

func launchIDPart(id string) string {
	return launchEscapes.Replace(url.QueryEscape(id))
}

type threadLaunchFailure struct {
	*rpcFailure
	operation string
	cause     any
}

func (e *threadLaunchFailure) Unwrap() error { return e.rpcFailure }
func launchFailure(p object, operation string, cause any) error {
	id := rawString(p, "commandId")
	detail := object{"name": "ThreadLaunchError", "message": fmt.Sprintf("Thread launch %s failed during %s.", id, operation), "cause": cause}
	failure := object{"_tag": "OrchestrationV2ThreadLaunchError", "commandId": id, "projectId": p["projectId"], "message": "Failed to launch thread", "cause": detail}
	if asObject(cause)["name"] == "OrchestratorThreadAlreadyExistsError" {
		failure["threadIdTaken"] = true
	}
	return &threadLaunchFailure{&rpcFailure{failure}, operation, cause}
}

type projectionWriteError struct {
	event string
	err   error
}

func (e *projectionWriteError) Error() string { return e.err.Error() }
func (e *projectionWriteError) Unwrap() error { return e.err }

type launchDispatchError struct{ cause object }

func (e *launchDispatchError) Error() string { return rawString(e.cause, "message") }

type threadLaunchReceipt struct{ id, op, status, detail string }

func (s *Server) launchReceipt(cmd string) (threadLaunchReceipt, error) {
	var r threadLaunchReceipt
	err := s.db.QueryRow("SELECT aggregate_id,command_type,status,coalesce(error,'Previously rejected.') FROM orchestration_command_receipts WHERE aggregate_kind='thread' AND command_id=?", cmd).Scan(&r.id, &r.op, &r.status, &r.detail)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return r, err
}

func (s *Server) launch(p object) (object, error) {
	return s.launchWithOrigin(p, nil)
}

func (s *Server) launchWithOrigin(p object, origin *mcpLaunchOrigin) (out object, launchErr error) {
	command, project := rawString(p, "commandId"), rawString(p, "projectId")
	if msg := s.clones.launchBlock(project); msg != "" {
		return nil, launchFailure(p, "resolve-project", namedCause("OrchestrationDispatchCommandError", msg, nil))
	}
	lock := &s.launchLocks[maphash.String(gitSlotSeed, command)%uint64(len(s.launchLocks))]
	lock.Lock()
	defer lock.Unlock()
	var root, title string
	projectErr := s.db.QueryRow("SELECT workspace_root,title FROM projection_projects WHERE project_id=? AND deleted_at IS NULL", project).Scan(&root, &title)
	receipt, receiptErr := s.launchReceipt(command)
	id := rawString(p, "threadId")
	strategy := asObject(p["workspaceStrategy"])
	scratchRoot, _ := s.scratchRoot()
	isScratch := scratchRoot == root
	if origin == nil && !isScratch && projectErr == nil && strategy["type"] == "worktree" && len(arrayField(strategy, "repositories")) == 0 {
		// A client can request a worktree in a plain folder. An agent must get the checkout it requested.
		if _, err := os.Stat(filepath.Join(root, ".git")); os.IsNotExist(err) && gitRead(s.ctx, root, "rev-parse", "--show-toplevel") == "" {
			if plan, err := s.selectedTaskPlan(s.ctx, project, title, nil); err == nil && plan == nil {
				strategy = object{"type": "root"}
			}
		}
	}
	if isScratch && strategy["type"] == "worktree" {
		strategy = object{"type": "root"}
	}
	newWorktree := strategy["type"] == "worktree"
	workspace := launchWorkspace{s: s, origin: origin, project: project, title: title, root: root, thread: id, command: command, strategy: strategy}
	initial := asObject(p["initialMessage"])
	var files *attachmentClaim
	var err error
	if a := arrayField(initial, "attachments"); len(a) > 0 {
		files, err = s.claimAttachments(p, a, true)
		if err != nil {
			return nil, err
		}
		workspace.files = files
		defer func() { files.finishLaunch(launchErr) }()
	}
	if newWorktree && projectErr == nil && receipt.status != "accepted" {
		if err := workspace.check(s.ctx); err != nil {
			return nil, err
		}
	}
	if projectErr != nil {
		if errors.Is(projectErr, sql.ErrNoRows) {
			return nil, launchFailure(p, "resolve-project", "Project not found.")
		}
		return nil, launchFailure(p, "resolve-project", sqliteFailure(projectErr))
	}
	reuse := p["reuseExistingThread"] == true
	if reuse && id == "" {
		return nil, launchFailure(p, "update-thread", "Reusing an existing thread requires a thread id.")
	}
	if receiptErr != nil {
		return nil, launchFailure(p, "read-receipt", sqliteFailure(receiptErr))
	}
	if receipt.id == "" {
		instance := rawString(asObject(p["modelSelection"]), "instanceId")
		if !s.launchProviderEnabled(project, instance) {
			msg := fmt.Sprintf("Provider instance %q is disabled for project %s.", instance, project)
			return nil, workspace.refuse("ThreadManagementProviderInstanceDisabledError", msg)
		}
	}
	operation := "create-thread"
	if reuse {
		operation = "update-thread"
	}
	id, err = s.launchIdentity(p, receipt, operation)
	if err != nil {
		return nil, err
	}
	resumed := receipt.status == "accepted"
	if isScratch && strategy["type"] == "root" && receipt.id == "" {
		text := rawString(p, "title")
		if message := asObject(p["initialMessage"]); message != nil {
			text = rawString(message, "text")
		}
		path, e := s.allocateScratch(root, id, text)
		if e != nil {
			var f *rpcFailure
			if errors.As(e, &f) {
				return nil, launchFailure(p, "provision-worktree", f.value["cause"])
			}
			return nil, launchFailure(p, "provision-worktree", e.Error())
		}
		strategy = object{"type": "existing_worktree", "worktreePath": path}
		workspace.strategy = strategy
	}
	workspace.thread = id
	var branch, worktree any
	branch = strategy["branch"]
	switch rawString(strategy, "type") {
	case "root":
		if branch == nil {
			if current := gitRead(s.ctx, root, "branch", "--show-current"); current != "" {
				branch = current
			}
		}
	case "worktree":
	case "existing_worktree":
		worktree = strategy["worktreePath"]
	default:
		return nil, errors.New("unsupported workspace strategy")
	}
	if initial != nil && str(initial, "text") == "" && files == nil {
		return nil, errors.New("initial message requires text or attachments")
	}
	message := object(nil)
	if initial != nil {
		messageID := rawString(initial, "messageId")
		if messageID == "" {
			messageID = "message:thread:" + launchIDPart(id) + ":ordinal:1:" + uuid.NewString()
		}
		message = object{"threadId": id, "commandId": command, "messageId": messageID, "text": initial["text"], "modelSelection": p["modelSelection"], "creationSource": p["creationSource"]}
	}
	if message != nil && p["generateTitle"] == true {
		message["titleSeed"] = p["title"]
	}
	if message != nil && initial["scheduledTaskId"] != nil {
		message["scheduledTaskId"] = initial["scheduledTaskId"]
		message["createdBy"] = p["createdBy"]
	}
	if message != nil && origin != nil {
		message["createdBy"] = "agent"
		if origin.sender != "" {
			message["senderThreadId"] = origin.sender
		}
		if initial["outputSchema"] != nil {
			message["outputSchema"] = initial["outputSchema"]
		}
	}
	if ctx := asObject(initial["context"]); ctx != nil {
		message["context"] = remapMessageContext(ctx, arrayField(initial, "attachments"), files)
	}
	if files != nil {
		message["attachments"] = files.items
	}
	var claimedSequence any
	if !resumed {
		claimedSequence, err = workspace.claim(p, message, branch, worktree, operation)
		if err != nil {
			return nil, err
		}
	}
	snap, err := s.threadSnapshot(id)
	if err != nil {
		return nil, launchFailure(p, "create-thread", err.Error())
	}
	if !resumed && !newWorktree && initial == nil {
		if branch == nil && worktree != nil {
			if current := gitRead(s.ctx, rawString(strategy, "worktreePath"), "branch", "--show-current"); current != "" {
				branch = current
			}
		}
		_, err = s.dispatch(object{"type": "thread.metadata.update", "commandId": command + ":workspace", "threadId": id, "branch": branch, "worktreePath": worktree})
		if err != nil {
			return nil, launchFailure(p, "update-thread", err.Error())
		}
	}
	result := object{"threadId": id, "resumed": resumed}
	if initial != nil {
		if err := workspace.finishInitialClaim(p, message, result, claimedSequence); err != nil {
			return nil, err
		}
		snap, err = s.threadSnapshot(id)
		if err != nil {
			return nil, launchFailure(p, "create-thread", err.Error())
		}
	}
	if initial == nil && newWorktree && !resumed {
		workspace.start()
	}
	wireProjection(asObject(snap["projection"]))
	result["projection"] = snap["projection"]
	return result, nil
}

func (s *Server) launchIdentity(p object, receipt threadLaunchReceipt, operation string) (string, error) {
	command, project := rawString(p, "commandId"), rawString(p, "projectId")
	id := rawString(p, "threadId")
	reuse := p["reuseExistingThread"] == true
	if id == "" {
		if receipt.status == "accepted" && receipt.op == "thread.create" {
			id = receipt.id
		} else {
			id = "thread:project:" + launchIDPart(project) + ":" + uuid.NewString()
		}
	}
	if receipt.status == "rejected" {
		return "", launchFailure(p, operation, namedCause("OrchestratorCommandPreviouslyRejectedError", "Command "+command+" was previously rejected: "+receipt.detail, nil))
	}
	if receipt.id != "" && receipt.id != id {
		return "", launchFailure(p, operation, namedCause("OrchestratorCommandIdConflictError", fmt.Sprintf("Command %s was already handled for thread %s and cannot be replayed for %s.", command, receipt.id, id), nil))
	}
	thread, readErr := threadRow(s.db, id)
	if readErr != nil && !errors.Is(readErr, sql.ErrNoRows) {
		return "", launchFailure(p, operation, sqliteFailure(readErr))
	}
	resumed := receipt.status == "accepted"
	if resumed && thread == nil {
		return "", launchFailure(p, "create-thread", "Thread not found.")
	}
	if resumed && thread["projectId"] != project {
		return "", launchFailure(p, "resolve-project", "Project identity changed.")
	}
	if reuse && !resumed {
		if thread == nil {
			return "", launchFailure(p, "update-thread", namedCause("OrchestratorProjectionError", "Failed to load orchestration projection for thread "+id+".", namedCause("ProjectionStoreThreadNotFoundError", "No orchestration projection exists for thread "+id+".", nil)))
		}
		if thread["projectId"] != project || thread["archivedAt"] != nil || thread["deletedAt"] != nil {
			return "", launchFailure(p, "update-thread", "Only an empty active thread in the target project can change workspace during launch.")
		}
	}
	return id, nil
}

func (w *launchWorkspace) claim(p object, message object, branch, worktree any, operation string) (any, error) {
	s, id, project, command := w.s, w.thread, w.project, w.command
	reuse := p["reuseExistingThread"] == true
	var err error
	var claimedSequence any
	source := p["creationSource"]
	if source == nil {
		source = "web"
	}
	cmd := object{"type": "thread.create", "threadId": id, "commandId": command, "projectId": project, "title": p["title"], "createdBy": "user", "creationSource": source, "modelSelection": p["modelSelection"], "runtimeMode": p["runtimeMode"], "interactionMode": p["interactionMode"], "branch": branch, "worktreePath": worktree}
	if p["group"] != nil {
		cmd["group"] = p["group"]
	}
	if w.origin != nil {
		cmd["createdBy"] = "agent"
		cmd["_mcpLaunchOrigin"] = w.origin
	}
	if reuse {
		cmd = object{"type": "thread.metadata.update", "threadId": id, "commandId": command, "expectedEmpty": true}
	}
	if message != nil && !reuse {
		var result object
		result, err = s.beginWorkspaceTurn(message, w, cmd, w.files, nil)
		if err == nil {
			claimedSequence = result["sequence"]
		}
	} else {
		_, err = s.dispatch(cmd)
	}
	if err != nil {
		if err.Error() == "thread already exists" {
			msg := "Thread " + id + " already exists. Use a new thread id."
			_, writeErr := s.db.Exec(`INSERT INTO orchestration_command_receipts(command_id,aggregate_kind,aggregate_id,accepted_at,result_sequence,status,error,command_type) SELECT ?,'thread',?,?,coalesce(max(sequence),0),'rejected',?,'thread.create' FROM orchestration_events WHERE aggregate_kind='thread' AND stream_id=? AND application_event_version=2 ON CONFLICT DO NOTHING`, command, id, now(), msg, id)
			if writeErr != nil {
				return nil, launchFailure(p, operation, sqliteFailure(writeErr))
			}
			return nil, launchFailure(p, operation, namedCause("OrchestratorThreadAlreadyExistsError", msg, nil))
		}
		var mode *rpcFailure
		if errors.As(err, &mode) && asObject(mode.value["cause"])["name"] == aboveModeCeiling {
			return nil, launchFailure(p, operation, mode.value["cause"])
		}
		var failed *launchDispatchError
		if errors.As(err, &failed) {
			return nil, launchFailure(p, operation, failed.cause)
		}
		return nil, launchFailure(p, operation, err.Error())
	}
	return claimedSequence, nil
}

func (w *launchWorkspace) finishInitialClaim(p, message, result object, claimedSequence any) error {
	s, command, id := w.s, w.command, w.thread
	var err error
	if result["resumed"] == true && claimedSequence == nil {
		var seq int64
		err = s.db.QueryRow("SELECT result_sequence FROM orchestration_command_receipts WHERE command_id=? AND EXISTS(SELECT 1 FROM orchestration_events WHERE command_id=? AND stream_id=? AND event_type='run.created')", command, command, id).Scan(&seq)
		if err == nil {
			claimedSequence = seq
		} else if !errors.Is(err, sql.ErrNoRows) {
			return launchFailure(p, "read-receipt", sqliteFailure(err))
		}
	}
	if claimedSequence == nil {
		messageCommand := command + ":initial-message"
		r, e := s.launchReceipt(messageCommand)
		if e != nil {
			return launchFailure(p, "read-receipt", sqliteFailure(e))
		}
		result["resumed"] = r.status == "accepted"
		message["commandId"] = messageCommand
		seq, e := s.beginWorkspaceTurn(message, w, nil, w.files, nil)
		if e != nil {
			var failed *launchDispatchError
			if errors.As(e, &failed) {
				return launchFailure(p, "dispatch-message", failed.cause)
			}
			return launchFailure(p, "dispatch-message", e.Error())
		}
		claimedSequence = seq["sequence"]
	}
	result["sequence"] = claimedSequence
	return nil
}

func (s *Server) launchProviderEnabled(project, instance string) bool {
	raw, _ := s.runtimeSettings()
	return projectProviderEnabled(raw, project, instance)
}

func projectProviderEnabled(raw object, project, instance string) bool {
	overrides := asObject(asObject(raw[projectOverrides])[project])
	if enabled, ok := asObject(asObject(overrides["providerInstances"])[instance])["enabled"].(bool); ok {
		return enabled
	}
	config := asObject(asObject(raw["providerInstances"])[instance])
	if config == nil {
		return instance == "codex" || instance == "claudeAgent"
	}
	return providerConfigEnabled(config, rawString(config, "driver"))
}
