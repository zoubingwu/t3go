import { seedActive, set } from "./queue-fixture.mjs";
import { at, item, thread } from "./thread-fixture.mjs";

export function childTask(db, threadId, runId, id, child, status, remote, origin = "app_owned") {
  const done = status === "completed";
  const t = {
    id,
    threadId,
    runId,
    parentNodeId: "parent-node",
    origin,
    createdBy: "agent",
    driver: "codex",
    providerInstanceId: "codex",
    providerThreadId: null,
    childThreadId: child,
    nativeTaskRef: null,
    prompt: "task",
    title: null,
    model: null,
    status,
    result: done ? "previous result" : null,
    startedAt: at,
    completedAt: done ? at : null,
    updatedAt: at,
    ...(remote
      ? {
          remoteChild: {
            environmentId: "linked-env",
            threadId: id + "-remote",
            label: "Worker",
            stopCount: 3,
            stoppedThere: true,
          },
        }
      : {}),
  };
  db.prepare(
    "INSERT INTO orchestration_v2_projection_subagents(subagent_id,thread_id,run_id,parent_node_id,provider,driver,provider_instance_id,child_thread_id,origin,status,started_at,completed_at,updated_at,payload_json) VALUES(?,?,?,'parent-node','codex','codex','codex',?,?,?,?,?,?,?)",
  ).run(id, threadId, runId, child, origin, status, at, t.completedAt, at, JSON.stringify(t));
}
export function nativeTree(db, parent, runId, orphan) {
  const child = parent + "-child",
    grand = parent + "-grand";
  seedActive(db, child, "running");
  thread(db, grand);
  let ordinal = 3000000;
  const node = (threadId, id, runId, kind) => {
    const v = {
      id,
      threadId,
      runId,
      parentNodeId: null,
      rootNodeId: id,
      kind,
      status: "running",
      countsForRun: true,
      providerThreadId: null,
      providerTurnId: null,
      nativeItemRef: null,
      runtimeRequestId: null,
      checkpointScopeId: null,
      startedAt: at,
      completedAt: null,
    };
    db.prepare(
      "INSERT INTO orchestration_v2_projection_nodes(node_id,thread_id,run_id,root_node_id,kind,status,started_at,payload_json) VALUES(?,?,?,?,?,'running',?,?)",
    ).run(id, threadId, runId, id, kind, at, JSON.stringify(v));
  };
  const liveItem = (threadId, id, type, fields, runId, nodeId) => {
    item(
      db,
      threadId,
      id,
      ++ordinal,
      type,
      { ...fields, status: "running", completedAt: null },
      runId,
      nodeId,
    );
    db.prepare(
      "UPDATE orchestration_v2_projection_turn_items SET status='running' WHERE turn_item_id=?",
    ).run(id);
  };
  const agent = (t, id, run, child, card) => {
    childTask(db, t, run, id, child, "running", false, "provider_native");
    node(t, id, run, "subagent");
    if (card)
      liveItem(
        t,
        id + "-card",
        "subagent",
        {
          subagentId: id,
          origin: "provider_native",
          driver: "codex",
          providerInstanceId: "codex",
          childThreadId: child,
          prompt: "task",
          result: null,
        },
        run,
        id,
      );
  };
  const root = (t, id, run) => {
    node(t, id, run, "root_turn");
    liveItem(t, id + "-reason", "reasoning", { text: "planning", streaming: true }, run, id);
    const turn = {
      id: id + "-turn",
      providerThreadId: "pt-" + t,
      nodeId: id,
      runAttemptId: run ? run + "-attempt" : null,
      nativeTurnRef: null,
      ordinal: ordinal++,
      status: "running",
      startedAt: at,
      completedAt: null,
    };
    db.prepare(
      "INSERT INTO orchestration_v2_projection_provider_turns(provider_turn_id,thread_id,provider_thread_id,node_id,run_attempt_id,ordinal,status,started_at,payload_json) VALUES(?,?,?,?,?,?,'running',?,?)",
    ).run(
      turn.id,
      t,
      turn.providerThreadId,
      id,
      turn.runAttemptId,
      turn.ordinal,
      at,
      JSON.stringify(turn),
    );
  };
  agent(parent, parent + "-agent", runId, child, !orphan);
  root(child, child + "-root", null);
  const userRun = "active-" + child,
    userRoot = child + "-user-root",
    userTurn = userRoot + "-turn",
    attemptId = userRun + "-attempt",
    provider = "pt-" + child;
  root(child, userRoot, userRun);
  set(db, "runs", "run_id", userRun, { rootNodeId: userRoot, activeAttemptId: attemptId });
  db.prepare("UPDATE orchestration_v2_projection_runs SET provider_thread_id=? WHERE run_id=?").run(
    provider,
    userRun,
  );
  const attempt = {
    id: attemptId,
    runId: userRun,
    attemptOrdinal: 1,
    rootNodeId: userRoot,
    providerInstanceId: "codex",
    providerThreadId: provider,
    providerTurnId: userTurn,
    reason: "initial",
    status: "running",
    startedAt: at,
    completedAt: null,
  };
  db.prepare(
    "INSERT INTO orchestration_v2_projection_run_attempts(attempt_id,thread_id,run_id,attempt_ordinal,root_node_id,provider,provider_instance_id,provider_thread_id,provider_turn_id,status,payload_json) VALUES(?,?,?,1,?,'codex','codex',?,?,'running',?)",
  ).run(attemptId, child, userRun, userRoot, provider, userTurn, JSON.stringify(attempt));
  agent(child, child + "-nested", null, grand, true);
  // A task with no card still owns its runless child. Shared and cyclic links must terminate.
  agent(child, child + "-second", null, grand, false);
  agent(grand, grand + "-cycle", null, child, false);
  agent(grand, grand + "-missing", null, parent + "-missing-thread", false);
  root(grand, grand + "-root", null);
}

export function nativeState(db, name) {
  const select = (table, id) =>
    db
      .prepare(
        "SELECT " +
          id +
          " AS id,thread_id,status, json_extract(payload_json,'$.streaming') AS streaming FROM orchestration_v2_projection_" +
          table +
          " WHERE thread_id IN (?, ?, ?) ORDER BY " +
          id,
      )
      .all(name, name + "-child", name + "-grand");
  return {
    runs: select("runs", "run_id"),
    tasks: select("subagents", "subagent_id"),
    nodes: select("nodes", "node_id"),
    items: select("turn_items", "turn_item_id"),
    turns: select("provider_turns", "provider_turn_id"),
  };
}
