// Record each outbound write so a matching RPC exit cannot hide a missing or duplicate mutation.
import assert from "node:assert/strict";
import { firstFrame } from "./server-fixture.mjs";

export function issueWriteResponse(req, res, json, calls) {
  const op = json?.operationName,
    v = json?.variables;
  let data;
  const issue = {
    id: "I" + v?.number,
    state: v?.number === 25 ? "CLOSED" : "OPEN",
    stateReason: v?.number === 25 ? "COMPLETED" : null,
  };
  if (op === "IssueNodeId") data = { repository: { issue: v.number === 404 ? null : issue } };
  if (op === "IssueCommentScope")
    data = {
      repository: { issue: v.number === 404 ? null : issue },
      node:
        v.commentId === "not-comment"
          ? { __typename: "Issue" }
          : {
              __typename: "IssueComment",
              issue: { id: v.commentId === "outside" ? "outside" : issue.id },
            },
    };
  if (op === "IssueStatuses") {
    const statuses = [
      {
        id: "s1",
        name: "In progress",
        category: { key: "started", state: "OPEN", stateReason: null },
      },
      {
        id: "s2",
        name: "Duplicate status",
        category: { key: "duplicate", state: "CLOSED", stateReason: "DUPLICATE" },
      },
    ];
    data = {
      repository: {
        issue: null,
        planningStatuses: { nodes: v.number === 21 ? [null, ...statuses] : [] },
      },
    };
  }
  if (op === "SetIssueStatus") data = { setIssueStatus: { clientMutationId: null } };
  if (
    ["AddReaction", "RemoveReaction"].includes(op) &&
    (v.subjectId.startsWith("I") || v.subjectId === "comment-ok")
  )
    data = { [op[0].toLowerCase() + op.slice(1)]: { reaction: { content: v.content } } };
  if (data) {
    calls.push([op, v]);
    res.setHeader("content-type", "application/graphql-response+json");
    res.end(
      JSON.stringify(
        op === "IssueStatuses" && v.number === 24
          ? { errors: [{ message: "planningStatus unavailable" }] }
          : { data },
      ),
    );
    return true;
  }
  const repository = req.url.match(/^(?:\/api\/v3)?\/repos\/((?:Org|Fork)\/Repo)\/issues(?:\/|$)/)?.[1];
  if (!repository) return false;
  calls.push([req.method, req.url, json]);
  res.setHeader("content-type", "application/json");
  let body;
  if (json.body === "denied") {
    res.statusCode = 403;
    body = { message: "Access refused" };
  } else if (json.title === "malformed") body = { number: "12" };
  else if (json.title === "not-json") {
    res.end("{");
    return true;
  } else if (req.method === "POST")
    body = { number: 42, html_url: "https://github.com/" + repository + "/issues/42" };
  else
    body = {
      labels: (json.labels ?? [])
        .filter((x) => x !== "unapplied")
        .map((name, i) => (i % 2 ? name : { name: name.toUpperCase() })),
      assignees: (json.assignees ?? []).map((login) => ({ login: login.toLowerCase() })),
    };
  res.end(JSON.stringify(body));
  return true;
}

export async function issueWriteCases(auth, calls, seen) {
  const base = { projectId: "local", tracker: "github", scope: "Org/Repo" };
  const states = {
    planned: ["21", "In progress"],
    duplicate: ["21", "Duplicate status"],
    unknownPreview: ["21", "Open"],
    defaultClose: ["22", "Completed"],
    reopen: ["25", "Open"],
    alreadyClosed: ["25", "Completed"],
    changeReason: ["25", "Not planned"],
    fallback: ["24", "Not planned"],
    unknown: ["22", "Not a state"],
    enterprise: ["21", "Open", "enterprise"],
    invalid: ["03", "Open"],
  };
  for (const [label, [key, state, projectId]] of Object.entries(states)) {
    calls.length = 0;
    const result = await firstFrame(auth, "issues.setState", {
      ...base,
      projectId: projectId ?? "local",
      key,
      state,
    });
    if (label === "planned") {
      assert.equal(result._tag, "Success", JSON.stringify(result));
      assert.equal(calls.at(-1)[0], "SetIssueStatus");
    }
    seen["state " + label] = [result, [...calls]];
  }
  for (const [label, extra] of Object.entries({
    add: {},
    remove: { reacted: false },
    comment: { subjectId: "comment-ok" },
    outside: { subjectId: "outside" },
    otherType: { subjectId: "not-comment" },
    missing: { key: "404" },
    missingOwner: { key: "404", subjectId: "comment-ok" },
    foreign: { scope: "Other/Repo" },
    invalidKey: { key: "01", subjectId: "comment-ok" },
  })) {
    calls.length = 0;
    const result = await firstFrame(auth, "issues.react", {
      ...base,
      key: "13",
      reacted: true,
      content: "thumbs-up",
      ...extra,
    });
    if (label === "comment") assert.equal(calls.at(-1)[0], "AddReaction");
    seen["react " + label] = [result, [...calls]];
  }
  const inputs = {
    create: { title: "New issue", body: "", labels: ["bug"], assignees: ["octo"] },
    comment: { key: "13", body: " write this " },
    update: { key: "13", labels: ["one", "two", "one"], assignees: ["OCTO"] },
  };
  for (const [method, defaultInput] of Object.entries(inputs)) {
    const cases = {
      ok: {},
      foreign: { scope: "Other/Repo" },
      unknown: { projectId: "other" },
      denied: { body: "denied" },
    };
    if (method === "create")
      Object.assign(cases, {
        malformed: { title: "malformed" },
        badJson: { title: "not-json" },
        missing: { labels: undefined },
      });
    else
      Object.assign(cases, {
        missing: { key: "404" },
        nonIssue: { key: "0" },
        blank: { body: " " },
      });
    if (method === "update")
      Object.assign(cases, {
        nothing: { assignees: undefined, labels: undefined },
        ignored: { labels: ["unapplied"] },
        noMetadata: { title: "not-json" },
        clear: { assignees: [], labels: [] },
        words: { title: "renamed", body: "updated", assignees: undefined, labels: undefined },
      });
    for (const [label, extra] of Object.entries(cases)) {
      calls.length = 0;
      const result = await firstFrame(auth, "issues." + method, {
        ...base,
        ...defaultInput,
        ...extra,
      });
      if (label === "ok") {
        assert.equal(result._tag, "Success", JSON.stringify(result));
        assert.equal(calls.length, method === "create" ? 1 : 2);
      }
      if (label === "foreign") assert.equal(calls.length, 0);
      seen[method + " " + label] = [result, [...calls]];
    }
  }
}
