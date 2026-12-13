package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/google/uuid"
)

var errClientInterrupt = errors.New("client interrupted RPC")

type rpcFrame struct {
	listCursorOrder []policyField
	hostSettings    object
	keyEdit         keyEdit
	review          reviewInput
	git             gitInput
	terminal        terminalInput
	Type            string          `json:"_tag"`
	ID              json.RawMessage `json:"id"`
	RequestID       json.RawMessage `json:"requestId"`
	Tag             string          `json:"tag"`
	Payload         object          `json:"payload"`
}

// Future composer record kinds carry opaque JSON whose property order is visible
// in the provider prompt. Keep the original bytes for those payloads.
func (f *rpcFrame) UnmarshalJSON(data []byte) error {
	type frame rpcFrame
	if err := json.Unmarshal(data, (*frame)(f)); err != nil {
		return err
	}
	if f.Tag == "pullRequests.list" {
		for k := range asObject(f.Payload["cursors"]) {
			if strings.Trim(k, jsWhitespace) != k || k == "" {
				f.listCursorOrder = policyFields(rawObjectField(rawObjectField(data, "payload"), "cursors"))
				break
			}
		}
		return nil
	}
	if f.Tag == "server.updateSettings" {
		fields := asObject(asObject(asObject(f.Payload["patch"])["sourceControlHosts"])["github"])
		f.hostSettings = orderedGithubFields(fields, func() json.RawMessage {
			return rawObjectField(rawObjectField(rawObjectField(rawObjectField(data, "payload"), "patch"), "sourceControlHosts"), "github")
		})
		return nil
	}
	message := f.Payload
	launch := f.Tag == "orchestration.launchThread"
	if launch {
		message = asObject(message["initialMessage"])
	} else if f.Tag != "orchestration.dispatchCommand" || (message["type"] != "message.dispatch" && message["type"] != "queued-run.edit") {
		return nil
	}
	records := arrayField(asObject(message["context"]), "records")
	if !slices.ContainsFunc(records, func(v any) bool { _, ok := asObject(v)["payload"]; return ok }) {
		return nil
	}
	raw := rawObjectField(data, "payload")
	if launch {
		raw = rawObjectField(raw, "initialMessage")
	}
	var originals []json.RawMessage
	if err := json.Unmarshal(rawObjectField(rawObjectField(raw, "context"), "records"), &originals); err != nil {
		return err
	}
	for i, v := range records {
		if r := asObject(v); r != nil && i < len(originals) {
			if _, ok := r["payload"]; ok {
				r["payload"] = rawObjectField(originals[i], "payload")
			}
		}
	}
	return nil
}

func rawObjectField(data json.RawMessage, field string) json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil {
		return nil
	}
	return fields[field]
}

type socket struct {
	fileUploads   object
	log           *slog.Logger
	activity      map[string]clientActivityLease // Guarded by Server.mu.
	connectionCtx context.Context
	*Server
	conn                  *websocket.Conn
	session               claims
	frameParts            bool
	secretReferences      bool
	httpUsageLimitSources bool
	writeMu               sync.Mutex
}

var rpcPayloadShapes = map[string]string{
	"mcpGateway.signIn.start": "McpGatewayServerInput", "mcpGateway.signIn.complete": "McpGatewaySignInCompleteInput", "mcpGateway.signOut": "McpGatewayServerInput",
	"threadHandoff.start": "HandoffStartInput", "threadHandoff.options": "HandoffThreadInput", "threadHandoff.adopt": "HandoffThreadInput", "threadHandoff.cancel": "HandoffCancelInput",
	"tools.list":                      "AgentToolsListInput",
	"server.reportClientActivity":     "ClientActivityReportInput",
	"preview.open":                    "PreviewOpenInput",
	"preview.list":                    "PreviewListInput",
	"preview.close":                   "PreviewCloseInput",
	"preview.resize":                  "PreviewResizeInput",
	"preview.adjust":                  "PreviewAdjustInput",
	"preview.reportStatus":            "PreviewReportStatusInput",
	"subscribeDiscoveredLocalServers": "PreviewDiscoveryInput",

	"scheduledTasks.runNow":                "ScheduledTaskRunNowInput",
	"scheduledTasks.upsert":                "ScheduledTaskUpsertInput",
	"scheduledTasks.setEnabled":            "ScheduledTaskSetEnabledInput",
	"scheduledTasks.subscribe":             "ScheduledTaskListInput",
	"scheduledTasks.delete":                "ScheduledTaskDeleteInput",
	"scheduledTasks.rotateWebhookToken":    "ScheduledTaskRotateWebhookTokenInput",
	"scheduledTasks.listWebhookDeliveries": "ScheduledTaskListWebhookDeliveriesInput",
	"scheduledTasks.getWebhookDelivery":    "ScheduledTaskGetWebhookDeliveryInput",

	"workflows.subscribe":                 "WorkflowRunsSubscribeInput",
	"workflows.about":                     "WorkflowRunsAboutInput",
	"peerLinks.subscribeThread":           "PeerLinkThreadInput",
	"peerLinks.threadHistoryPage":         "PeerLinkThreadHistoryInput",
	"peerLinks.threadItem":                "PeerLinkThreadItemInput",
	"peerLinks.pairClient":                "PeerLinkClientPairingInput",
	"peerLinks.pairLink":                  "PeerLinkLinkPairingInput",
	"peerLinks.link":                      "PeerLinkCreateInput",
	"peerLinks.unlink":                    "PeerLinkRemoveInput",
	"peerLinks.answerRequest":             "PeerLinkRequestAnswerInput",
	"projectClone.start":                  "ProjectCloneStartInput",
	"projectClone.cancel":                 "ProjectCloneActionInput",
	"projectClone.retry":                  "ProjectCloneActionInput",
	"subscribeProjectClones":              "ProjectCloneSubscribeInput",
	"sourceControl.cloneRepository":       "SourceControlCloneRepositoryInput",
	"sourceControl.publishRepository":     "SourceControlPublishRepositoryInput",
	"sourceControl.lookupRepository":      "SourceControlRepositoryLookupInput",
	"git.preparePullRequestThread":        "GitPreparePullRequestThreadInput",
	"git.resolvePullRequest":              "GitPullRequestRefInput",
	"git.runStackedAction":                "GitRunStackedActionInput",
	"server.getProviderRuntimeModeLimits": "ProviderRuntimeModeLimitsInput",
	"server.listTextGeneratorModels":      "ListTextGeneratorModelsInput",
	"server.refreshProviders":             "ProviderRefreshInput",
	"server.updateProvider":               "ServerProviderUpdateInput",
	"agentSessions.scan":                  "AgentSessionScanInput",
	"agentSessions.import":                "AgentSessionImportInput",
	"shell.openInEditor":                  "LaunchEditorInput",
	"provider.install.remove":             "ProviderSetupInput",
	"provider.install.start":              "ProviderSetupInput",
	"provider.install.cancel":             "ProviderInstallCancelInput",
	"provider.install.subscribe":          "ProviderSetupInput",
	"provider.auth.logout":                "ProviderSetupInput",
	"provider.auth.start":                 "ProviderAuthStartInput",
	"provider.auth.complete":              "ProviderAuthCompleteInput",
	"provider.auth.cancel":                "ProviderAuthCancelInput",
	"provider.auth.respond":               "ProviderAuthRespondInput",
	"provider.auth.subscribe":             "ProviderSetupInput",
	"provider.consumeResetCredit":         "ProviderConsumeResetCreditInput",
	"server.checkSecretSource":            "CheckSecretSourceInput",
	"orchestration.getTurnDiff":           "OrchestrationGetTurnDiffInput",
	"orchestration.getFullThreadDiff":     "OrchestrationGetFullThreadDiffInput",
	"issues.linkedThreads":                "ThreadIssueKey",
	"issues.templates":                    "IssueScopeRef",
	"issues.detail":                       "IssueDetailInput",
	"issues.create":                       "IssueCreateInput",
	"issues.react":                        "IssueReactionInput",
	"issues.setState":                     "IssueSetStateInput",
	"issues.comment":                      "IssueCommentInput",
	"issues.update":                       "IssueUpdateInput",
	"issues.list":                         "IssueListInput",
	"issues.comments":                     "IssueCommentsPageInput",
	"issues.candidates":                   "IssueScopeRef",
	"pullRequests.stack":                  "PullRequestRef",
	"pullRequests.reviewerCandidates":     "PullRequestReviewerCandidatesInput",
	"pullRequests.requestReviewers":       "PullRequestReviewerRequestInput",
	"pullRequests.changeBreakdown":        "PullRequestRef",
	"pullRequests.filterOptions":          "PullRequestFilterOptionsInput",
	"pullRequests.list":                   "PullRequestListInput",
	"pullRequests.listStats":              "PullRequestListStatsInput",
	"pullRequests.preview":                "PullRequestRef",
	"pullRequests.detail":                 "PullRequestRef",
	"pullRequests.reviewGuide":            "PullRequestRef",
	"pullRequests.generateReviewGuide":    "PullRequestRef",
	"pullRequests.diffFileContents":       "PullRequestDiffFileContentsInput",
	"pullRequests.activity":               "PullRequestRef",
	"pullRequests.checks":                 "PullRequestRef",
	"pullRequests.threadComments":         "PullRequestThreadCommentsInput",
	"pullRequests.filesViewed":            "PullRequestRef",
	"pullRequests.setFilesViewed":         "PullRequestSetFilesViewedInput",
	"pullRequests.labelCandidates":        "PullRequestRef",
	"pullRequests.setLabels":              "PullRequestLabelChangeInput",
	"pullRequests.summary":                "PullRequestRef",
	"pullRequests.routing":                "PullRequestRef",
	"pullRequests.runAction":              "PullRequestActionInput",
	"pullRequests.submitReview":           "PullRequestSubmitReviewInput",
	"pullRequests.update":                 "PullRequestUpdateInput",
	"pullRequests.comment":                "PullRequestCommentInput",
	"pullRequests.updateComment":          "PullRequestCommentUpdateInput",
	"pullRequests.replyToThread":          "PullRequestThreadReplyInput",
	"pullRequests.setThreadResolution":    "PullRequestThreadResolutionInput",
	"pullRequests.setReaction":            "PullRequestReactionInput",
	"pullRequests.invalidate":             "PullRequestInvalidateInput",
	"pullRequests.reportState":            "PullRequestReportStateInput",
	"pullRequests.routingIdentity":        "PullRequestRoutingIdentityInput",
	"pullRequests.linkedThreads":          "PullRequestRef",
	"orchestration.forceStopThread":       "OrchestrationV2ForceStopThreadInput",
	"orchestration.launchThread":          "OrchestrationV2ThreadLaunchInput",
	"workspace.approveLayoutCommands":     "WorkspaceApproveLayoutCommandsInput",
	"assets.createUrl":                    "AssetCreateUrlInput",
	"assets.persistChatAttachments":       "PersistChatAttachmentsInput",
	"attachments.createUploadUrl":         "AttachmentCreateUploadUrlInput",
	"attachments.delete":                  "AttachmentDeleteInput",
}

func (c *socket) write(v any) error {
	raw, err := encodeJSON(v, false)
	if err != nil {
		return err
	}
	err = c.writeText(raw)
	if err == nil && c.LogWebSocketEvents {
		if frame, ok := v.(object); ok && frame["_tag"] == "Chunk" {
			c.log.Info("websocket push", "bytes", len(raw))
		}
	}
	return err
}

func (c *socket) writeText(raw []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	// Reserve one byte for the record separator. The client joins consecutive
	// parts until it receives the final, unprefixed text message.
	const partBytes = 48 << 10
	if c.frameParts && len(raw) >= partBytes {
		part := make([]byte, partBytes)
		part[0] = 0x1e
		for len(raw) >= partBytes {
			n := partBytes - 1
			for !utf8.RuneStart(raw[n]) {
				n--
			}
			copy(part[1:], raw[:n])
			if err := c.conn.Write(c.connectionCtx, websocket.MessageText, part[:n+1]); err != nil {
				return err
			}
			raw = raw[n:]
		}
	}
	return c.conn.Write(c.connectionCtx, websocket.MessageText, raw)
}

func (c *socket) heartbeat() {
	const interval = 20 * time.Second
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-c.connectionCtx.Done():
			return
		case <-timer.C:
			if c.writeText([]byte(`{"_tag":"Pong"}`)) != nil {
				return
			}
			timer.Reset(interval)
		}
	}
}

// With context takeover, ws compresses even a short heartbeat. Its 1 KiB
// threshold applies only when the server resets its dictionary each message.
func socketCompressionThreshold(h http.Header) int {
	for _, line := range h.Values("Sec-WebSocket-Extensions") {
		for offer := range strings.SplitSeq(line, ",") {
			name, params, _ := strings.Cut(offer, ";")
			if strings.TrimSpace(name) != "permessage-deflate" {
				continue
			}
			for param := range strings.SplitSeq(params, ";") {
				if strings.TrimSpace(param) == "server_no_context_takeover" {
					return 1024
				}
			}
			return 1
		}
	}
	return 1
}

func (c *socket) scope(v string) bool { return slices.Contains(c.session.Scopes, v) }
func (s *Server) socket(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		http.Error(w, "server shutting down", 503)
		return
	}
	s.jobs.Add(1)
	s.mu.Unlock()
	defer s.jobs.Done()

	if r.URL.Query().Get("orchestrationProtocol") != "2" {
		s.log.Warn("websocket rejected", "reason", "incompatible_protocol")
		response(w, 426, object{"code": "orchestration_protocol_incompatible", "message": "Update this client to one that supports orchestration protocol 2.", "orchestrationProtocolVersion": 2})
		return
	}
	session, authErr := s.authenticateFor(r, "rpc")
	if authErr != nil {
		s.authRequestError(w, r, "invalid_credential", authErr)
		return
	}
	options := websocket.AcceptOptions{InsecureSkipVerify: true}
	if session.Subject != "desktop-bootstrap" {
		options.CompressionMode = websocket.CompressionContextTakeover
		options.CompressionThreshold = socketCompressionThreshold(r.Header)
	}
	conn, e := websocket.Accept(w, r, &options)
	if e != nil {
		return
	}
	conn.SetReadLimit(100 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(ctx, func() { conn.CloseNow() })
	var streams sync.WaitGroup
	defer streams.Wait()
	defer stop()
	defer cancel()
	defer conn.CloseNow()
	clientCaps := strings.Split(r.URL.Query().Get("clientCapabilities"), ",")
	c := &socket{fileUploads: fileUploadCapabilities(r), connectionCtx: ctx, Server: s, conn: conn, session: session, frameParts: r.URL.Query().Has("frameParts"), secretReferences: slices.Contains(clientCaps, "settingsSecretReferences"), httpUsageLimitSources: slices.Contains(clientCaps, "httpUsageLimitSources")}
	var expiry string
	if e := s.db.QueryRow("SELECT expires_at FROM auth_sessions WHERE session_id=? AND revoked_at IS NULL", session.ID).Scan(&expiry); e != nil {
		return
	}
	expiresAt, e := time.Parse(time.RFC3339Nano, expiry)
	if e != nil {
		return
	}
	c.log = s.log.With("connection", uuid.NewString())
	release := s.trackSocket(c, expiresAt)
	defer release()
	connected := time.Now()
	c.log.Info("client connected", "method", session.Method)
	reason := "connection_closed"
	defer func() {
		c.log.Info("client disconnected", "reason", reason, "duration_ms", time.Since(connected).Milliseconds())
	}()
	streams.Go(c.heartbeat)
	type liveSubscription struct {
		stop context.CancelCauseFunc
		acks chan struct{}
	}
	var subscriptions sync.Map
	interrupt := func(id json.RawMessage, reason error) {
		if v, ok := subscriptions.LoadAndDelete(string(id)); ok {
			v.(*liveSubscription).stop(reason)
		}
	}
	for {
		_, b, e := conn.Read(ctx)
		if e != nil {
			switch {
			case ctx.Err() != nil:
				reason = "context_cancelled"
			case websocket.CloseStatus(e) >= 0:
				reason = websocket.CloseStatus(e).String()
			default:
				reason = "read_failed"
			}
			return
		}
		var frames []rpcFrame
		if len(b) > 0 && b[0] == '[' {
			e = json.Unmarshal(b, &frames)
		} else {
			var f rpcFrame
			e = json.Unmarshal(b, &f)
			frames = []rpcFrame{f}
		}
		if e != nil {
			reason = "invalid_frame"
			return
		}
		for _, f := range frames {
			switch f.Type {
			case "Ping":
				if c.write(object{"_tag": "Pong"}) != nil {
					return
				}
			case "Ack":
				if v, ok := subscriptions.Load(string(f.RequestID)); ok {
					select {
					case v.(*liveSubscription).acks <- struct{}{}:
					default:
					}
				}
			case "Interrupt":
				interrupt(f.RequestID, errClientInterrupt)
			case "Request":
				interrupt(f.ID, nil)
				var live bool
				if e = s.exportReaders.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM auth_sessions WHERE session_id=? AND revoked_at IS NULL AND expires_at>?)", session.ID, now()).Scan(&live); e != nil || !live {
					return
				}
				name := rpcPayloadShapes[f.Tag]
				if f.Tag == "threads.moveWorkspace" {
					name = "ThreadsMoveWorkspaceInput"
				}
				if f.Tag == "scheduledTasks.upsert" {
					normalizeScheduleSaveInput(f.Payload)
				}
				if f.Tag == "orchestration.searchThread" || f.Tag == "orchestration.searchThreadStream" {
					name = "OrchestrationV2SearchThreadInput"
					for _, v := range arrayField(f.Payload, "skills") {
						skill := asObject(v)
						if skill["displayName"] == nil {
							delete(skill, "displayName")
						}
					}
				}
				if f.Tag == "orchestration.dispatchCommand" {
					op := rawString(f.Payload, "type")
					if op == "message.dispatch" {
						name = "MessageDispatch"
					} else if isProjectedThreadCommand(op) {
						name = op
					}
				}
				if name != "" {
					shape := storageContracts.Roots[name]
					value, ok := decodeStoredShape(shape, f.Payload, "")
					if !ok {
						c.fail(f.ID, object{"_tag": "Die", "defect": settingShapeError(shape, f.Payload, "").Error()})
						continue
					}
					f.Payload = value.(object)
					if f.Tag == "server.listTextGeneratorModels" {
						if cfg := asObject(f.Payload["config"]); cfg != nil && !validPolicySettingValue("textGenerators", object{"draft": cfg}) {
							c.fail(f.ID, object{"_tag": "Die", "defect": "Expected <filter>\n  at [\"config\"][\"baseUrl\"]"})
							continue
						}
					}
					if f.Tag == "scheduledTasks.upsert" {
						schedule := asObject(f.Payload["schedule"])
						if schedule["type"] == "once" && !validTaskOnce(rawString(schedule, "runAt")) {
							c.fail(f.ID, object{"_tag": "Die", "defect": "Expected an ISO date and time with an offset.\n  at [\"schedule\"][\"runAt\"]"})
							continue
						}
					}
					if name == "thread.metadata.update" {
						if r := asObject(f.Payload["limitRecovery"]); r != nil && r["snooze"] == nil && r["autoResume"] == nil {
							c.fail(f.ID, object{"_tag": "Die", "defect": "A recovery update must include autoResume or snooze.\n  at [\"limitRecovery\"]"})
							continue
						}
					}
					if f.Tag == "orchestration.getTurnDiff" && findInteger(f.Payload, "fromTurnCount") > findInteger(f.Payload, "toTurnCount") {
						c.fail(f.ID, object{"_tag": "Die", "defect": "fromTurnCount must be less than or equal to toTurnCount"})
						continue
					}
				}
				switch f.Tag {
				case "pullRequests.list":
					if msg := f.normalizeListCursorKeys(); msg != "" {
						c.fail(f.ID, object{"_tag": "Die", "defect": msg})
						continue
					}
				case "sourceControl.appAccess", "sourceControl.starred", "sourceControl.star", "sourceControl.signInStart", "sourceControl.signInWait", "sourceControl.signInCancel":
					e = decodeSignInInput(f.Payload)
					if e == nil && (f.Tag == "sourceControl.appAccess" || f.Tag == "sourceControl.starred" || f.Tag == "sourceControl.star") {
						f.Payload["repository"], e = inputString(f.Payload, "repository", true, true, 0)
					}
					if e != nil {
						c.fail(f.ID, object{"_tag": "Die", "defect": e.Error()})
						continue
					}
				case "server.updateSettings":
					if err := decodeInstancePatch(f.Payload); err != nil {
						c.fail(f.ID, object{"_tag": "Die", "defect": err.Error()})
						continue
					}
					if err := decodeSecretProviderPatch(asObject(f.Payload["patch"])); err != nil {
						c.fail(f.ID, object{"_tag": "Die", "defect": err.Error()})
						continue
					}
					if err := decodeGeneratorPatch(asObject(f.Payload["patch"])); err != nil {
						c.fail(f.ID, object{"_tag": "Die", "defect": err.Error()})
						continue
					}
					if msg := hostPatchDefect(asObject(f.Payload["patch"])); msg != "" {
						c.fail(f.ID, object{"_tag": "Die", "defect": msg})
						continue
					}
					if err := decodePreferencePatch(asObject(f.Payload["patch"])); err != nil {
						c.fail(f.ID, object{"_tag": "Die", "defect": err.Error()})
						continue
					}
					if err := validateSettlementPatch(asObject(f.Payload["patch"])); err != nil {
						c.fail(f.ID, object{"_tag": "Die", "defect": err.Error()})
						continue
					}
				case "subscribeServerConfig":
					if e = configOptions(f.Payload); e != nil {
						c.fail(f.ID, object{"_tag": "Die", "defect": e.Error()})
						continue
					}
				case "server.upsertKeybinding", "server.removeKeybinding":
					f.keyEdit, e = parseKeyEdit(f.Payload, f.Tag == "server.upsertKeybinding")
					if e != nil {
						c.fail(f.ID, object{"_tag": "Die", "defect": e.Error()})
						continue
					}
				case "orchestration.getOlderSettledThreads":
					if e = validateSettledPage(f.Payload); e != nil {
						c.fail(f.ID, object{"_tag": "Die", "defect": e.Error()})
						continue
					}
				case "orchestration.searchThreads":
					if e = validateThreadSearch(f.Payload); e != nil {
						c.fail(f.ID, object{"_tag": "Die", "defect": e.Error()})
						continue
					}
				case "guestShare.create", "projects.createNew", "projects.createFromThread", "orchestration.getThreadFamily", "orchestration.getNativeChildWork", "orchestration.getWorktreeThreadIds", "subscribeWorktreeSetup", "worktreeSetup.cancel":
					key, limit := "name", 200
					if f.Tag == "guestShare.create" || f.Tag == "projects.createFromThread" || f.Tag == "orchestration.getThreadFamily" || f.Tag == "orchestration.getNativeChildWork" || f.Tag == "subscribeWorktreeSetup" || f.Tag == "worktreeSetup.cancel" {
						key, limit = "threadId", 0
					} else if f.Tag == "orchestration.getWorktreeThreadIds" {
						key, limit = "worktreePath", 0
					}
					name, err := inputString(f.Payload, key, true, true, limit)
					if err != nil {
						c.fail(f.ID, object{"_tag": "Die", "defect": err.Error()})
						continue
					}
					f.Payload[key] = name
				case "projects.mutate":
					f.Payload, e = decodeProjectMutation(f.Payload)
					if e != nil {
						c.fail(f.ID, object{"_tag": "Die", "defect": e.Error()})
						continue
					}
				case "workspace.scanFolders", "workspace.listFolders", "workspace.taskFolder", "workspace.layoutCommands":
					key := "workspaceRoot"
					if f.Tag == "workspace.taskFolder" {
						key = "worktreePath"
					}
					if f.Tag == "workspace.listFolders" || f.Tag == "workspace.layoutCommands" {
						key = "projectId"
					}
					value, err := inputString(f.Payload, key, true, true, 0)
					if err != nil {
						c.fail(f.ID, object{"_tag": "Die", "defect": err.Error()})
						continue
					}
					f.Payload[key] = value
				case "workspace.addTaskFolderRepository", "orchestration.getWorkflowScript", "orchestration.subscribeCommandOutput":
					pathKey := "repositoryPath"
					if f.Tag == "orchestration.subscribeCommandOutput" {
						pathKey = "itemId"
					}
					if f.Tag == "orchestration.getWorkflowScript" {
						pathKey = "scriptPath"
					}
					for _, key := range []string{"threadId", pathKey} {
						f.Payload[key], e = inputString(f.Payload, key, true, true, 0)
						if e != nil {
							break
						}
					}
					if e != nil {
						c.fail(f.ID, object{"_tag": "Die", "defect": e.Error()})
						continue
					}

				case "workflows.answer", "workflows.resume", "workflows.cancel", "workflows.get":
					if _, err := inputString(f.Payload, "runId", false, false, 0); err != nil {
						c.fail(f.ID, object{"_tag": "Die", "defect": err.Error()})
						continue
					}
					if f.Tag == "workflows.answer" {
						for _, key := range []string{"name", "choice"} {
							if _, e = inputString(f.Payload, key, false, false, 0); e != nil {
								break
							}
						}
						if e != nil {
							c.fail(f.ID, object{"_tag": "Die", "defect": e.Error()})
							continue
						}
					}
					if reason := f.Payload["reason"]; reason != nil && (f.Tag == "workflows.cancel" || f.Tag == "workflows.answer") {
						if _, ok := reason.(string); !ok {
							c.fail(f.ID, object{"_tag": "Die", "defect": "Expected string | null\n  at [\"reason\"]"})
							continue
						}
					}
				case "workflows.saveDefinition", "workflows.deleteDefinition":
					keys := []string{"name"}
					if f.Tag == "workflows.saveDefinition" {
						keys = append(keys, "source")
					}
					for _, key := range keys {
						_, e = inputString(f.Payload, key, false, false, 0)
						if e != nil {
							break
						}
					}
					if e != nil {
						c.fail(f.ID, object{"_tag": "Die", "defect": e.Error()})
						continue
					}
				case "review.getBranchCommits", "review.getDiffPreview", "review.getDiffFileContents":
					f.review, e = parseReviewInput(f.Tag, f.Payload)
					if e != nil {
						c.fail(f.ID, object{"_tag": "Die", "defect": e.Error()})
						continue
					}
				case "vcs.createWorktree", "vcs.removeWorktree", "vcs.pull", "vcs.refreshStatus", "subscribeVcsStatus", "vcs.refreshBranch", "subscribeVcsBranch", "vcs.init", "vcs.listRefs", "vcs.createRef", "vcs.switchRef":
					f.git, e = parseGitInput(f.Tag, f.Payload)
					if e != nil {
						c.fail(f.ID, object{"_tag": "Die", "defect": e.Error()})
						continue
					}
				case "terminal.open", "terminal.attach", "terminal.observe", "subscribeTerminalMetadata", "terminal.write", "terminal.resize", "terminal.clear", "terminal.close":
					f.terminal, e = parseTerminalInput(f.Tag, f.Payload)
					if e != nil {
						c.fail(f.ID, object{"_tag": "Die", "defect": e.Error()})
						continue
					}
				}
				topic := ""
				switch f.Tag {
				case "scheduledTasks.runNow", "scheduledTasks.upsert", "scheduledTasks.setEnabled", "scheduledTasks.delete", "scheduledTasks.rotateWebhookToken", "scheduledTasks.listWebhookDeliveries", "scheduledTasks.getWebhookDelivery", "workflows.answer", "workflows.resume", "workflows.cancel", "workflows.about", "workflows.get", "workflows.getDefinition", "workflows.saveDefinition", "workflows.deleteDefinition", "guestShare.create", "cloud.getRelayClientStatus", "peerLinks.list", "peerLinks.link", "peerLinks.unlink", "peerLinks.answerRequest", "peerLinks.pairClient", "peerLinks.pairLink", "peerLinks.threadHistoryPage", "peerLinks.threadItem":
					topic = "unary"
				case "orchestration.searchThreadStream":
					topic = "thread-find"
				case "issues.templates", "issues.detail", "issues.react", "issues.setState", "issues.create", "issues.comment", "issues.update", "issues.list", "issues.comments", "issues.candidates", "pullRequests.list", "pullRequests.filterOptions", "pullRequests.listStats", "pullRequests.detail", "pullRequests.reviewGuide", "pullRequests.generateReviewGuide", "pullRequests.diffFileContents", "pullRequests.activity", "pullRequests.checks", "pullRequests.preview", "pullRequests.threadComments", "pullRequests.filesViewed", "pullRequests.setFilesViewed", "pullRequests.changeBreakdown", "pullRequests.reviewerCandidates", "pullRequests.labelCandidates", "pullRequests.summary", "pullRequests.stack", "pullRequests.reportState", "pullRequests.invalidate", "sourceControl.appAccess", "sourceControl.starred", "sourceControl.star", "sourceControl.signInStart", "sourceControl.signInWait", "sourceControl.signInCancel", "server.discoverSourceControl", "orchestration.getTurnDiff", "orchestration.getFullThreadDiff", "orchestration.getThreadFamily", "orchestration.getWorktreeThreadIds", "orchestration.getWorkflowScript", "orchestration.getNativeChildWork", "orchestration.searchThread", "orchestration.getOlderSettledThreads", "orchestration.searchThreads", "review.getBranchCommits", "review.getDiffPreview", "review.getDiffFileContents":
					topic = "unary"
				case "mcpGateway.serverIcons", "mcpGateway.servers", "mcpGateway.signIn.start", "mcpGateway.signIn.complete", "mcpGateway.signOut", "threadHandoff.options", "threadHandoff.start", "threadHandoff.adopt", "threadHandoff.cancel", "tools.agentMcpServers", "tools.list", "threads.moveWorkspace", "pullRequests.requestReviewers", "pullRequests.setLabels", "pullRequests.runAction", "pullRequests.submitReview", "pullRequests.update", "pullRequests.comment", "pullRequests.updateComment", "pullRequests.replyToThread", "pullRequests.setThreadResolution", "pullRequests.setReaction", "pullRequests.routing", "pullRequests.routingIdentity", "projectClone.start", "projectClone.cancel", "projectClone.retry", "sourceControl.publishRepository", "sourceControl.cloneRepository", "sourceControl.lookupRepository", "git.preparePullRequestThread", "vcs.switchRef", "vcs.createRef", "git.resolvePullRequest", "projects.createNew", "projects.createFromThread", "workspace.addTaskFolderRepository", "vcs.createWorktree", "vcs.removeWorktree", "vcs.refreshStatus", "vcs.pull":
					topic = "unary"
				case "pullRequests.subscribeRefreshes":
					topic = "pull-refreshes"
				case "pullRequests.subscribeLinkedThreadRefreshes":
					topic = "linked-thread-refreshes"
				case "provider.install.subscribe":
					topic = "provider-install"
				case "provider.auth.subscribe":
					topic = "provider-auth"
				case "subscribePreviewEvents":
					topic = "preview-events"
				case "subscribeDiscoveredLocalServers":
					topic = "preview-discovery"
				case "orchestration.forceStopThread", "preview.open", "preview.list", "preview.close", "preview.resize", "preview.adjust", "preview.reportStatus", "agentSessions.scan", "agentSessions.import", "shell.openInEditor", "provider.install.remove", "provider.install.start", "provider.install.cancel", "provider.auth.logout", "provider.auth.start", "provider.auth.cancel", "provider.auth.complete", "provider.auth.respond", "provider.consumeResetCredit", "worktreeSetup.cancel", "server.updateProvider", "server.refreshProviders", "server.searchAcpRegistry", "server.prepareAcpRegistryAgent", "server.listTextGeneratorModels", "server.checkSecretSource":
					topic = "unary"
				case "git.runStackedAction":
					topic = "git-action"
				case "subscribeWorktreeSetup":
					topic = "worktree-setup"
				case "subscribeProjectClones":
					topic = "project-clones"
				case "subscribeVcsStatus":
					topic = "git-status"
				case "orchestration.subscribeCommandOutput":
					topic = "command-output"
				case "peerLinks.subscribeThread":
					topic = "peer-thread"
				case "orchestration.subscribeThread":
					topic = "thread/" + str(f.Payload, "threadId")
				case "terminal.attach", "terminal.observe", "subscribeTerminalMetadata":
					topic = "terminal"
				case "subscribeVcsBranch":
					topic = "git-branch"
				case "orchestration.subscribePromptSuggestion":
					topic = "prompt-suggestion"
				case "server.getStorageCleanupReport":
					topic = "storage-retention"
				case "server.getDatabaseStorage":
					topic = "database-storage"
				case "workflows.counts", "workflows.subscribe":
					topic = f.Tag
				case "scheduledTasks.subscribe":
					topic = "scheduledTasks"
				case "subscribeAuthAccess":
					topic = "access"
				case "subscribeServerConfig":
					topic = "config"
				case "orchestration.subscribeShell":
					topic = "shell"
				case "subscribeServerLifecycle":
					topic = "lifecycle"
				}
				if topic != "" {
					sub, stop := context.WithCancelCause(ctx)
					entry := &liveSubscription{stop: stop}
					if topic == "preview-events" || topic == "preview-discovery" || topic == "scheduledTasks" || topic == "workflows.counts" || topic == "workflows.subscribe" || topic == "access" || topic == "pull-refreshes" || topic == "linked-thread-refreshes" {
						entry.acks = make(chan struct{}, 1)
					} else if topic == "command-output" || topic == "worktree-setup" || topic == "peer-thread" || topic == "project-clones" || topic == "thread-find" || topic == "database-storage" || topic == "storage-retention" || topic == "prompt-suggestion" || topic == "terminal" || topic == "git-branch" || topic == "git-status" || topic == "config" || topic == "shell" || strings.HasPrefix(topic, "thread/") {
						entry.acks = make(chan struct{}, 8)
					}
					id := string(f.ID)
					subscriptions.Store(id, entry)
					streams.Go(func() {
						defer stop(nil)
						defer subscriptions.CompareAndDelete(id, entry)
						if topic == "unary" {
							c.unary(sub, f)
							return
						}
						if topic == "git-action" {
							c.streamGitAction(sub, f)
						} else if topic == "workflows.counts" || topic == "workflows.subscribe" {
							c.streamWorkflows(sub, f, entry.acks)
						} else if topic == "scheduledTasks" {
							c.streamScheduledTasks(sub, f, entry.acks)
						} else if topic == "preview-events" {
							c.streamPreviewEvents(sub, f, entry.acks)
						} else if topic == "preview-discovery" {
							c.streamLocalServers(sub, f, entry.acks)
						} else if topic == "command-output" {
							c.streamCommandOutput(sub, f, entry.acks)
						} else if topic == "provider-install" {
							c.streamCodexInstall(sub, f, entry.acks)
						} else if topic == "provider-auth" {
							c.streamProviderAuth(sub, f, entry.acks)
						} else if topic == "worktree-setup" {
							c.streamWorktreeSetup(sub, f, entry.acks)
						} else if topic == "peer-thread" {
							c.streamPeerThread(sub, f, entry.acks)
						} else if topic == "thread-find" {
							c.streamThreadFind(sub, f, entry.acks)
						} else if topic == "project-clones" {
							c.streamProjectClones(sub, f, entry.acks)
						} else if topic == "terminal" {
							c.terminalStream(sub, f, entry.acks)
						} else if topic == "prompt-suggestion" {
							c.streamPromptSuggestion(sub, f, entry.acks)
						} else if topic == "storage-retention" {
							c.streamRetention(sub, f, entry.acks)
						} else if topic == "database-storage" {
							c.streamStorage(sub, f, entry.acks)
						} else if topic == "pull-refreshes" {
							c.streamPullRefreshes(sub, f, entry.acks)
						} else if topic == "linked-thread-refreshes" {
							c.streamLinkedThreadRefreshes(sub, f, entry.acks)
						} else if topic == "access" {
							c.streamAccess(sub, f, entry.acks)
						} else if topic == "config" {
							c.streamConfig(sub, f, entry.acks)
						} else if topic == "git-status" {
							c.streamStatus(sub, f, entry.acks)
						} else if topic == "git-branch" {
							c.streamBranch(sub, f, entry.acks)
						} else {
							c.stream(sub, f, topic, entry.acks)
						}
						if context.Cause(sub) == errClientInterrupt && c.connectionCtx.Err() == nil {
							c.fail(f.ID, object{"_tag": "Interrupt", "fiberId": c.rpcSequence.Add(1)})
						}

					})
				} else if f.Tag == "terminal.write" && c.pendingTerminalWrite(&f) {
					streams.Go(func() { c.unary(ctx, f) })
				} else {
					c.unary(ctx, f)
				}
			}
		}
	}
}
func (c *socket) writeExit(id json.RawMessage, exit object) {
	_ = c.write(struct {
		Tag       string          `json:"_tag"`
		RequestID json.RawMessage `json:"requestId"`
		Exit      object          `json:"exit"`
	}{"Exit", id, exit})
}

func (c *socket) fail(id json.RawMessage, cause object) {
	c.writeExit(id, object{"_tag": "Failure", "cause": []object{cause}})
}
func (c *socket) failError(id json.RawMessage, err error) {
	var domain interface{ failure() object }
	if errors.As(err, &domain) {
		c.fail(id, domain.failure())
		return
	}
	c.fail(id, object{"_tag": "Die", "defect": err.Error()})
}
func (c *socket) allowed(id json.RawMessage, scope string) bool {
	if c.scope(scope) {
		return true
	}
	c.fail(id, object{"_tag": "Fail", "error": object{"_tag": "EnvironmentAuthorizationError", "message": "The authenticated token is missing required scope: " + scope + ".", "requiredScope": parentScope(scope), "requiredPermission": scope}})
	return false
}
func (c *socket) unary(ctx context.Context, f rpcFrame) {
	started := time.Now()
	var v any
	var e error
	scope := "orchestration:read"
	switch f.Tag {
	case "mcpGateway.signIn.start", "mcpGateway.signIn.complete", "mcpGateway.signOut", "tools.agentMcpServers", "server.prepareAcpRegistryAgent", "server.updateProvider", "provider.install.remove", "provider.install.start", "provider.install.cancel", "provider.auth.logout", "provider.auth.start", "provider.auth.cancel", "provider.auth.complete", "provider.auth.respond", "provider.consumeResetCredit":
		scope = "providers:manage"
	case "server.listTextGeneratorModels":
		if !c.allowed(f.ID, "settings:write") {
			return
		}
		scope = ""
		if secretReference(asObject(f.Payload["config"])["apiKey"]) {
			scope = "providers:manage"
		}
	case "guestShare.create":
		if !c.allowed(f.ID, "access:write") {
			return
		}
		scope = "orchestration:read"
	case "cloud.getRelayClientStatus":
		scope = "relay:read"
	case "peerLinks.list":
		scope = "access:read"
	case "peerLinks.link", "peerLinks.unlink", "peerLinks.answerRequest", "peerLinks.pairClient", "peerLinks.pairLink":
		scope = "access:write"
	case "secrets.answerRequest":
		scope = "orchestration:operate"
		if asObject(f.Payload["answer"])["type"] == "reference" && !c.allowed(f.ID, "providers:manage") {
			return
		}
	case "workflows.saveDefinition", "workflows.deleteDefinition", "workspace.approveLayoutCommands", "terminal.open", "terminal.write", "terminal.resize", "terminal.clear", "terminal.close":
		scope = "terminal:operate"
	case "issues.react", "issues.setState", "issues.create", "issues.comment", "issues.update", "pullRequests.setFilesViewed", "pullRequests.requestReviewers", "pullRequests.setLabels", "pullRequests.runAction", "pullRequests.submitReview", "pullRequests.update", "pullRequests.comment", "pullRequests.updateComment", "pullRequests.replyToThread", "pullRequests.setThreadResolution", "pullRequests.setReaction", "sourceControl.star", "projectClone.start", "projectClone.cancel", "projectClone.retry", "sourceControl.publishRepository", "sourceControl.cloneRepository", "git.preparePullRequestThread", "workspace.addTaskFolderRepository", "vcs.createWorktree", "vcs.removeWorktree", "vcs.pull", "vcs.createRef", "vcs.switchRef", "vcs.init":
		scope = "source-control:write"
	case "preview.open", "preview.close", "preview.adjust", "preview.resize", "preview.reportStatus":
		scope = "preview:operate"
	case "agentSessions.import", "shell.openInEditor", "pullRequests.generateReviewGuide":
		scope = "orchestration:operate"
	case "assets.createUrl":
		resource := asObject(f.Payload["resource"])
		switch resource["_tag"] {
		case "workspace-file", "media-file", "draft-workspace-file":
			scope = "filesystem:read"
		case "native-app-icon":
			if asObject(resource["app"])["_tag"] == "app-path" {
				scope = "filesystem:read"
			}
		}
	case "threadHandoff.start", "threadHandoff.adopt", "threadHandoff.cancel", "threads.moveWorkspace", "scheduledTasks.runNow", "scheduledTasks.upsert", "scheduledTasks.setEnabled", "scheduledTasks.delete", "scheduledTasks.rotateWebhookToken", "scheduledTasks.listWebhookDeliveries", "scheduledTasks.getWebhookDelivery", "workflows.answer", "workflows.resume", "workflows.cancel", "worktreeSetup.cancel", "assets.persistChatAttachments", "attachments.createUploadUrl", "attachments.delete", "projects.ensureScratch", "projects.createNew", "projects.createFromThread", "projects.mutate", "orchestration.dispatchCommand", "orchestration.launchThread", "orchestration.forceStopThread":
		scope = "orchestration:operate"
	case "server.checkSecretSource", "sourceControl.signInStart", "sourceControl.signInWait", "sourceControl.signInCancel", "server.upsertKeybinding", "server.removeKeybinding":
		scope = "settings:write"
	case "server.updateSettings":
		scopes := settingsWriteScopes(asObject(f.Payload["patch"]), f.Payload["providerInstanceMutation"] != nil)
		for _, required := range scopes {
			if !c.allowed(f.ID, required) {
				return
			}
		}
		scope = ""
	case "workflows.getDefinition", "workspace.taskFolder", "workspace.layoutCommands", "workspace.scanFolders", "workspace.listFolders", "review.getBranchCommits", "review.getDiffPreview", "review.getDiffFileContents", "filesystem.getMetadata", "filesystem.browse", "projects.readFile", "projects.listEntries", "projects.listIgnoredFiles", "projects.searchContents", "projects.searchEntries":
		scope = "filesystem:read"
	case "projects.writeFile":
		scope = "filesystem:write"
	case "server.runStorageCleanup":
		scope = "settings:write"
	case "server.reclaimDatabaseSpace":
		scope = "environment:maintain"
	case "server.getTraceDiagnostics", "server.getUsageSummary", "server.refreshUsageRates":
		scope = "diagnostics:read"
	}
	if scope != "" && !c.allowed(f.ID, scope) {
		return
	}
	switch f.Tag {
	case "workflows.answer":
		e = c.answerWorkflow(ctx, f.Payload)
	case "workflows.resume", "workflows.cancel":
		e = c.workflowRPCControl(ctx, strings.TrimPrefix(f.Tag, "workflows."), f.Payload)
	case "workflows.about":
		v, e = c.workflowRunsAbout(ctx, f.Payload)
	case "workflows.get":
		v, e = c.workflowRun(ctx, rawString(f.Payload, "runId"))
	case "workflows.getDefinition", "workflows.saveDefinition", "workflows.deleteDefinition":
		v, e = c.workflowDefinition(ctx, f.Tag, f.Payload)
	case "git.preparePullRequestThread":
		if f.Payload["mode"] == "worktree" && f.Payload["threadId"] != nil && !c.allowed(f.ID, "orchestration:operate") {
			return
		}
		v, e = c.preparePullRequestThread(ctx, f.Payload)
	case "projectClone.start":
		v, e = c.startProjectClone(ctx, f.Payload)
	case "projectClone.cancel", "projectClone.retry":
		var applied bool
		applied, e = c.projectCloneAction(ctx, str(f.Payload, "projectId"), f.Tag)
		v = object{"applied": applied}
	case "sourceControl.appAccess", "sourceControl.starred", "sourceControl.star":
		v = c.sourceControlAccount(ctx, f.Tag, f.Payload)
	case "sourceControl.signInStart", "sourceControl.signInWait", "sourceControl.signInCancel":
		v, e = c.signInCall(ctx, f.Tag, f.Payload)
	case "server.discoverSourceControl":
		v = c.discoverSourceControl(ctx)
	case "sourceControl.publishRepository":
		v, e = c.publishRepository(ctx, f.Payload)
	case "sourceControl.cloneRepository":
		v, e = c.cloneRepository(ctx, f.Payload, 2*time.Minute)
	case "sourceControl.lookupRepository":
		v, e = c.lookupRepository(ctx, f.Payload)
	case "git.resolvePullRequest":
		v, e = c.resolvePullRequest(ctx, rawString(f.Payload, "cwd"), rawString(f.Payload, "reference"))
	case "terminal.open", "terminal.write", "terminal.resize", "terminal.clear", "terminal.close":
		v, e = c.terminalCall(ctx, f.Tag, f.terminal, f.Payload)
	case "vcs.createWorktree", "vcs.removeWorktree":
		v, e = c.worktreeCall(ctx, f.Tag, f.git, c.scope("terminal:operate") || c.scope("orchestration:operate"))
	case "vcs.pull", "vcs.refreshStatus":
		v, e = c.gitStatusCall(ctx, f.git, f.Tag == "vcs.pull")
	case "vcs.refreshBranch", "vcs.listRefs", "vcs.createRef", "vcs.switchRef", "vcs.init":
		v, e = c.gitBranchCall(ctx, f.Tag, f.git)
	case "review.getBranchCommits", "review.getDiffPreview", "review.getDiffFileContents":
		v, e = c.reviewCall(ctx, f.Tag, f.review)
	case "workspace.addTaskFolderRepository":
		v, e = c.addTaskRepository(ctx, rawString(f.Payload, "threadId"), rawString(f.Payload, "repositoryPath"))
	case "workspace.taskFolder":
		v, e = c.taskFolder(rawString(f.Payload, "worktreePath"))
	case "workspace.layoutCommands":
		v, e = c.layoutCommands(rawString(f.Payload, "projectId"))
	case "workspace.approveLayoutCommands":
		v, e = c.approveLayoutCommands(rawString(f.Payload, "projectId"), arrayField(f.Payload, "approvals"))
	case "workspace.scanFolders":
		v, e = scanFolders(rawString(f.Payload, "workspaceRoot"), trackedFolderLimit)
	case "workspace.listFolders":
		v, e = c.listFolders(rawString(f.Payload, "projectId"))
	case "filesystem.getMetadata":
		v, e = c.fileMetadata(f.Payload)
	case "filesystem.browse":
		v, e = c.browse(f.Payload)
	case "projects.readFile":
		v, e = c.readFile(f.Payload)
	case "projects.writeFile":
		v, e = c.writeFile(f.Payload)
	case "projects.listEntries", "projects.listIgnoredFiles", "projects.searchContents", "projects.searchEntries":
		v, e = c.projectEntries(f.Tag, f.Payload)
	case "server.reclaimDatabaseSpace":
		e = c.requestReclaim(ctx)
	case "preview.open", "preview.list", "preview.close", "preview.resize", "preview.adjust", "preview.reportStatus":
		v, e = c.previewRequest(f.Tag, f.Payload)
		if e == nil && v == nil {
			c.writeExit(f.ID, object{"_tag": "Success"})
			return
		}
	case "agentSessions.scan":
		v, e = c.scanAgentSessions(ctx)
	case "agentSessions.import":
		v, e = c.importAgentSessions(ctx, f.Payload)
	case "shell.openInEditor":
		if e = c.launchEditor(ctx, f.Payload); e != nil {
			break
		}
		c.writeExit(f.ID, object{"_tag": "Success"})
		return
	case "server.reportClientActivity":
		c.reportClientActivity(f.Payload)
		c.writeExit(f.ID, object{"_tag": "Success"})
		return
	case "server.getTraceDiagnostics":
		v = c.trace.diagnostics()
	case "peerLinks.threadHistoryPage", "peerLinks.threadItem":
		v, e = c.readPeerThread(ctx, f.Tag, f.Payload)
	case "peerLinks.list", "peerLinks.names":
		v, e = c.listPeerLinks(ctx, f.Tag == "peerLinks.names")
	case "peerLinks.pairClient", "peerLinks.pairLink":
		if f.Tag == "peerLinks.pairLink" {
			for _, required := range accessLevelScopes(rawString(f.Payload, "access")) {
				if !c.allowed(f.ID, required) {
					return
				}
			}
		}
		v, e = c.requestPeerPairing(ctx, f.Payload)
	case "peerLinks.link":
		v, e = c.linkPeer(ctx, f.Payload)
	case "peerLinks.answerRequest":
		e = c.answerLinkRequest(ctx, f.Payload)
	case "secrets.answerRequest":
		e = c.answerSecretRequest(ctx, f.Payload)
	case "peerLinks.unlink":
		v, e = c.unlinkPeer(ctx, rawString(f.Payload, "environmentId"))
	case "guestShare.create":
		v, e = c.createGuestShare(ctx, rawString(f.Payload, "threadId"))
	case "cloud.getRelayClientStatus":
		v = c.relayClientStatus(ctx)
	case "server.probe":
		v = object{"serverTime": now()}
	case "server.listTextGeneratorModels":
		v, e = c.listTextGeneratorModels(ctx, f.Payload)
	case "server.checkSecretSource":
		v = c.checkSecretSource(ctx, asObject(f.Payload["source"]))
	case "provider.auth.logout", "provider.auth.start", "provider.auth.cancel", "provider.auth.complete", "provider.auth.respond":
		v, e = c.providerAuth(f.Tag, f.Payload)
	case "provider.install.start":
		v, e = c.startCodexInstall(ctx, str(f.Payload, "instanceId"))
	case "provider.install.remove":
		v, e = c.removeCodexInstall(ctx, str(f.Payload, "instanceId"))
	case "provider.install.cancel":
		v, e = c.cancelCodexInstall(ctx, str(f.Payload, "instanceId"), str(f.Payload, "operationId"))
	case "provider.consumeResetCredit":
		v, e = c.consumeResetCredit(ctx, f.Payload)
	case "server.updateProvider":
		v, e = c.updateProvider(ctx, f.Payload)
	case "server.searchAcpRegistry", "server.prepareAcpRegistryAgent":
		reason := "registry_unavailable"
		if f.Tag == "server.searchAcpRegistry" {
			v, e = c.searchRegistry(ctx, f.Payload)
		} else {
			var a registryAgent
			a, e = c.registryAgent(ctx, rawString(f.Payload, "agentId"))
			if e == nil {
				kind, target, dist := a.dist("auto")
				reason = "install_failed"
				if kind == "" {
					e = errors.New("no compatible ACP Registry distribution")
				} else {
					_, e = c.installRegistry(ctx, a, kind, target, dist)
					v = object{"agentId": a.ID, "version": a.Version, "distribution": kind, "prepared": true}
				}
			}
		}
		if e != nil {
			c.fail(f.ID, object{"_tag": "Fail", "error": object{"_tag": "AcpRegistryOperationError", "reason": reason, "message": e.Error()}})
			return
		}
	case "server.refreshProviders":
		v, e = c.refreshProviders(ctx, f.Payload)
	case "server.getProviderRuntimeModeLimits":
		v = c.providerModeLimits(f.Payload)
	case "server.getConfig":
		v, e = c.config()
		if e == nil && c.fileUploads != nil {
			env := asObject(asObject(v)["environment"])
			asObject(env["capabilities"])["fileAttachments"] = c.fileUploads
		}
	case "orchestration.forceStopThread":
		v, e = c.forceStopThread(ctx, f.Payload)
	case "orchestration.launchThread":
		if signOutPrompt(asObject(f.Payload["initialMessage"]), "text") && !c.allowed(f.ID, "providers:manage") {
			return
		}
		v, e = c.launch(f.Payload)
	case "orchestration.dispatchCommand":
		switch f.Payload["type"] {
		case "message.dispatch":
			if signOutPrompt(f.Payload, "text") && !c.allowed(f.ID, "providers:manage") {
				return
			}
		case "delegated_task.request":
			if signOutPrompt(f.Payload, "task") && !c.allowed(f.ID, "providers:manage") {
				return
			}
		case "queued-run.edit":
			var allowed bool
			allowed, e = c.editSignOutAllowed(f)
			if e != nil {
				break
			}
			if !allowed {
				return
			}
		}
		v, e = c.dispatch(f.Payload)
	case "orchestration.getTurnDiff", "orchestration.getFullThreadDiff":
		v, e = c.getCheckpointDiff(ctx, f.Tag, f.Payload)
	case "pullRequests.requestReviewers", "pullRequests.setLabels", "pullRequests.runAction", "pullRequests.submitReview", "pullRequests.update", "pullRequests.comment", "pullRequests.updateComment", "pullRequests.replyToThread", "pullRequests.setThreadResolution", "pullRequests.setReaction":
		v, e = c.mutatePullDiscussion(ctx, strings.TrimPrefix(f.Tag, "pullRequests."), f.Payload)
		if e == nil && f.Tag == "pullRequests.runAction" {
			c.requestPullRef(ctx, f.Payload)
		}
	case "pullRequests.reviewerCandidates", "pullRequests.labelCandidates":
		v, e = c.pullCandidates(ctx, strings.TrimPrefix(f.Tag, "pullRequests."), f.Payload)
	case "issues.react", "issues.setState", "issues.create", "issues.comment", "issues.update":
		v, e = c.issueWrite(ctx, strings.TrimPrefix(f.Tag, "issues."), f.Payload)
	case "issues.templates":
		v, e = c.issueTemplates(ctx, f.Payload)
	case "issues.detail":
		v, e = c.issueDetailRPC(ctx, f.Payload)
	case "issues.comments", "issues.candidates":
		v, e = c.issueReadRPC(ctx, strings.TrimPrefix(f.Tag, "issues."), f.Payload)
	case "issues.list":
		v, e = c.issueListRPC(ctx, f.Payload)
	case "pullRequests.list":
		v, e = c.pullList(ctx, f.Payload)
	case "pullRequests.filterOptions":
		v, e = c.pullFilterOptions(ctx, f.Payload)
	case "pullRequests.listStats":
		v, e = c.pullListStats(ctx, f.Payload)
	case "pullRequests.diffFileContents":
		v, e = c.pullDiffFileContents(ctx, f.Payload)
	case "pullRequests.activity":
		v, e = c.pullActivity(ctx, f.Payload)
	case "pullRequests.reviewGuide", "pullRequests.generateReviewGuide":
		v, _, e = c.reviewGuideRequest(ctx, f.Payload, f.Tag == "pullRequests.generateReviewGuide")
	case "pullRequests.detail":
		v, e = c.pullDetail(ctx, f.Payload)
	case "pullRequests.checks":
		v, e = c.pullChecks(ctx, f.Payload)
	case "pullRequests.preview":
		v, e = c.pullPreview(ctx, f.Payload)
	case "pullRequests.threadComments":
		v, e = c.pullThreadComments(ctx, f.Payload)
	case "pullRequests.filesViewed":
		v, e = c.pullViewedFiles(ctx, f.Payload)
	case "pullRequests.setFilesViewed":
		e = c.setPullViewedFiles(ctx, f.Payload)
	case "pullRequests.changeBreakdown":
		v, e = c.pullChangeBreakdown(ctx, f.Payload)
	case "pullRequests.reportState":
		e = c.reportPullState(ctx, f.Payload)
	case "pullRequests.summary":
		v, e = c.pullSummary(ctx, f.Payload)
	case "pullRequests.stack":
		v, e = c.pullStack(ctx, f.Payload)
	case "pullRequests.invalidate":
		c.invalidatePulls(ctx, f.Payload)
		if f.Payload["filesViewedOnly"] != true {
			c.requestPullRef(ctx, asObject(f.Payload["reference"]))
		}
	case "pullRequests.routing", "pullRequests.routingIdentity":
		v, e = c.pullRouting(ctx, f.Payload, f.Tag == "pullRequests.routingIdentity")
	case "pullRequests.linkedThreads":
		v, e = c.linkedPullThreads(ctx, f.Payload)
	case "issues.linkedThreads":
		v, e = c.linkedIssueThreads(ctx, f.Payload)
	case "orchestration.getOlderSettledThreads":
		v, e = c.olderSettledPage(ctx, f.Payload)
	case "orchestration.searchThread":
		v, e = c.findThread(ctx, f.Payload, nil)
	case "orchestration.searchThreads":
		v, e = c.searchThreads(ctx, f.Payload)
	case "worktreeSetup.cancel":
		v, e = c.cancelSetup(ctx, rawString(f.Payload, "threadId"))
	case "orchestration.getNativeChildWork":
		v, e = c.nativeChildWork(ctx, rawString(f.Payload, "threadId"))
	case "orchestration.getWorkflowScript":
		v, e = readWorkflowScript(rawString(f.Payload, "scriptPath"))
	case "orchestration.getThreadFamily", "orchestration.getWorktreeThreadIds":
		v, e = c.lookupShellRows(ctx, f.Payload, f.Tag == "orchestration.getThreadFamily")
	case "orchestration.getThreadTitles", "orchestration.getThreadLinkMetadata":
		v, e = c.threadLinks(f.Payload, f.Tag == "orchestration.getThreadLinkMetadata")
	case "orchestration.getArchivedShellSnapshot":
		v, e = c.shellSnapshot(true, shellTrim{})
	case "orchestration.getTurnItem":
		v, e = c.turnItem(f.Payload)
	case "orchestration.getThreadProjection":
		var snap object
		id := str(f.Payload, "threadId")
		snap, e = c.boundedSnapshot(id, snapshotOptions{legacyProjection: true})
		if e == nil {
			v = snap["projection"]
		} else {
			e = threadSnapshotError(id, e)
		}
	case "server.upsertKeybinding", "server.removeKeybinding":
		v, e = c.editKeys(f.keyEdit, f.Tag == "server.upsertKeybinding")
	case "server.runStorageCleanup":
		v, e = c.runStorageRetention(ctx, "manual")
	case "server.getUsageSummary":
		v, e = c.usageSummary(ctx, f.Payload)
	case "server.refreshUsageRates":
		v = c.refreshUsageRates(ctx)
	case "server.getSettings":
		var settings object
		settings, e = c.settings()
		v = c.clientSettings(settings)
	case "server.updateSettings":
		p, ok := f.Payload["patch"].(map[string]any)
		if !ok {
			e = errors.New("invalid settings patch")
		} else {
			var settings object
			if f.hostSettings != nil {
				asObject(p["sourceControlHosts"])["github"] = f.hostSettings
			}
			settings, e = c.updateSettings(p, asObject(f.Payload["providerInstanceMutation"]))
			v = c.clientSettings(settings)
		}
	case "attachments.createUploadUrl":
		v, e = c.issueUpload(f.Payload)
	case "attachments.delete":
		c.deletePendingAttachment(rawString(f.Payload, "attachmentId"))
	case "assets.persistChatAttachments":
		v, e = c.persistChatAttachments(ctx, f.Payload)
	case "assets.createUrl":
		v, e = c.issueAssetURL(asObject(f.Payload["resource"]))
	case "scheduledTasks.runNow":
		var run object
		run, e = c.runScheduledTask(ctx, rawString(f.Payload, "id"), "manual")
		v = object{"task": run["task"]}
	case "scheduledTasks.upsert":
		v, e = c.saveScheduledTask(ctx, f.Payload, c.scope("terminal:operate"))
	case "scheduledTasks.setEnabled":
		v, e = c.setScheduledTaskEnabled(ctx, rawString(f.Payload, "id"), f.Payload["enabled"] == true, c.scope("terminal:operate"))
	case "scheduledTasks.delete":
		v, e = c.deleteScheduledTask(ctx, rawString(f.Payload, "id"))
	case "scheduledTasks.rotateWebhookToken":
		v, e = c.rotateScheduledWebhook(ctx, rawString(f.Payload, "id"))
	case "scheduledTasks.listWebhookDeliveries", "scheduledTasks.getWebhookDelivery":
		v, e = c.webhookDeliveries(ctx, f.Payload, f.Tag == "scheduledTasks.getWebhookDelivery")
	case "mcpGateway.serverIcons", "mcpGateway.servers", "mcpGateway.signIn.start", "mcpGateway.signIn.complete", "mcpGateway.signOut":
		v, e = c.gatewayAction(ctx, f.Tag, f.Payload)
	case "threadHandoff.start":
		v, e = c.startPeerHandoff(ctx, f.Payload)
	case "threadHandoff.options":
		v, e = c.handoffOptions(ctx, rawString(f.Payload, "threadId"))
	case "threadHandoff.adopt", "threadHandoff.cancel":
		v, e = c.changeHandoff(rawString(f.Payload, "threadId"), f.Payload, f.Tag == "threadHandoff.adopt")
	case "tools.agentMcpServers":
		v = findAgentMcpServers()
	case "tools.list":
		v, e = c.listAgentTools(ctx, f.Payload)
	case "threads.moveWorkspace":
		v, e = c.moveWorkspace(rawString(f.Payload, "threadId"), asObject(f.Payload["target"]))
	case "projects.createFromThread":
		v, e = c.promoteScratch(ctx, rawString(f.Payload, "threadId"))
	case "projects.createNew":
		v, e = c.createNamedProject(ctx, rawString(f.Payload, "name"))
	case "projects.ensureScratch":
		v, e = c.ensureScratch()
	case "projects.mutate":
		if _, ok := f.Payload["scripts"]; ok && !c.allowed(f.ID, "settings:write") {
			return
		}
		v, e = c.mutateDecoded(f.Payload)
	default:
		c.fail(f.ID, object{"_tag": "Die", "defect": "Unknown request tag: " + f.Tag})
		return
	}
	if ctx.Err() != nil {
		if context.Cause(ctx) == errClientInterrupt && c.connectionCtx.Err() == nil {
			c.fail(f.ID, object{"_tag": "Interrupt", "fiberId": c.rpcSequence.Add(1)})
		}
		return
	}
	if f.Tag != "server.getTraceDiagnostics" && c.traceRPC {
		c.trace.rpc(f.Tag, started, e != nil)
	}
	if e != nil {
		c.log.Warn("RPC failed", "method", f.Tag, "duration_ms", time.Since(started).Milliseconds())
		c.failError(f.ID, e)
		return
	}
	c.log.Debug("RPC completed", "method", f.Tag, "duration_ms", time.Since(started).Milliseconds())
	switch f.Tag {
	case "orchestration.getOlderSettledThreads", "orchestration.getThreadFamily", "orchestration.getArchivedShellSnapshot":
		v = shellWireInput(f.Payload).encode(asObject(v), false)
	}
	c.writeExit(f.ID, object{"_tag": "Success", "value": v})
}
func (s *Server) shellSnapshot(archive bool, trim shellTrim) (object, error) {
	snap, err := s.rawShellSnapshot(archive, trim)
	if err == nil {
		s.enrichShellProjects(snap)
	}
	return snap, err
}
func (s *Server) rawShellSnapshot(archive bool, trim shellTrim) (object, error) {
	tx, e := s.exportReaders.BeginTx(s.ctx, nil)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	projects, e := projectRows(tx, true)
	if e != nil {
		return nil, e
	}
	var seq int64
	e = tx.QueryRow(shellSequenceSQL).Scan(&seq)
	if e != nil {
		return nil, e
	}
	archivedPredicate := "t.archived_at IS NULL"
	if archive {
		archivedPredicate = "t.archived_at IS NOT NULL"
	}
	var idx *shellTrimIndex
	var args []any
	if !archive && (trim.idle || trim.older) {
		idx, e = readShellTrimIndex(tx)
		if e != nil {
			return nil, e
		}
		ids := idx.keptIDs(trim)
		archivedPredicate += " AND t.thread_id IN (SELECT value FROM json_each(?))"
		args = append(args, jsonValue(ids))
	}
	threads, e := shellThreadRows(tx, archivedPredicate, args...)
	if e != nil {
		return nil, e
	}
	snapshot := object{"schemaVersion": 2, "snapshotSequence": seq, "projects": projects, "threads": threads}
	if idx != nil {
		snapshot["threads"] = idx.trim(threads, trim)
		if trim.older {
			snapshot["olderSettled"] = object{"before": iso(time.UnixMilli(idx.before)), "asOfSequence": seq, "counts": idx.counts}
		}
	}
	if !archive {
		snapshot["archivedThreads"] = []any{}
	}
	return snapshot, tx.Commit()
}

func (c *socket) stream(ctx context.Context, f rpcFrame, topic string, acks <-chan struct{}) {
	var window chunkWindow
	if !c.allowed(f.ID, "orchestration:read") {
		return
	}
	sub := &streamSubscription{topic: topic, wake: make(chan struct{}, 1)}
	c.mu.Lock()
	c.subs[sub] = struct{}{}
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.subs, sub); c.mu.Unlock() }()
	var textDeltas *textDeltaEncoder
	if strings.HasPrefix(topic, "thread/") && f.Payload["acceptTextDeltas"] == true {
		textDeltas = &textDeltaEncoder{records: map[string][]object{}}
	}
	var sent shellHistory
	if topic == "shell" {
		sent = make(shellHistory)
	}
	refresh := false
	var changes []identityChange
	var lastIdentityFrame string
	var baselines shellBaselines
	if topic == "shell" && f.Payload["acceptShellDeltas"] == true {
		baselines = make(shellBaselines)
	}
	var cursor int64 = -1
	initial := true
	if after, ok := f.Payload["afterSequence"].(float64); ok && safeInteger(after) && after >= 0 && (topic == "shell" || strings.HasPrefix(topic, "thread/")) {
		cursor = int64(after)
	}
	for {
		var values []object
		var e error
		handled := false
		if cursor >= 0 && !refresh {
			if topic == "shell" {
				values, cursor, handled, e = c.replayShell(ctx, cursor, initial, rawString(f.Payload, "knownProjectIdentities"))
				if initial && !handled && e == nil && f.Payload["httpSnapshotFallback"] == true {
					c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": []object{{"kind": "snapshot-required"}}})
					c.writeExit(f.ID, object{"_tag": "Success"})
					return
				}
			} else {
				values, cursor, handled, e = c.threadDelta(strings.TrimPrefix(topic, "thread/"), cursor, initial)
			}
			if handled && initial && f.Payload["requestCompletionMarker"] == true {
				values = append(values, object{"kind": "synchronized"})
			}
		}
		if !handled && e == nil {
			switch topic {
			case "shell":
				var v object
				v, e = c.rawShellSnapshot(false, shellTrim{idle: f.Payload["omitIdleSubagents"] == true, older: f.Payload["omitOlderSettled"] == true})
				values = []object{{"kind": "snapshot", "snapshot": v}}
				if e == nil {
					cursor, _ = v["snapshotSequence"].(int64)
					resolved := c.enrichShellProjects(v)
					if initial && len(resolved) > 0 {
						values = append(values, identityFrame(v, resolved))
					}
				}
				if marker, _ := f.Payload["requestCompletionMarker"].(bool); marker {
					values = append(values, object{"kind": "synchronized"})
				}
			case "lifecycle":
				values = []object{{"version": 1, "sequence": 1, "type": "welcome", "payload": object{"environment": c.descriptor(), "cwd": c.Cwd, "projectName": filepath.Base(c.Cwd)}}, {"version": 1, "sequence": 2, "type": "ready", "payload": object{"environment": c.descriptor(), "at": c.started}}}
			default:
				if strings.HasPrefix(topic, "thread/") {
					var snap object
					id := strings.TrimPrefix(topic, "thread/")
					if f.Payload["acceptBoundedSnapshot"] == true {
						snap, e = c.boundedSnapshot(id, snapshotOptions{deferTurns: f.Payload["acceptDeferredTurns"] == true, pruneMessages: f.Payload["acceptPrunedOffWindowMessages"] == true, deferWork: f.Payload["acceptDeferredWork"] == true, compactBodies: f.Payload["acceptCompactItemBodies"] == true, compactItems: f.Payload["acceptCompactTurnItems"] == true, dedupe: f.Payload["acceptDedupedBodies"] == true, compactIDs: false})
					} else {
						snap, e = c.threadSnapshot(id)
						if e == nil {
							projection := snap["projection"].(object)
							wireProjection(projection)
							if f.Payload["acceptDedupedBodies"] == true {
								dedupeProjectionBodies(projection)
							}
						}
					}
					if e != nil {
						c.failError(f.ID, threadSnapshotError(id, e))
						return
					}
					if textDeltas != nil {
						textDeltas.seed(snap)
					}
					if f.Payload["acceptBoundedSnapshot"] == true && f.Payload["acceptCompactIds"] == true {
						compactRecordIDs(snap)
					}
					cursor, _ = snap["snapshotSequence"].(int64)
					snap["kind"] = "snapshot"
					values = []object{snap}
					if f.Payload["requestCompletionMarker"] == true {
						values = append(values, object{"kind": "synchronized"})
					}
				} else {
					e = fmt.Errorf("unknown subscription %q", topic)
				}
			}
		}
		if e == nil && len(changes) > 0 {
			for batch := range slices.Chunk(changes, 64) {
				var live object
				live, e = c.liveIdentityFrame(batch)
				if e != nil {
					break
				}
				values = append(values, live)
			}
		}
		if topic == "shell" {
			values = dedupeIdentityFrames(values, &lastIdentityFrame)
			for i, frame := range values {
				if baselines != nil {
					frame = baselines.delta(frame)
				}
				values[i] = shellWireInput(f.Payload).encode(frame, true)
			}
		}
		initial = false
		if strings.HasPrefix(topic, "thread/") {
			values = coalesceThreadFrames(values)
		}
		if textDeltas != nil {
			values = textDeltas.encode(values)
		}
		if sent != nil {
			values = sent.filter(values)
		}
		if e != nil {
			c.fail(f.ID, object{"_tag": "Die", "defect": e.Error()})
			return
		}
		if len(values) > 0 {
			if acks != nil && !window.acquire(ctx, acks) {
				return
			}
			if c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": values}) != nil {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-sub.wake:
			if topic == "shell" {
				select {
				case <-ctx.Done():
					return
				case <-time.After(50 * time.Millisecond):
				}
			}
			c.mu.Lock()
			// Drain the wake under the same lock as its accumulated refresh flag.
			select {
			case <-sub.wake:
			default:
			}
			refresh, sub.refresh = sub.refresh, false
			changes, sub.identities = sub.identities, nil
			c.mu.Unlock()
		}
	}
}

// Config, shell and thread streams admit eight chunks ahead of the reader.
type chunkWindow int

func (w *chunkWindow) acquire(ctx context.Context, acks <-chan struct{}) bool {
	for *w > 0 {
		if *w >= 8 {
			select {
			case <-ctx.Done():
				return false
			case <-acks:
			}
		} else {
			select {
			case <-acks:
			default:
				*w++
				return true
			}
		}
		*w--
	}
	*w++
	return true
}
