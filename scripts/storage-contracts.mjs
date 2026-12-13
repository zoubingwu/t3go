// Extract historical import and persisted projection wire shapes from the pinned checkout. Runtime decoding is native Go.
import path from "node:path";
import { createRequire, registerHooks } from "node:module";
import { pathToFileURL } from "node:url";
import { execFileSync } from "node:child_process";
import { readFileSync, realpathSync, writeFileSync } from "node:fs";

const source = path.resolve(process.argv[2]);
const revision = execFileSync("git", ["-C", source, "rev-parse", "HEAD"], {
  encoding: "utf8",
}).trim();
if (revision !== "64fe9a63cd58b36bf61ef950796c1a2f7fcfcbff")
  throw Error("Expected the v0.1.16 checkout");
const contracts = await import(
  path.join(source, "packages/contracts/src/index.ts")
);
const require = createRequire(path.join(source, "apps/server/package.json"));
const S = await import(require.resolve("effect/Schema"));
const seen = new Map();
const nodes = [];
function describe(ast) {
  if (seen.has(ast)) return seen.get(ast);
  const node = { type: ast._tag };
  const id = nodes.length;
  nodes.push(node);
  seen.set(ast, id);
  if (ast.propertySignatures?.length) {
    node.fields = {};
    node.order = ast.propertySignatures.map((field) => field.name);
    node.required = [];
    for (const { name, type } of ast.propertySignatures) {
      node.fields[name] = describe(type);
      const absent = S.decodeUnknownOption(S.Struct({ field: S.make(type) }))(
        {},
      );
      if (absent._tag === "None") node.required.push(name);
      else if (absent.value.field !== undefined)
        (node.defaults ??= {})[name] = absent.value.field;
    }
  }
  if (node.fields) {
    const keys = Object.keys(node.fields).filter(
      (k) => k === "id" || /Ids?$/.test(k),
    );
    if (keys.length) node.idKeys = keys;
  }
  if (ast === contracts.ChatFileAttachment.ast) {
    node.fields.fullSizeBytes = node.fields.sizeBytes;
    node.order.push("fullSizeBytes");
  }
  if (ast._tag === "Declaration")
    node.type =
      ast.annotations?.expected === "JSON value" ? "Unknown" : ast.annotations?.expected === "Duration" && ast.encoding?.[0]?.to._tag === "Number" ? "DurationMillis" : "DateTime";
  if (ast.indexSignatures?.length)
    node.index = describe(ast.indexSignatures[0].type);
  if (ast.types) node.members = ast.types.map(describe);
  if (ast.rest?.length) node.item = describe(ast.rest[0]);
  if (ast.thunk) node.item = describe(ast.thunk());
  if (ast._tag === "Literal") node.value = ast.literal;
  if (ast._tag === "String" && ast.encoding) {
    node.trim = true;
    if (ast.checks?.some((check) => contracts.GitRefName.ast.checks?.includes(check)))
      node.asciiTrim = true;
    for (const check of ast.encoding[0].to.checks ?? []) {
      const max = check.annotations?.representation?.payload?.maxLength;
      if (max !== undefined) node.encodedMaxLength = max;
    }
  }
  for (const check of (ast.checks ?? []).flatMap((check) => check.checks ?? [check])) {
    const rule = check.annotations?.representation;
    if (check.annotations?.title === "otherTypename") {
      const names = check.annotations.message.match(/"[^"]+"/g);
      if (names) node.excludedTypenames = names.map((value) => JSON.parse(value));
    }
    if (check.annotations?.expected === "a non-blank string")
      node.minLength = 1;
    if (!rule) continue;
    if (
      ast._tag === "Number" &&
      (rule.payload?.minimum !== undefined ||
        rule.payload?.maximum !== undefined)
    ) {
      (node.bounds ??= []).push({
        ...rule.payload,
        expected: check.annotations.expected,
      });
    }
    if (ast._tag === "String" && rule.payload?.minLength !== undefined)
      node.minLengthExpected = check.annotations.expected;
    if (rule.id.endsWith("/isInt")) node.integer = true;
    if (rule.id.endsWith("/isPattern")) {
      node.pattern = rule.payload.source;
      node.ignoreCase = rule.payload.flags.includes("i");
    } else Object.assign(node, rule.payload);
  }
  return id;
}
function addNullableRpcFields(key, variant, id = roots[key]) {
  // Optional command fields also accept JSON null on the Effect RPC transport.
  const wire = S.toEncoded(S.toCodecJson(S.make(variant))).ast;
  for (const field of wire.propertySignatures) {
    if (field.type.types?.some((member) => member._tag === "Null")) {
      const fields = nodes[id].fields;
      const original = fields[field.name];
      const nullable = field.type.types.find(
        (member) => member._tag === "Null",
      );
      const members =
        nodes[original].type === "Union"
          ? nodes[original].members
          : [original];
      if (!members.some((id) => nodes[id].type === "Null")) {
        fields[field.name] = nodes.length;
        nodes.push({
          type: "Union",
          members: [...members, describe(nullable)],
        });
      }
    }
  }
}
const roots = {};
for (const name of [
  "ModelSelection",
  "ChatAttachment",
  "ThreadLinkedPullRequest",
  "ThreadPullRequestLink",
  "OrchestrationMessageContext",
  "ComposerContextRecord",
  "OrchestrationV2AppThreadJson",
  "OrchestrationV2ThreadShell",
  "OrchestrationV2TurnItemJson",
  "OrchestrationV2RunJson",
  "OrchestrationV2RunAttemptJson",
  "OrchestrationV2ExecutionNodeJson",
  "OrchestrationV2SubagentJson",
  "OrchestrationV2ProviderSessionJson",
  "OrchestrationV2ProviderThreadJson",
  "OrchestrationV2ProviderTurnJson",
  "OrchestrationV2RuntimeRequestJson",
  "OrchestrationV2ConversationMessageJson",
  "OrchestrationV2PlanArtifact",
  "OrchestrationV2CheckpointScopeJson",
  "OrchestrationV2CheckpointJson",
  "OrchestrationV2ContextHandoffJson",
  "OrchestrationV2ContextTransferJson",
  "ProjectSettingsOverrides",
  "ProjectScript",
  "SourceControlWritingStyleSettings",
  "ProjectMutation",
  "SecretReference",
  "T3ProjectFile",
  "WorkspaceApproveLayoutCommandsInput",
  "TaskFolder",
  "ProjectTrackedFolders",
  "OrchestrationV2ThreadLaunchInput",
  "ProviderRuntimeModeLimitsInput",
  "AssetCreateUrlInput",
  "AttachmentCreateUploadUrlInput",
  "AgentAttachmentCreateUploadUrlInput",
  "ThreadIssueKey",
  "IssueLinkedThreadsResult",
  "AttachmentDeleteInput",
  "PersistChatAttachmentsInput",
  "ThreadGroup",
]) {
  roots[name] = describe(contracts[name].ast);
}
function commandShape(type) {
  return contracts.OrchestrationV2Command.ast.types.find((node) =>
    node.propertySignatures?.some((field) => field.name === "type" && field.type.literal === type),
  );
}
for (const [key, type] of Object.entries({
  MessageDispatch: "message.dispatch",
  ...Object.fromEntries(
    [
      "checkpoint.rollback",
      "thread.stop",
      "run.interrupt",
      "subagent.stop",
      "provider.switch",
      "provider-session.detach",
      "thread.model-selection.set",
      "thread.interaction-mode.set",
      "thread.runtime-mode.set",
      "thread.visit",
      "thread.mark-unread",
      "thread.issue.link",
      "thread.issue.unlink",
      "thread.tag.set",
      "thread.group.set",
      "thread.pin",
      "thread.unpin",
      "thread.pin.reorder",
      "thread.active.reorder",
      "thread.settle",
      "thread.auto-settle",
      "thread.unsettle",
      "thread.snooze",
      "thread.unsnooze",
      "thread.auto-settle.set",
      "queued-run.reorder",
      "queued-run.edit",
      "queued-run.cancel",
      "queued-run.start",
      "queue.resume",
    ].map((type) => [type, type]),
  ),
})) {
  const variant = commandShape(type);
  roots[key] = describe(variant);
  if (type === "thread.tag.set")
    nodes[nodes[roots[key]].fields.tag].singleLineTag = true;
  if (key !== "MessageDispatch") addNullableRpcFields(key, variant);
}
roots.OrchestrationV2SearchThreadInput = describe(contracts.OrchestrationV2SearchThreadInput.ast);
const { OrchestrationEffectRequestV2 } = await import(
  path.join(source, "apps/server/src/orchestration-v2/EffectOutbox.ts")
);
roots.OrchestrationEffectRequestV2 = describe(OrchestrationEffectRequestV2.ast);
for (const name of ["OrchestrationGetTurnDiffInput", "OrchestrationGetFullThreadDiffInput"]) {
  roots[name] = describe(contracts[name].ast);
}
roots.CheckpointQueryRun = describe(contracts.OrchestrationV2RunJson.mapFields(({ id, ordinal, status }) => ({ id, ordinal, status })).ast);
roots.CheckpointQueryScope = describe(contracts.OrchestrationV2CheckpointScopeJson.mapFields(({ id, runId, kind, cwd }) => ({
  id, runId, kind, cwd, label: S.NullOr(S.String), repositoryPath: S.NullOr(S.String),
})).ast);
roots.CheckpointQueryPoint = describe(contracts.OrchestrationV2CheckpointJson.mapFields(({ scopeId, runId, ordinalWithinScope, appRunOrdinal, status, ref }) => ({
  scopeId, runId, ordinalWithinScope, appRunOrdinal, status, ref,
})).ast);
for (const name of [
  "ManagedPolicyDocument",
  "ServerSettings",
  "ProviderDriverKind",
]) {
  roots[name] = describe(contracts[name].ast);
}
const recordKeys = {};
for (const [name, field] of Object.entries(contracts.ServerSettings.fields)) {
  for (const ast of [field.ast, ...(field.ast.types ?? [])]) {
    const key = ast.indexSignatures?.[0]?.parameter;
    if (key?.checks?.length) recordKeys[name] = describe(key);
  }
}
for (const name of [
  "AuthAccessStreamEvent",
  "AuthCreatePairingCredentialInput",
  "AuthRevokePairingLinkInput",
  "AuthRevokeClientSessionInput",
  "AuthApproveConnectDeviceInput",
  "AuthRevokeConnectDeviceInput",
]) roots[name] = describe(contracts[name].ast);
roots.GitPullRequestRefInput = describe(contracts.GitPullRequestRefInput.ast);
// The GitLab decoder exposes its private record schema on a structured decode failure.
const { decodeGitLabMergeRequestJson } = await import(
  path.join(source, "packages/source-control-gitlab/src/server/gitLabMergeRequests.ts")
);
const mergeRequestAst = decodeGitLabMergeRequestJson("{}").failure.reasons[0].error.issue.ast;
if (!mergeRequestAst.propertySignatures.some((field) => field.name === "source_branch"))
  throw Error("Expected the GitLab merge request record schema");
roots.GitLabRepository = describe(S.Struct({
  path_with_namespace: contracts.TrimmedNonEmptyString,
  web_url: contracts.TrimmedNonEmptyString,
  http_url_to_repo: contracts.TrimmedNonEmptyString,
  ssh_url_to_repo: contracts.TrimmedNonEmptyString,
}).ast);
roots.GitLabMergeRequest = describe(mergeRequestAst);
// OptionFromNullOr(DateTimeUtcFromString) also accepts an explicit JSON null.
const updatedAt = nodes[nodes[roots.GitLabMergeRequest].fields.updated_at];
updatedAt.members.splice(1, 0, describe(S.Null.ast));
const github = await import(path.join(source, "packages/source-control-github/src/server/sourceControlProvider.graphql.ts"));
roots.GitHubPullRequestNode = describe(github.PullRequestNode.ast);
roots.GitHubPullRequestByNumber = describe(github.PullRequestByNumber.result.ast);
roots.GitPreparePullRequestThreadInput = describe(contracts.GitPreparePullRequestThreadInput.ast);
addNullableRpcFields("GitPreparePullRequestThreadInput", contracts.GitPreparePullRequestThreadInput.ast);
// The GitHub provider keeps RawRepositorySchema private.
roots.GitHubRepository = describe(S.Struct({
  full_name: contracts.TrimmedNonEmptyString,
  html_url: contracts.TrimmedNonEmptyString,
  ssh_url: contracts.TrimmedNonEmptyString,
  default_branch: S.optional(S.NullOr(S.String)),
}).ast);
roots.SourceControlRepositoryLookupInput = describe(contracts.SourceControlRepositoryLookupInput.ast);
addNullableRpcFields("SourceControlRepositoryLookupInput", contracts.SourceControlRepositoryLookupInput.ast);
roots.SourceControlCloneRepositoryInput = describe(contracts.SourceControlCloneRepositoryInput.ast);
addNullableRpcFields("SourceControlCloneRepositoryInput", contracts.SourceControlCloneRepositoryInput.ast);
// The GitHub provider's REST workflow schema is private.
roots.GitHubWorkflowRuns = describe(S.Struct({
  workflow_runs: S.Array(S.Struct({
    id: S.Int,
    pull_requests: S.optional(S.Array(S.Struct({number: S.Int}))),
    name: S.optional(S.NullOr(S.String)),
    html_url: S.optional(S.NullOr(S.String)),
    status: S.optional(S.NullOr(S.String)),
  })),
}).ast);
const nullableString = S.NullOr(S.String);
const stackLayer = S.Struct({
  title: S.optional(S.String), draft: S.optional(S.Boolean), number: S.Int,
  head: S.Struct({ref: S.String, sha: S.optional(S.String)}),
  state: S.optional(nullableString), merged_at: S.optional(nullableString),
});
roots.GitHubStacks = describe(S.Array(S.Struct({
  id: S.optional(S.NullOr(S.Union([S.Int, S.String]))), number: S.Int,
  node_id: S.optional(nullableString), url: S.String, html_url: S.optional(nullableString),
  base: S.Union([S.String, S.Struct({ref: S.String})]), pull_requests: S.Array(stackLayer),
})).ast);
roots.GitHubAsyncMerge = describe(S.Struct({
  status: S.Literals(["pending", "merged", "enqueued", "failed"]),
  details: S.Struct({uuid: S.optional(S.String), message: S.optional(S.String)}),
}).ast);
roots.GitHubViewerLogin = describe(S.Struct({ login: contracts.TrimmedNonEmptyString }).ast);
for (const name of ["ProjectCloneStartInput","ProjectCloneActionInput","ProjectCloneSubscribeInput"]) {
  roots[name] = describe(contracts[name].ast);
  addNullableRpcFields(name, contracts[name].ast);
}
roots.PullRequestInvalidateInput = describe(contracts.PullRequestInvalidateInput.ast);
addNullableRpcFields("PullRequestInvalidateInput", contracts.PullRequestInvalidateInput.ast);
roots.PullRequestSummary = describe(contracts.PullRequestSummary.ast);
roots.PullRequestStack = describe(contracts.PullRequestStack.ast);
roots.PullRequestRef = describe(contracts.PullRequestRef.ast);
addNullableRpcFields("PullRequestRef", contracts.PullRequestRef.ast);
roots.PullRequestLinkedThreadsResult = describe(contracts.PullRequestLinkedThreadsResult.ast);
for (const type of ["thread.pull-request.link", "thread.pull-request.unlink", "thread.pull-request-link.sync", "thread.pull-request.sync"]) {
  const variant = commandShape(type);
  roots[type] = describe(variant);
  addNullableRpcFields(type, variant);
}
roots.PullRequestRoutingIdentityInput = describe(contracts.PullRequestRoutingIdentityInput.ast);
for (const name of ["PullRequestReportStateInput", "PullRequestActionInput", "PullRequestCommentInput", "PullRequestUpdateInput", "PullRequestCommentUpdateInput", "PullRequestSubmitReviewInput", "PullRequestThreadReplyInput", "PullRequestThreadResolutionInput", "PullRequestReactionInput"]) {
  roots[name] = describe(contracts[name].ast);
  addNullableRpcFields(name, contracts[name].ast);
}
const reviewDraft = contracts.PullRequestReviewCommentDraft.ast;
addNullableRpcFields("PullRequestReviewCommentDraft", reviewDraft, describe(reviewDraft));
const graphDocuments = {};
for (const [file, names] of [
  ["pullRequestReads", ["ViewerPermissions", "PullRequestNodeId", "PullRequestSubject", "PullRequestBranchToDelete", "PullRequestSourceBranch", "PullRequestActionState", "PullRequestMergeMessage", "PullRequestCore", "PullRequestCheckContexts", "PullRequestHeads"]],
  ["pullRequestBatches", ["PullRequestSummary"]],
  ["pullRequestMutations", ["DeletePullRequestBranch","UpdatePullRequestBranch", "ClosePullRequest", "ReopenPullRequest", "ConvertPullRequestToDraft", "MarkPullRequestReadyForReview", "RevertPullRequest", "MergePullRequest", "EnablePullRequestAutoMerge", "DisablePullRequestAutoMerge", "DisableStackAutoMerge", "AddComment", "UpdatePullRequest", "UpdateIssueComment", "UpdateReviewComment", "AddReviewThreadReply", "ResolveReviewThread", "UnresolveReviewThread", "AddReaction", "RemoveReaction"]],
  ["stackActions", ["PullRequestBranchAccess"]],
]) {
  const operations = await import(path.join(source, "packages/source-control-github/src/server", file + ".graphql.ts"));
  for (const name of names) {
    roots["GitHub" + name] = describe(operations[name].result.ast);
    graphDocuments[name] = operations[name].document;
  }
}
for (const name of ["queued-message.promote-to-steer", "notification.delivery.accept"]) {
  const command = commandShape(name);
  roots[name] = describe(command);
  addNullableRpcFields(name, command);
}
roots.ExecutionEnvironmentDescriptor = describe(contracts.ExecutionEnvironmentDescriptor.ast);
roots.PeerLinkRemoveInput = describe(contracts.PeerLinkRemoveInput.ast);
for (const name of ["PeerLinkThreadHistoryInput","PeerLinkThreadItemInput","OrchestrationV2ThreadHistoryPage","OrchestrationV2GetTurnItemResult","PeerLinkClientPairingInput", "PeerLinkLinkPairingInput", "PeerLinkClientPairingRequest", "PeerLinkClientPairingCredential", "PeerLinkCreateInput", "AuthMcpRegisteredClient", "AuthMcpApprovalRedirect", "AuthMcpTokenResult"]) roots[name] = describe(contracts[name].ast);
addNullableRpcFields("PeerLinkThreadItemInput",contracts.PeerLinkThreadItemInput.ast);
for (const name of ["PeerLinkThreadInput", "OrchestrationV2ThreadStreamItem"])
  roots[name] = describe(contracts[name].ast);
for (const [dir, toolkit, names] of [
  ["orchestrator", "OrchestratorToolkit", ["t3_thread_read", "t3_thread_list", "t3_thread_send"]],
  ["project", "ProjectToolkit", ["t3_project_read", "t3_project_list"]],
  ["thread", "ThreadToolkit", ["t3_queue"]],
  ["pullRequests", "PullRequestsToolkit", ["pull_request_merge"]],
]) {
  const module = await import(path.join(source, "apps/server/src/mcp/toolkits", dir, "tools.ts"));
  for (const name of names) roots["peer-result:" + name] = describe(module[toolkit].tools[name].successSchema.ast);
}
roots.PeerMcpFailureCode = describe(contracts.OrchestratorMcpFailure.fields.code.ast);
roots.PeerLinkRequestAnswerInput = describe(contracts.PeerLinkRequestAnswerInput.ast);
const retryPreparation = commandShape("prepared-run.retry");
roots["prepared-run.retry"] = describe(retryPreparation);
addNullableRpcFields("prepared-run.retry", retryPreparation);
for (const name of ["PullRequestReviewerCandidatesInput", "PullRequestReviewerRequestInput", "PullRequestLabelChangeInput"]) {
  roots[name] = describe(contracts[name].ast);
  addNullableRpcFields(name, contracts[name].ast);
}
const pullReadQueries = await import(path.join(source, "packages/source-control-github/src/server/pullRequestReads.graphql.ts"));
for (const name of ["ReviewerCandidates", "LabelCandidates", "PullRequestFileStats"]) {
  roots["GitHub" + name] = describe(pullReadQueries[name].result.ast);
  graphDocuments[name] = pullReadQueries[name].document;
}
const viewedInput = contracts.PullRequestSetFilesViewedInput;
roots.PullRequestSetFilesViewedInput = describe(viewedInput.ast);
addNullableRpcFields("PullRequestSetFilesViewedInput", viewedInput.ast);
const viewedFile = viewedInput.fields.files.ast.rest[0];
addNullableRpcFields("ViewedFile", viewedFile, describe(viewedFile));
const viewedMutation = await import(path.join(source, "packages/source-control-github/src/server/pullRequestMutations.graphql.ts"));
for (const operation of [pullReadQueries.PullRequestFilesViewed, viewedMutation.SetFileViewed]) {
  roots["GitHub" + operation.name] = describe(operation.result.ast);
  graphDocuments[operation.name] = operation.document;
}
const commentsInput = contracts.PullRequestThreadCommentsInput;
roots.PullRequestThreadCommentsInput = describe(commentsInput.ast);
addNullableRpcFields("PullRequestThreadCommentsInput", commentsInput.ast);
const { ReviewThreadComments, ReviewThreads, ReviewThreadPages, ReviewDismissals } = await import(path.join(source, "packages/source-control-github/src/server/pullRequestReviews.graphql.ts"));
roots.GitHubReviewThreadComments = describe(ReviewThreadComments.result.ast);
graphDocuments.ReviewThreadComments = ReviewThreadComments.document;
roots.PullRequestPreview = describe(contracts.PullRequestPreview.ast);
roots.GitHubPullRequestPreview = describe(pullReadQueries.PullRequestPreview.result.ast);
graphDocuments.PullRequestPreview = pullReadQueries.PullRequestPreview.document;
roots.GitHubInt = describe(pullReadQueries.PullRequestPreview.variables.fields.number.ast);
roots.PullRequestListStatsInput = describe(contracts.PullRequestListStatsInput.ast);
roots.PullRequestListStatsResult = describe(contracts.PullRequestListStatsResult.ast);
const { PullRequestStats } = await import(path.join(source, "packages/source-control-github/src/server/pullRequestBatches.graphql.ts"));
roots.GitHubPullRequestStats = describe(PullRequestStats.result.ast);
graphDocuments.PullRequestStats = PullRequestStats.document;
roots.PullRequestFilterOptionsInput = describe(contracts.PullRequestFilterOptionsInput.ast);
addNullableRpcFields("PullRequestFilterOptionsInput", contracts.PullRequestFilterOptionsInput.ast);
roots.PullRequestFilterOptions = describe(contracts.PullRequestFilterOptions.ast);
for (const name of ["RepositoryAuthors", "RepositoryLabels", "RepositoryReferences"]) {
  roots["GitHub" + name] = describe(pullReadQueries[name].result.ast);
  graphDocuments[name] = pullReadQueries[name].document;
}
const listingModels = await import(path.join(source, "packages/source-control-github/src/server/pullRequestListings.graphql.ts"));
const listingCodec = await import(path.join(source, "packages/source-control-github/src/server/gitHubPullRequestJson.ts"));
const { PullRequestStackMembership } = await import(path.join(source, "packages/source-control-github/src/server/pullRequestBatches.graphql.ts"));
for (const op of [listingCodec.LenientPullRequestSearch, listingCodec.LenientPullRequestList, PullRequestStackMembership]) {
  roots["GitHub" + op.name] = describe(op.result.ast);
  graphDocuments[op.name] = op.document;
}
roots.GitHubPullRequestRow = describe(listingModels.PullRequestRow.ast);
roots.PullRequestListInput = describe(contracts.PullRequestListInput.ast);
addNullableRpcFields("PullRequestListInput", contracts.PullRequestListInput.ast);
addNullableRpcFields("PullRequestListFilters", contracts.PullRequestListFilters.ast, describe(contracts.PullRequestListFilters.ast));
roots.PullRequestListResult = describe(contracts.PullRequestListResult.ast);
addNullableRpcFields("PullRequestProviderSummary", contracts.PullRequestProviderSummary.ast, describe(contracts.PullRequestProviderSummary.ast));
const { ListPullRequestsResult, ReadPullRequestResult, ReviewLineComment, PullRequestsToolkit } = await import(path.join(source, "apps/server/src/mcp/toolkits/pullRequests/tools.ts"));
roots["peer-result:pull_request_list"] = describe(ListPullRequestsResult.ast);
roots.PullRequestDetail = describe(contracts.PullRequestDetail.ast);
roots.PullRequestChecks = describe(contracts.PullRequestChecks.ast);
roots.GitHubConditionalRuns = describe(S.Struct({
  workflow_runs: S.Array(S.Struct({
    id: S.Int, pull_requests: S.optional(S.Array(S.Struct({ number: S.Int }))),
    ...Object.fromEntries(["name", "html_url", "status", "conclusion", "head_branch"].map(key => [key, S.optional(S.NullOr(S.String))])),
  })),
}).ast);
roots.PullRequestActivity = describe(contracts.PullRequestActivity.ast);
for (const op of [pullReadQueries.PullRequestActivity, pullReadQueries.PullRequestCommitStats, ReviewThreads, ReviewThreadPages, ReviewDismissals]) {
  roots["GitHub" + op.name] = describe(op.result.ast);
  graphDocuments[op.name] = op.document;
}
roots.PullRequestDiffInput = describe(contracts.PullRequestDiffInput.ast);
roots.PullRequestDiffFileContentsInput = describe(contracts.PullRequestDiffFileContentsInput.ast);
addNullableRpcFields("PullRequestDiffFileContentsInput", contracts.PullRequestDiffFileContentsInput.ast);
const diffRevision = S.Struct({sha: S.String});
roots.GitHubDiffRevisions = describe(S.Struct({sha: S.optional(S.String), parents: S.optional(S.Array(diffRevision)), base: S.optional(diffRevision), head: S.optional(diffRevision)}).ast);
roots["peer-result:pull_request_read"] = describe(ReadPullRequestResult.ast);
roots.PullRequestThreadCommentsResult = describe(contracts.PullRequestThreadCommentsResult.ast);
roots["peer-result:pull_request_update"] = describe(PullRequestsToolkit.tools.pull_request_update.successSchema.ast);
roots["peer-result:pull_request_respond"] = describe(PullRequestsToolkit.tools.pull_request_respond.successSchema.ast);
roots.McpReviewLineComment = describe(ReviewLineComment.ast);
roots["peer-result:pull_request_review"] = describe(PullRequestsToolkit.tools.pull_request_review.successSchema.ast);
roots["peer-result:pull_request_create"] = describe(PullRequestsToolkit.tools.pull_request_create.successSchema.ast);
roots["peer-result:list_thread_pull_requests"] = describe(PullRequestsToolkit.tools.list_thread_pull_requests.successSchema.ast);
for (const name of ["link_pull_request", "link_pull_requests", "unlink_pull_request", "unlink_pull_requests"]) {
  roots["peer-result:" + name] = describe(PullRequestsToolkit.tools[name].successSchema.ast);
}
roots["peer-result:t3_project_clone"] = describe(contracts.SourceControlCloneRepositoryResult.ast);
const { ProjectToolkit } = await import(path.join(source, "apps/server/src/mcp/toolkits/project/tools.ts"));
for (const name of ["t3_project_create", "t3_project_update", "t3_project_delete"]) {
  const tool = ProjectToolkit.tools[name];
  roots["mcp-input:" + name] = describe(tool.parametersSchema.ast);
  roots["peer-result:" + name] = describe(tool.successSchema.ast);
}
for (const name of ["thread.delete", "thread.unarchive", "thread.archive", "thread.guest-share.close", "thread.guest-message.dismiss"]) {
  const command = commandShape(name);
  roots[name] = describe(command);
  addNullableRpcFields(name, command);
}
roots.WorkflowRunsAboutInput = describe(contracts.WorkflowRunsAboutInput.ast);
addNullableRpcFields("WorkflowRunsAboutInput", contracts.WorkflowRunsAboutInput.ast);
roots.WorkflowRunsSubscribeInput = describe(contracts.WorkflowRunsSubscribeInput.ast);
roots.IssueListInput = describe(contracts.IssueListInput.ast);
addNullableRpcFields("IssueListInput", contracts.IssueListInput.ast);
roots.IssueListResult = describe(contracts.IssueListResult.ast);
const issueQueries = await import(path.join(source, "packages/source-control-github/src/server/issues.graphql.ts"));
for (const op of [issueQueries.IssueViewer, issueQueries.IssueSearch, issueQueries.IssueSearchWithStatus]) {
  roots["GitHub" + op.name] = describe(op.result.ast);
  graphDocuments[op.name] = op.document;
}
for (const name of ["IssueCommentsPageInput", "IssueScopeRef", "IssueCommentsPage", "IssueCandidates"]) {
  roots[name] = describe(contracts[name].ast);
}
for (const name of ["IssueCommentsPageInput", "IssueScopeRef"]) {
  addNullableRpcFields(name, contracts[name].ast);
}
for (const op of [issueQueries.IssueComments, issueQueries.IssueCandidates]) {
  roots["GitHub" + op.name] = describe(op.result.ast);
  graphDocuments[op.name] = op.document;
}
for (const name of ["IssueCreateInput", "IssueCommentInput", "IssueUpdateInput"]) {
  roots[name] = describe(contracts[name].ast);
  addNullableRpcFields(name, contracts[name].ast);
}
roots.GitHubIssueNodeId = describe(issueQueries.IssueNodeId.result.ast);
graphDocuments.IssueNodeId = issueQueries.IssueNodeId.document;
roots.GitHubCreatedIssue = describe(S.Struct({ number: S.Int, html_url: contracts.TrimmedNonEmptyString }).ast);
roots.GitHubIssueMetadata = describe(S.Struct({
  labels: S.Array(S.Union([S.String, S.Struct({ name: S.String })])),
  assignees: S.Array(S.Struct({ login: S.String })),
}).ast);
for (const name of ["IssueSetStateInput", "IssueReactionInput"]) {
  roots[name] = describe(contracts[name].ast);
  addNullableRpcFields(name, contracts[name].ast);
}
for (const op of [issueQueries.IssueStatuses, issueQueries.SetIssueStatus, issueQueries.IssueCommentScope]) {
  roots["GitHub" + op.name] = describe(op.result.ast);
  graphDocuments[op.name] = op.document;
}
roots.IssueDetailInput = describe(contracts.IssueDetailInput.ast);
addNullableRpcFields("IssueDetailInput", contracts.IssueDetailInput.ast);
roots.IssueDetail = describe(contracts.IssueDetail.ast);
for (const op of [issueQueries.IssueDetail, issueQueries.IssueDetailWithStatus, issueQueries.IssueCollections]) {
  roots["GitHub" + op.name] = describe(op.result.ast);
  graphDocuments[op.name] = op.document;
}
roots.IssueTemplateList = describe(contracts.IssueTemplateList.ast);
roots.GitHubIssueTemplates = describe(issueQueries.IssueTemplates.result.ast);
graphDocuments.IssueTemplates = issueQueries.IssueTemplates.document;
const formNames = S.Union([S.String, S.Array(S.String)]);
const formOption = S.Union([S.String, S.Struct({ label: S.String, required: S.optional(S.Boolean) })]);
const formField = S.Struct({
  type: S.String,
  id: S.optional(S.String),
  attributes: S.optional(S.Struct({
    label: S.optional(S.String), description: S.optional(S.String), value: S.optional(S.String),
    placeholder: S.optional(S.String), render: S.optional(S.String), multiple: S.optional(S.Boolean),
    default: S.optional(S.Union([S.Int, S.Array(S.Int)])), options: S.optional(S.Array(formOption)),
  })),
  validations: S.optional(S.Struct({ required: S.optional(S.Boolean), accept: S.optional(S.String) })),
});
roots.GitHubIssueForm = describe(S.Struct({
  name: contracts.TrimmedNonEmptyString, description: S.String, title: S.optional(S.String),
  labels: S.optional(formNames), assignees: S.optional(formNames), body: S.Array(formField),
}).ast);
roots.GitHubIssueTemplateConfig = describe(S.Struct({ blank_issues_enabled: S.optional(S.Boolean) }).ast);
const { IssuesToolkit } = await import(path.join(source, "apps/server/src/mcp/toolkits/issues/tools.ts"));
for (const [name, tool] of Object.entries(IssuesToolkit.tools)) {
  roots["mcp-input:" + name] = describe(tool.parametersSchema.ast);
  roots["peer-result:" + name] = describe(tool.successSchema.ast);
}
roots.GitHubIssueLinkMetadata = describe(issueQueries.IssueLinkMetadata.result.ast);
graphDocuments.IssueLinkMetadata = issueQueries.IssueLinkMetadata.document;
const { OrchestratorToolkit } = await import(path.join(source, "apps/server/src/mcp/toolkits/orchestrator/tools.ts"));
const waitTool = OrchestratorToolkit.tools.t3_thread_wait;
roots["mcp-input:t3_thread_wait"] = describe(waitTool.parametersSchema.ast);
roots["peer-result:t3_thread_wait"] = describe(waitTool.successSchema.ast);
const launchTool = ProjectToolkit.tools.t3_thread_launch;
roots["mcp-input:t3_thread_launch"] = describe(launchTool.parametersSchema.ast);
roots["peer-result:t3_thread_launch"] = describe(launchTool.successSchema.ast);
const { WorktreeToolkit } = await import(path.join(source, "apps/server/src/mcp/toolkits/worktree/tools.ts"));
const listWorktrees = WorktreeToolkit.tools.t3_worktree_list;
roots["mcp-input:t3_worktree_list"] = describe(listWorktrees.parametersSchema.ast);
roots["peer-result:t3_worktree_list"] = describe(listWorktrees.successSchema.ast);
const { EnvironmentToolkit } = await import(path.join(source, "apps/server/src/mcp/toolkits/environment/tools.ts"));
for (const name of ["t3_environment_read", "t3_environment_preferences_update"]) {
  const tool = EnvironmentToolkit.tools[name];
  roots["mcp-input:"+name] = describe(tool.parametersSchema.ast);
  roots["peer-result:"+name] = describe(tool.successSchema.ast);
}
const { ThemeToolkit } = await import(path.join(source, "apps/server/src/mcp/toolkits/theme/tools.ts"));
for (const name of ["t3_theme_read", "t3_theme_set"]) {
  const tool = ThemeToolkit.tools[name];
  roots["mcp-input:"+name] = describe(tool.parametersSchema.ast);
  roots["peer-result:"+name] = describe(tool.successSchema.ast);
}
roots.EnvironmentThemeFile = describe(contracts.EnvironmentThemeFile.ast);
const { THEME_GUIDE } = await import(path.join(source, "packages/shared/src/themeCss.ts"));
writeFileSync(new URL("../internal/server/mcp_theme_guide.txt", import.meta.url), THEME_GUIDE);
const preferenceNames = ["backgroundActivity", "automaticGitFetchInterval", "providerHealthRefreshInterval", "backgroundActivityProfile", "defaultThreadEnvMode", "newWorktreesStartFromOrigin", "enableProviderUpdateChecks", "sourceControlWritingStyle"];
roots.EnvironmentPreferencesPatch = describe(S.Struct(Object.fromEntries(preferenceNames.map(name => [name, contracts.ServerSettingsPatch.fields[name]]))).ast);
roots.Project = describe(contracts.Project.ast);
roots.ProjectSnapshot = describe(contracts.ProjectSnapshot.ast);
for (const name of ["EnvironmentAuthInvalidError", "EnvironmentScopeRequiredError", "EnvironmentInternalError", "EnvironmentRequestInvalidError"]) {
  roots[name] = describe(S.Struct(contracts[name].fields).ast);
}
for (const name of ["ScheduledTaskListWebhookDeliveriesInput", "ScheduledTaskGetWebhookDeliveryInput"]) {
  roots[name] = describe(S.Struct({
    ...contracts[name].fields,
    acceptAnyOutcome: S.optional(S.NullOr(S.Boolean)),
  }).ast);
}
const deliveryFields = contracts.ScheduledTaskWebhookDelivery.fields;
roots.WebhookDeliveryHeaders = describe(deliveryFields.headers.ast);
roots.WebhookDeliveryMissingFields = describe(deliveryFields.missingFields.ast);
for (const name of ["ScheduledTaskListInput", "ScheduledTaskDeleteInput", "ScheduledTaskRotateWebhookTokenInput", "ScheduledTask"]) {
  roots[name] = describe(contracts[name].ast);
}
const relayConfig = await import(path.join(source, "packages/contracts/src/relay.ts"));
roots.RelayManagedEndpointRuntimeConfig = describe(relayConfig.RelayManagedEndpointRuntimeConfig.ast);
roots.ScheduledTaskSetEnabledInput = describe(contracts.ScheduledTaskSetEnabledInput.ast);
roots.ScheduledTaskUpsertInput = describe(contracts.ScheduledTaskUpsertInput.ast);
addNullableRpcFields("ScheduledTaskUpsertInput", contracts.ScheduledTaskUpsertInput.ast);
roots.ScheduledTaskRunNowInput = describe(contracts.ScheduledTaskRunNowInput.ast);
for (const name of ["schedule_task", "list_scheduled_tasks", "delete_scheduled_task"]) {
  const tool = OrchestratorToolkit.tools[name];
  roots["mcp-input:"+name] = describe(tool.parametersSchema.ast);
  roots["peer-result:"+name] = describe(tool.successSchema.ast);
}
const { ThreadToolkit } = await import(path.join(source, "apps/server/src/mcp/toolkits/thread/tools.ts"));
const groupTool = ThreadToolkit.tools.t3_thread_group;
roots["mcp-input:t3_thread_group"] = describe(groupTool.parametersSchema.ast);
roots["peer-result:t3_thread_group"] = describe(groupTool.successSchema.ast);
const runScheduled = ThreadToolkit.tools.run_scheduled_task_now;
roots["mcp-input:run_scheduled_task_now"] = describe(runScheduled.parametersSchema.ast);
roots["peer-result:run_scheduled_task_now"] = describe(runScheduled.successSchema.ast);
const { AttachmentToolkit } = await import(path.join(source, "apps/server/src/mcp/toolkits/attachment/tools.ts"));
for (const [name, tool] of Object.entries(AttachmentToolkit.tools)) {
  roots["mcp-input:"+name] = describe(tool.parametersSchema.ast);
}
const threadSearch = ThreadToolkit.tools.t3_thread_search;
roots["mcp-input:t3_thread_search"] = describe(threadSearch.parametersSchema.ast);
roots["peer-result:t3_thread_search"] = describe(threadSearch.successSchema.ast);
const forceStop = OrchestratorToolkit.tools.t3_thread_force_stop;
roots["mcp-input:t3_thread_force_stop"] = describe(forceStop.parametersSchema.ast);
roots["peer-result:t3_thread_force_stop"] = describe(forceStop.successSchema.ast);
const interruptTool = OrchestratorToolkit.tools.t3_thread_interrupt;
roots["mcp-input:t3_thread_interrupt"] = describe(interruptTool.parametersSchema.ast);
roots["peer-result:t3_thread_interrupt"] = describe(interruptTool.successSchema.ast);
const metadataUpdate = commandShape("thread.metadata.update");
roots["thread.metadata.update"] = describe(metadataUpdate);
addNullableRpcFields("thread.metadata.update", metadataUpdate);
const handoffTool = WorktreeToolkit.tools.t3_worktree_handoff;
roots["mcp-input:t3_worktree_handoff"] = describe(handoffTool.parametersSchema.ast);
roots["peer-result:t3_worktree_handoff"] = describe(handoffTool.successSchema.ast);
// Preserve the wire fields used to carry a variable's secret reference to older clients.
const envFields = Object.fromEntries(contracts.ProviderInstanceEnvironmentVariable.ast.encoding[0].to.propertySignatures.map(
  ({ name, type }) => [name, name === "value" ? S.optionalKey(S.String) : S.make(type)]
));
const instanceWire = S.Struct({
  ...contracts.ProviderInstanceConfig.fields,
  environment: S.optionalKey(S.Array(S.Struct(envFields))),
});
roots.ProviderInstanceWire = describe(instanceWire.ast);
roots.ProviderInstanceId = describe(contracts.ProviderInstanceId.ast);
roots.ProviderInstanceMutationWire = describe(S.Union(contracts.ProviderInstanceMutation.members.map(member =>
  S.Struct("instance" in member.fields ? {...member.fields, instance: instanceWire} : member.fields)
)).ast);
const { ThreadWorkspaceDestination, WsServerRefreshProvidersRpc } = await import(path.join(source, "packages/contracts/src/rpc.ts"));
const refreshInput = WsServerRefreshProvidersRpc.payloadSchema.ast;
roots.ProviderRefreshInput = describe(refreshInput);
addNullableRpcFields("ProviderRefreshInput", refreshInput);

// Export private response schemas only from the generator's module instance.
async function extractServerSchemas(file, names) {
  const url = pathToFileURL(realpathSync(path.join(source, "apps/server/src", file)));
  url.search = "?contract";
  const hook = registerHooks({
    load(id, context, next) {
      const module = next(id, context);
      return id === url.href
        ? { ...module, source: module.source.toString() + "\nexport { " + names.join(", ") + " };\n" }
        : module;
    },
  });
  try { return await import(url.href); } finally { hook.deregister(); }
}
const {ModelManifestSchema} = await extractServerSchemas("provider/ModelManifest.ts", ["ModelManifestSchema"]);
roots.ProviderModelManifest = describe(ModelManifestSchema.ast);
roots.ServerProvider = describe(contracts.ServerProvider.ast);
const claudeManifest = await import(path.join(source, "apps/server/src/provider/ClaudeModelManifest.ts"));
for (const key of ["ClaudeModelAdapterSchema", "ClaudeProfileAdapterSchema"]) {
  roots[key] = describe(claudeManifest[key].ast);
}
writeFileSync(new URL("../internal/server/model_manifest.json", import.meta.url), readFileSync(path.join(source, "apps/server/src/provider/model-manifest.json")));
const generatorShapes = ["OpenAIModelList", "AnthropicModelPage", "ChatCompletion", "AnthropicMessage"];
const generator = await extractServerSchemas("textGeneration/textGeneratorDrivers.ts",generatorShapes);
for (const key of generatorShapes) roots[key] = describe(generator[key].ast);
roots.TextGeneratorConfig = describe(contracts.TextGeneratorConfig.ast);
roots.ListTextGeneratorModelsInput = describe(contracts.ListTextGeneratorModelsInput.ast);
addNullableRpcFields("ListTextGeneratorModelsInput",contracts.ListTextGeneratorModelsInput.ast);
roots.CheckSecretSourceInput = describe(S.Struct({ source: contracts.SecretReference }).ast);
roots.SecretProvidersPatch = describe(contracts.ServerSettingsPatch.fields.secretProviders.ast);
roots.SecretProviderConfig = describe(contracts.SecretProviderConfig.ast);
roots.PullRequestReviewGuide = describe(contracts.PullRequestReviewGuide.ast);
const readGuide = PullRequestsToolkit.tools.read_pull_request_guide;
roots["mcp-input:read_pull_request_guide"] = describe(readGuide.parametersSchema.ast);
roots["peer-result:read_pull_request_guide"] = describe(readGuide.successSchema.ast);
const promptBuilder = await import(path.join(source, "packages/provider-core/src/server/textGenerationPrompts.ts"));
const {toJsonSchemaObject} = await import(path.join(source, "packages/provider-core/src/server/textGenerationUtils.ts"));
const guideTemplate = promptBuilder.buildReviewGuidePrompt({
  number: 987654321, baseBranch: "{{baseBranch}}", baseCommit: "{{baseCommit}}",
  title: "{{title}}", description: "{{description}}", settledReview: "{{settledReview}}",
});
roots.ReviewGuideOutput = describe(guideTemplate.outputSchema.ast);
const guideOptions = promptBuilder.buildReviewGuidePrompt({
  number: 987654321, baseBranch: "{{baseBranch}}", baseCommit: "{{baseCommit}}",
  title: "{{title}}", description: "{{description}}", settledReview: "{{settledReview}}",
  stack: [{number:987654321,title:"first",state:"open"},{number:2,title:"second",state:"open",headSha:null}],
  instructions: "{{instructions}}",
}).prompt.slice(guideTemplate.prompt.length);
const [stack, preferences] = guideOptions.split("\nThe maintainer's preferences for guides:");
writeFileSync(new URL("../internal/server/review_guide_prompt.json",import.meta.url),JSON.stringify({
  prompt: guideTemplate.prompt.replace("#987654321", "#{{number}}"),
  stack: stack.replace(/1\. #987654321.*\n2\. #2[^\n]*/, "{{layers}}").trimEnd(),
  preferences: "\nThe maintainer's preferences for guides:" + preferences,
  schema:toJsonSchemaObject(guideTemplate.outputSchema)
},null,2)+"\n");
const writeGuides = PullRequestsToolkit.tools.write_pull_request_guides;
roots["mcp-input:write_pull_request_guides"] = describe(writeGuides.parametersSchema.ast);
roots["peer-result:write_pull_request_guides"] = describe(writeGuides.successSchema.ast);
const { V2GetAccountRateLimitsResponse } = await import(
  path.join(source, "packages/effect-codex-app-server/src/schema.ts")
);
roots.CodexRateLimitsResponse = describe(V2GetAccountRateLimitsResponse.ast);
const redemption = contracts.ProviderConsumeResetCreditInput.ast;
roots.ProviderConsumeResetCreditInput = describe(redemption);
for (const member of redemption.types) addNullableRpcFields("ProviderConsumeResetCreditInput", member, describe(member));
const hubShapes = ["AuthFiles", "ApiResponse"];
const hubSchemas = await extractServerSchemas("usage/cliproxyApi.ts", hubShapes);
for (const name of hubShapes) roots["Cliproxy"+name] = describe(hubSchemas[name].ast);
const gitWriterTemplates = {};
const commitFields = {branch:"{{branch}}", stagedSummary:"{{summary}}", stagedPatch:"{{patch}}"};
for (const [name, template] of Object.entries({
  GitCommitText: promptBuilder.buildCommitMessagePrompt(commitFields),
  GitBranchCommitText: promptBuilder.buildCommitMessagePrompt({...commitFields,includeBranch:true}),
  GitPullText: promptBuilder.buildPrContentPrompt({baseBranch:"{{base}}",headBranch:"{{branch}}",commitSummary:"{{commits}}",diffSummary:"{{summary}}",diffPatch:"{{patch}}"}),
})) {
  roots[name] = describe(template.outputSchema.ast);
  gitWriterTemplates[name] = {prompt:template.prompt,schema:toJsonSchemaObject(template.outputSchema)};
}
writeFileSync(new URL("../internal/server/git_writer_prompts.json",import.meta.url),JSON.stringify(gitWriterTemplates,null,2)+"\n");
roots.GitRunStackedActionInput = describe(contracts.GitRunStackedActionInput.ast);
addNullableRpcFields("GitRunStackedActionInput", contracts.GitRunStackedActionInput.ast);
roots.SourceControlPublishRepositoryInput = describe(contracts.SourceControlPublishRepositoryInput.ast);
addNullableRpcFields("SourceControlPublishRepositoryInput", contracts.SourceControlPublishRepositoryInput.ast);
for (const name of ["ProviderSetupInput", "ProviderAuthStartInput", "ProviderAuthCompleteInput", "ProviderAuthCancelInput", "ProviderAuthRespondInput", "ProviderInstallCancelInput", "LaunchEditorInput", "AgentSessionScanInput", "AgentSessionImportInput"]) {
  roots[name] = describe(contracts[name].ast);
  addNullableRpcFields(name, contracts[name].ast);
}
for (const name of ["PreviewOpenInput", "PreviewCloseInput", "PreviewListInput", "PreviewAdjustInput", "PreviewResizeInput", "PreviewReportStatusInput", "ClientActivityReportInput"]) {
  roots[name] = describe(contracts[name].ast);
  addNullableRpcFields(name, contracts[name].ast);
}
const discoveryInput = S.Struct({ configuredUrls: S.optional(contracts.ConfiguredLocalServerUrls) });
roots.PreviewDiscoveryInput = describe(discoveryInput.ast);
addNullableRpcFields("PreviewDiscoveryInput", discoveryInput.ast);
writeFileSync(
  new URL("../internal/server/editor_catalog.json", import.meta.url),
  JSON.stringify(contracts.EDITORS.map(({id,label,commands,baseArgs,launchStyle}) =>
    ({id,label,commands,baseArgs,launchStyle})), null, 2) + "\n",
);
const { PreviewToolkit } = await import(path.join(source, "apps/server/src/mcp/toolkits/preview/tools.ts"));
const { PreviewControlsToolkit } = await import(path.join(source, "apps/server/src/mcp/toolkits/previewControls/tools.ts"));
for (const name of ["preview_status", "preview_open", "preview_navigate", "preview_act", "preview_wait_for", "preview_snapshot", "t3_preview_list", "t3_preview_close"]) {
  const tool = PreviewToolkit.tools[name] ?? PreviewControlsToolkit.tools[name];
  roots["mcp-input:" + name] = describe(tool.parametersSchema.ast);
}
for(const [action, schema] of Object.entries(contracts.PreviewAutomationActInputs))
  roots["preview-action:" + action] = describe(schema.ast);
for (const name of ["orchestrator_capabilities", "delegate_task", "task_status", "task_cancel"]) {
  const tool = OrchestratorToolkit.tools[name];
  roots["mcp-input:"+name] = describe(tool.parametersSchema.ast);
  roots["peer-result:"+name] = describe(tool.successSchema.ast);
}

for (const name of ["ci_logs", "ci_rerun"]) {
  const tool = PullRequestsToolkit.tools[name];
  roots["mcp-input:"+name] = describe(tool.parametersSchema.ast);
  roots["peer-result:"+name] = describe(tool.successSchema.ast);
}

for (const name of ["watch_pull_request", "unwatch_pull_request"]) {
  const tool = PullRequestsToolkit.tools[name];
  roots["mcp-input:"+name] = describe(tool.parametersSchema.ast);
  roots["peer-result:"+name] = describe(tool.successSchema.ast);
}

roots.OrchestrationV2ForceStopThreadInput = describe(contracts.OrchestrationV2ForceStopThreadInput.ast);
addNullableRpcFields("OrchestrationV2ForceStopThreadInput", contracts.OrchestrationV2ForceStopThreadInput.ast);

for (const name of ["t3_thread_transfer", "t3_thread_configure","t3_pending_request"]) {
  const tool = ThreadToolkit.tools[name];
  roots["mcp-input:" + name] = describe(tool.parametersSchema.ast);
  roots["peer-result:" + name] = describe(tool.successSchema.ast);
}

const createThreads = OrchestratorToolkit.tools.create_threads;
roots["mcp-input:create_threads"] = describe(createThreads.parametersSchema.ast);
roots["peer-result:create_threads"] = describe(createThreads.successSchema.ast);

const updateThread = OrchestratorToolkit.tools.t3_thread_update;
roots["mcp-input:t3_thread_update"] = describe(updateThread.parametersSchema.ast);
roots["peer-result:t3_thread_update"] = describe(updateThread.successSchema.ast);
const titleTemplates = {};
for (const phase of ["initial", "regenerate"]) {
  for (const custom of [false, true]) {
    const template = promptBuilder.buildThreadTitlePrompt({
      message: "{{message}}", projectTitle: "{{project}}",
      previousTitle: phase === "regenerate" ? "{{previous}}" : undefined,
      instructions: custom ? "{{instructions}}" : undefined,
    });
    titleTemplates[phase + (custom ? "Custom" : "")] = template.prompt;
    titleTemplates.schema = toJsonSchemaObject(template.outputSchema);
    roots.ThreadTitleOutput ??= describe(template.outputSchema.ast);
  }
}
writeFileSync(new URL("../internal/server/thread_title_prompts.json", import.meta.url), JSON.stringify(titleTemplates, null, 2) + "\n");

const organizeThread = ThreadToolkit.tools.t3_thread_organize;
roots["mcp-input:t3_thread_organize"] = describe(organizeThread.parametersSchema.ast);
roots["peer-result:t3_thread_organize"] = describe(organizeThread.successSchema.ast);

const submitOutput = ThreadToolkit.tools.t3_submit_output;
roots["mcp-input:t3_submit_output"] = describe(submitOutput.parametersSchema.ast);

roots.ServerProviderUpdateInput = describe(contracts.ServerProviderUpdateInput.ast);
addNullableRpcFields("ServerProviderUpdateInput", contracts.ServerProviderUpdateInput.ast);

roots.ThreadsMoveWorkspaceInput = describe(
  S.Struct({ threadId: contracts.ThreadId, target: ThreadWorkspaceDestination }).ast,
);

for (const name of ["McpGatewayServerInput", "McpGatewaySignInCompleteInput"]) roots[name] = describe(contracts[name].ast);
roots.AgentToolsListInput = describe(contracts.AgentToolsListInput.ast);
roots["thread.tool-overrides.set"] = describe(commandShape("thread.tool-overrides.set"));

function mcpDescriptor(name, toolkit, readOnly = false) {
  const tool = toolkit.tools[name];
  roots["mcp-input:"+name] = describe(tool.parametersSchema.ast);
  roots["peer-result:"+name] = describe(tool.successSchema.ast);
  const schema = (source) => {
    const { schema, definitions } = S.toJsonSchemaDocument(source);
    return { ...schema, ...(Object.keys(definitions).length ? { $defs: definitions } : {}) };
  };
  return { name, description: tool.description, inputSchema: schema(tool.parametersSchema), outputSchema: schema(tool.successSchema),
    annotations: { readOnlyHint: readOnly, destructiveHint: !readOnly, idempotentHint: false, openWorldHint: true } };
}
const transferTools = [mcpDescriptor("t3_thread_import", ProjectToolkit), mcpDescriptor("t3_thread_handoff", OrchestratorToolkit)];
writeFileSync(new URL("../internal/server/mcp_transfer_tools.json", import.meta.url),JSON.stringify(transferTools,null,2)+"\n");
roots["peer-result:t3_attachment_prepare_upload"] = describe(AttachmentToolkit.tools.t3_attachment_prepare_upload.successSchema.ast);
roots.HandoffStartInput=describe(S.Struct({threadId:contracts.ThreadId,environmentId:contracts.EnvironmentId,projectId:S.optional(contracts.ProjectId),turnItemId:S.optional(contracts.TurnItemId)}).ast);
roots.HandoffThreadInput=describe(S.Struct({threadId:contracts.ThreadId}).ast);
roots.HandoffCancelInput=describe(S.Struct({threadId:contracts.ThreadId,turnItemId:S.optional(contracts.TurnItemId)}).ast);
const managementTools = [mcpDescriptor("t3_mcp_servers_read", EnvironmentToolkit, true), mcpDescriptor("t3_mcp_server_update", EnvironmentToolkit)];
writeFileSync(new URL("../internal/server/mcp_server_management_tools.json", import.meta.url), JSON.stringify(managementTools,null,2)+"\n");


const output = `{"graphDocuments":${JSON.stringify(graphDocuments)},"roots":${JSON.stringify(roots)},"nodes":[\n${nodes.map((n) => JSON.stringify(n)).join(",\n")}\n]}\n`;
writeFileSync(
  new URL("../internal/server/storage_contracts.json", import.meta.url),
  output,
);

const { listManageableSettings } = await import(
  path.join(source, "apps/server/src/policy/managedSettings.ts")
);
const policySettings = listManageableSettings().map(
  ([name, value]) =>
    name +
    " = " +
    (value === undefined ? "(no default)" : JSON.stringify(value)),
);
writeFileSync(
  new URL("../internal/server/policy_settings.txt", import.meta.url),
  policySettings.join("\n") + "\n",
);

const { knownDriverLabels, makeManagedProviders } = await import(
  path.join(source, "apps/server/src/policy/managedProviders.ts")
);
const ceilingFields = makeManagedProviders({}, "auto", "linux").providers.lockedInstanceFields;
const drivers = Object.fromEntries(
  knownDriverLabels().map(({ driver, label }) => {
    const pins = ["binaryPath", "launchArgs"].filter(
      (field) =>
        makeManagedProviders(
          { instances: { [driver]: { locked: true, [field]: "example" } } },
          undefined,
          "linux",
        )._tag === "Valid",
    );
    return [driver, { label, pins, ceilingFields: ceilingFields[driver] }];
  }),
);
const secrets = {};
const providerFields = {
  codex: contracts.CodexSettings,
  claudeAgent: contracts.ClaudeSettings,
  antigravity: contracts.AntigravitySettings,
};
for (const pkg of [
  "cursor",
  "kiro",
  "muse",
  "opencode",
  "pi",
  "acp-registry",
]) {
  const defs = await import(
    path.join(source, "packages/provider-" + pkg + "/src/client.ts")
  );
  const definition = Object.values(defs).find(
    (v) => v?.driverKind && v?.settingsSchema,
  );
  providerFields[definition.driverKind] = definition.settingsSchema;
}
secrets.providers = Object.fromEntries(
  Object.entries(providerFields).map(([id, schema]) => [
    id,
    contracts.secretSettingsFields(schema),
  ]),
);
const { SOURCE_CONTROL_HOST_SECRET_FIELDS } = await import(
  path.join(source, "apps/server/src/sourceControl/sourceControlHostSecrets.ts")
);
secrets.hosts = Object.fromEntries(SOURCE_CONTROL_HOST_SECRET_FIELDS);
for (const [name, schema] of Object.entries({
  cloudSpeechCredentials: "CloudSpeechCredentials",
  easDeviceHosts: "EasDeviceHostConfig",
  simlockDeviceHosts: "SimlockDeviceHostConfig",
  usageLimitSources: "UsageLimitSourceConfig",
  textGenerators: "TextGeneratorConfig",
})) {
  secrets[name] = contracts.secretSettingsFields(contracts[schema]);
}
writeFileSync(
  new URL("../internal/server/policy_contract.json", import.meta.url),
  JSON.stringify(
    {
      drivers,
      recordKeys,
      secrets,
      defaults: S.encodeSync(contracts.ServerSettings)(
        contracts.DEFAULT_SERVER_SETTINGS,
      ),
    },
    null,
    2,
  ) + "\n",
);
const { windowsAdmx, windowsAdml } = await import(
  path.join(source, "apps/server/src/policy/policyTemplates.ts")
);
for (const [name, xml] of [
  ["t3code.admx", windowsAdmx()],
  ["t3code.adml", windowsAdml()],
]) {
  writeFileSync(
    new URL("../internal/server/policy_templates/" + name, import.meta.url),
    xml,
  );
}
