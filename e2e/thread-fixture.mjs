export const at = "2027-01-10T00:00:00.000Z",
  model = { model: "example", instanceId: "codex" };
export function thread(
  db,
  id,
  fork = null,
  sideChat = false,
  membership = null,
) {
  const t = {
    id,
    title: "\u8bb0\u5f55 " + id,
    createdBy: "system",
    creationSource: "server",
    projectId: "p",
    providerInstanceId: "codex",
    modelSelection: model,
    runtimeMode: "auto",
    interactionMode: "default",
    branch: null,
    worktreePath: null,
    activeProviderThreadId: null,
    historyOrigin: "v1_import",
    lineage: {
      rootThreadId: fork ? "a" : id,
      parentThreadId: fork?.threadId ?? null,
      relationshipToParent: fork ? "fork" : null,
      ...(sideChat && { sideChat }),
    },
    forkedFrom: fork,
    createdAt: at,
    updatedAt: at,
    archivedAt: null,
    settledAt: null,
    settledOverride: null,
    deletedAt: null,
    lastVisitedAt: null,
  };
  db.prepare(
    `INSERT INTO orchestration_v2_projection_threads(thread_id,project_id,title,default_provider,provider_instance_id,runtime_mode,
 interaction_mode,created_at,updated_at,payload_json,fork_run_ids_json) VALUES(?,'p',?,'codex','codex','auto','default',?,?,?,?)`,
  ).run(
    id,
    t.title,
    at,
    at,
    JSON.stringify(t),
    membership && JSON.stringify(membership),
  );
}
export function runRow(
  db,
  threadId,
  id,
  ordinal,
  status,
  startedAt,
  completedAt,
) {
  const run = {
    id,
    threadId,
    ordinal,
    providerInstanceId: "codex",
    modelSelection: model,
    providerThreadId: null,
    userMessageId: "msg" + id,
    rootNodeId: null,
    activeAttemptId: null,
    requestedAt: at,
    startedAt,
    completedAt,
    checkpointId: null,
    contextHandoffId: null,
    status,
  };
  db.prepare(
    `INSERT INTO orchestration_v2_projection_runs(run_id,thread_id,ordinal,provider,provider_instance_id,status,requested_at,completed_at,payload_json)
 VALUES(?,?,?,'codex','codex',?,?,?,?)`,
  ).run(id, threadId, ordinal, status, at, completedAt, JSON.stringify(run));
}
export function item(
  db,
  threadId,
  id,
  ordinal,
  type,
  fields = {},
  runId = null,
  nodeId = null,
) {
  const payload = {
    id,
    threadId,
    runId,
    nodeId,
    ordinal,
    providerThreadId: null,
    providerTurnId: null,
    nativeItemRef: null,
    parentItemId: null,
    status: "completed",
    title: null,
    startedAt: null,
    completedAt: at,
    updatedAt: at,
    type,
    ...fields,
  };
  db.prepare(
    `INSERT INTO orchestration_v2_projection_turn_items(turn_item_id,thread_id,run_id,node_id,ordinal,type,status,updated_at,payload_json)
 VALUES(?,?,?,?,?,?,'completed',?,?)`,
  ).run(
    id,
    threadId,
    runId,
    nodeId,
    ordinal,
    type,
    at,
    JSON.stringify(payload),
  );
}

export function forkThread(db, source, target, side, runId = "fork-point") {
  const point = { type: "run", threadId: source, runId };
  thread(db, target, point, side);
  const transfer = {
    id: "transfer-" + target,
    type: "fork",
    sourceThreadId: source,
    targetThreadId: target,
    sourcePoint: point,
    basePoint: null,
    sourceProviderInstanceId: "codex",
    targetProviderInstanceId: "codex",
    targetRunId: null,
    status: "consumed",
    resolution: null,
    createdBy: "system",
    error: null,
    createdAt: at,
    updatedAt: at,
    consumedAt: at,
  };
  db.prepare(
    `INSERT INTO orchestration_v2_projection_context_transfers
    (context_transfer_id,source_thread_id,target_thread_id,type,status,updated_at,payload_json)
    VALUES(?,?,?,'fork','consumed',?,?)`,
  ).run(transfer.id, source, target, at, JSON.stringify(transfer));
}
