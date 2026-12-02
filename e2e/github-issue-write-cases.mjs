// Record each outbound write so a matching RPC exit cannot hide a missing or duplicate mutation.
import assert from "node:assert/strict";
import { firstFrame } from "./server-fixture.mjs";

export function issueWriteResponse(req, res, json, calls) {
  if (json?.operationName === "IssueNodeId") {
    const v = json.variables;
    calls.push([json.operationName, v]);
    res.setHeader("content-type", "application/graphql-response+json");
    res.end(
      JSON.stringify({
        data: {
          repository: {
            issue:
              v.number === 404 ? null : { id: "I" + v.number, state: "OPEN", stateReason: null },
          },
        },
      }),
    );
    return true;
  }
  if (!req.url.startsWith("/repos/Org/Repo/issues")) return false;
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
    body = { number: 42, html_url: "https://github.com/Org/Repo/issues/42" };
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
