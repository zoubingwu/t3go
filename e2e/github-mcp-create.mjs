import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync, readFileSync } from "node:fs";
import { mkdir, rename, unlink, writeFile } from "node:fs/promises";
import { firstFrame, until } from "./server-fixture.mjs";

async function declineLegacyPush(credential, args) {
  const headers = {
    ...credential.http_headers,
    "content-type": "application/json",
    accept: "application/json, text/event-stream",
  };
  const post = (msg) =>
    fetch(credential.url, {
      method: "POST",
      headers,
      signal: AbortSignal.timeout(10000),
      body: JSON.stringify({ jsonrpc: "2.0", ...msg }),
    });
  const init = await post({
    method: "initialize",
    id: 1,
    params: {
      protocolVersion: "2025-06-18",
      clientInfo: { name: "fixture", version: "1" },
      capabilities: { elicitation: { form: {} } },
    },
  });
  headers["mcp-session-id"] = init.headers.get("mcp-session-id");
  headers["mcp-protocol-version"] = "2025-06-18";
  await init.json();
  try {
    await (await post({ method: "notifications/initialized" })).text();
    const stream = await post({
      method: "tools/call",
      id: 2,
      params: { name: "pull_request_create", arguments: args },
    });
    assert.match(stream.headers.get("content-type"), /text\/event-stream/);
    const frames = stream.body.pipeThrough(new TextDecoderStream()).getReader();
    let buffered = "";
    async function next() {
      while (!buffered.includes("\n\n")) {
        const { value, done } = await frames.read();
        assert.equal(done, false, "MCP stream closed before a response");
        buffered += value;
      }
      const end = buffered.indexOf("\n\n");
      const data = buffered.slice(0, end);
      buffered = buffered.slice(end + 2);
      return JSON.parse(data.slice("data:".length));
    }
    const question = await next();
    assert.equal(question.method, "elicitation/create");
    assert.equal(question.params.mode, undefined);
    assert.deepEqual(question.params.requestedSchema, {
      type: "object",
      properties: {},
    });
    assert.match(question.params.message, /hook file .*pre-push/);
    const ack = await post({ id: question.id, result: { action: "decline" } });
    assert.equal(ack.status, 202);
    assert.equal(await ack.text(), "");
    const reply = await next();
    assert.equal(reply.id, 2);
    return reply.result;
  } finally {
    await (await fetch(credential.url, { method: "DELETE", headers })).text();
  }
}

export function mcpCreateFixture() {
  let active = false;
  const opened = new Map();
  function respond(req, res, body) {
    if (!active) return false;
    const op = body?.operationName;
    let result;
    if (op === "PullRequestsByHead") {
      const nodes = opened.has(body.variables._0_head)
        ? [opened.get(body.variables._0_head)]
        : [];
      result = { data: { _0_repository: { pullRequests: { nodes } } } };
    } else if (/^\/repos\/org\/repo$/i.test(req.url)) {
      result = { default_branch: "main", full_name: "Org/Repo" };
    } else if (
      /^\/repos\/org\/repo\/pulls$/i.test(req.url) &&
      req.method === "POST"
    ) {
      const number = 811 + opened.size;
      const [owner, branch] = body.head.includes(":")
        ? body.head.split(":")
        : [null, body.head];
      if (branch !== "main")
        opened.set(branch, {
          number,
          title: body.title,
          url: "https://github.com/Org/Repo/pull/" + number,
          baseRefName: body.base,
          headRefName: branch,
          headRefOid: "abcdef12".repeat(5),
          state: "OPEN",
          isDraft: body.draft === true,
          mergedAt: null,
          closedAt: null,
          updatedAt: "2026-01-01T00:00:00Z",
          isCrossRepository: owner !== null,
          headRepository: owner
            ? { name: "Repo", nameWithOwner: owner + "/Repo" }
            : null,
          headRepositoryOwner: owner
            ? { __typename: "User", login: owner }
            : null,
        });
      result = { number };
    } else return false;
    res.writeHead(200, {
      "content-type": op
        ? "application/graphql-response+json"
        : "application/json",
    });
    res.end(JSON.stringify(result));
    return true;
  }
  async function run({
    request,
    credential,
    actions,
    db,
    root,
    base,
    env,
    seen,
    session,
    calls,
    gate,
  }) {
    const cwd = root + "/publish",
      remote = root + "/publish.git",
      marker = root + "/published-hook";
    await mkdir(cwd);
    const git = (...args) =>
      execFileSync("git", ["-C", cwd, ...args], {
        env: { ...process.env, ...env, GIT_ALLOW_PROTOCOL: "file" },
        encoding: "utf8",
        stdio: ["ignore", "pipe", "pipe"],
      }).trim();
    git("init", "-q", "--template=", "--initial-branch=main");
    git("config", "user.name", "Fixture");
    git("config", "user.email", "fixture@example.invalid");
    git("commit", "--allow-empty", "-qm", "base");
    git("init", "-q", "--template=", "--bare", "--initial-branch=main", remote);
    git("remote", "add", "origin", "https://github.com/Org/Repo.git");
    git("remote", "set-url", "--push", "origin", remote);
    git("push", "-qu", "origin", "main");
    git("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main");
    const query = db.prepare(
      "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id='agent'",
    );
    const save = db.prepare(
      "UPDATE orchestration_v2_projection_threads SET payload_json=? WHERE thread_id='agent'",
    );
    const original = query.get().payload_json;
    save.run(
      JSON.stringify({
        ...JSON.parse(original),
        worktreePath: cwd,
        runtimeMode: "approval-required",
      }),
    );
    const read = async (label, args, options) => {
      const start = calls.length;
      const value = await request("pull_request_create", args, options);
      const writes = calls
        .slice(start)
        .filter(([op]) => /^\/repos\/org\/repo\/pulls$/i.test(op))
        .map((c) => c[2]);
      seen["mcp create " + label] = { value, writes };
      return value;
    };
    const makeBranch = (name) => {
      git("switch", "-qc", name, "main");
      git("commit", "--allow-empty", "-qm", "feature");
    };
    const args = { title: "  Created here  ", body: " body \n", base: "main" };
    active = true;
    try {
      await read("missing fields", {});
      await read("invalid fields", {
        title: " ",
        body: null,
        draft: 1,
        private: "yes",
      });
      await read("unsupported private", { ...args, private: true });
      await read("host has not indexed PR", args);
      git("checkout", "--detach", "-q", "HEAD");
      await read("detached", args);
      makeBranch("fixture-one");
      const created = await read("create draft", { ...args, draft: true });
      assert.equal(
        created.structuredContent?.created,
        true,
        JSON.stringify(created),
      );
      assert.equal(git("rev-parse", "@{upstream}"), git("rev-parse", "HEAD"));
      assert.equal(
        (await read("reuse", args)).structuredContent.created,
        false,
      );
      const linked = JSON.parse(query.get().payload_json).pullRequests.filter(
        (v) => v.number === created.structuredContent.number,
      );
      assert.equal(linked.length, 1);
      assert.equal(linked[0].source, "created");
      makeBranch("fork-topic");
      const fork = root + "/fork.git";
      git("init", "-q", "--template=", "--bare", fork);
      git("remote", "add", "fork", "https://github.com/Contributor/Repo.git");
      git("remote", "set-url", "--push", "fork", fork);
      git("config", "branch.fork-topic.pushRemote", "fork");
      git("branch", "release", "main");
      git(
        "config",
        "branch.fork-topic.t3-merge-base-ref",
        "refs/heads/release",
      );
      const forked = await read("fork and configured base", {
        title: "Forked",
        body: "",
      });
      assert.equal(
        forked.structuredContent?.created,
        true,
        JSON.stringify(forked),
      );
      assert.equal(
        git("rev-parse", "fork/fork-topic"),
        git("rev-parse", "HEAD"),
      );
      const submitted = seen["mcp create fork and configured base"].writes[0];
      assert.equal(submitted.base, "release");
      assert.match(submitted.head, /^contributor:fork-topic$/i);
      assert.equal(
        (await read("reuse fork", args)).structuredContent.created,
        false,
      );
      actions.setState({
        auto: true,
        permission: "WRITE",
        update: true,
        confirmed: false,
        queue: false,
        status: "BLOCKED",
      });
      const at = calls.length;
      const converted = await read("convert existing PR to draft", {
        ...args,
        draft: true,
      });
      assert.equal(
        converted.structuredContent?.created,
        false,
        JSON.stringify(converted),
      );
      assert.equal(
        calls.slice(at).filter(([op]) => op === "ConvertPullRequestToDraft")
          .length,
        1,
      );
      makeBranch("draft-refused");
      await read("open ready", args);
      actions.setState({
        auto: true,
        permission: "READ",
        update: false,
        confirmed: false,
        queue: false,
        status: "BLOCKED",
      });
      const refused = await read("existing PR draft denied", {
        ...args,
        draft: true,
      });
      assert.equal(refused.isError, true, JSON.stringify(refused));
      makeBranch("reject-push");
      const reject = remote + "/hooks/pre-receive";
      await mkdir(remote + "/hooks", { recursive: true });
      await writeFile(reject, "#!/bin/sh\nexit 1\n", { mode: 0o755 });
      const denied = await request("pull_request_create", args);
      assert.equal(denied.isError, true);
      seen["mcp create remote rejection"] = denied.content[0].text.replaceAll(
        remote,
        "<remote>",
      );
      await unlink(reject);
      const dir = cwd + "/.git/hooks";
      await mkdir(dir, { recursive: true });
      await writeFile(
        dir + "/pre-push",
        "#!/bin/sh\necho approved >> '" + marker + "'\n",
        { mode: 0o755 },
      );
      makeBranch("skip-hook");
      assert.match(
        (await read("client without forms", args)).structuredContent.note,
        /hooks were not run/,
      );
      assert.equal(existsSync(marker), false);
      makeBranch("needs-consent");
      seen["mcp create legacy decline"] = await declineLegacyPush(
        credential,
        args,
      );
      assert.equal(existsSync(marker), false);
      const form = { capabilities: { elicitation: { form: {} } } };
      const ask = async () => {
        const r = await request("pull_request_create", args, form);
        assert.equal(r.resultType, "input_required", JSON.stringify(r));
        const q = r.inputRequests["push-hooks"].params;
        assert.match(
          q.message,
          /hook file .git\/hooks\/pre-push \(contents [a-f0-9]{8}\)\?/,
        );
        assert.match(r.requestState, /^[a-f0-9]{64} 1 request=[0-9a-f-]{36}$/);
        return r;
      };
      const reply = (r, action) => ({
        ...form,
        requestState: r.requestState,
        inputResponses: { "push-hooks": { action } },
      });
      await read("accept without user", args, reply(await ask(), "accept"));
      await read("decline", args, reply(await ask(), "decline"));
      assert.equal(existsSync(marker), false);
      const approve = async (question, attempt) => {
        const message = question.inputRequests["push-hooks"].params.message;
        await writeFile(gate + "-ask-hook", JSON.stringify(message));
        const pending = await until(
          () =>
            db
              .prepare(
                "SELECT runtime_request_id FROM orchestration_v2_projection_runtime_requests WHERE thread_id='agent' AND status='pending'",
              )
              .get()?.runtime_request_id,
          "hook approval in T3",
        );
        const { payload_json } = db
          .prepare(
            "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id='agent' AND type='approval_request' AND json_extract(payload_json,'$.requestId')=?",
          )
          .get(pending);
        const card = JSON.parse(payload_json);
        assert.equal(card.prompt, message);
        seen["mcp create approval card"] = [
          card.requestKind,
          card.pushHooks,
          card.options,
          card.nativeItemRef,
        ];
        const answered = await firstFrame(
          session,
          "orchestration.dispatchCommand",
          {
            type: "runtime-request.respond",
            commandId: "approve-push-" + attempt,
            requestId: pending,
            threadId: "agent",
            decision: "accept",
          },
        );
        assert.equal(answered._tag, "Success", JSON.stringify(answered));
        await until(
          () => existsSync(gate + "-hook-answer"),
          "Codex received user's approval",
        );
        await unlink(gate + "-hook-answer");
      };
      const originalQuestion = await ask();
      await approve(originalQuestion, 1);
      await writeFile(
        dir + "/pre-push",
        "#!/bin/sh\n# edited while approval was pending\necho approved >> '" +
          marker +
          "'\n",
      );
      const asked = await request(
        "pull_request_create",
        args,
        reply(originalQuestion, "accept"),
      );
      assert.equal(asked.resultType, "input_required");
      assert.match(asked.requestState, /^[a-f0-9]{64} 2 request=/);
      assert.notEqual(
        asked.requestState.split(" ")[0],
        originalQuestion.requestState.split(" ")[0],
      );
      assert.equal(existsSync(marker), false);
      await approve(asked, 2);
      const accepted = await read(
        "human approved",
        args,
        reply(asked, "accept"),
      );
      assert.equal(
        accepted.structuredContent?.created,
        true,
        JSON.stringify(accepted),
      );
      assert.equal(readFileSync(marker, "utf8"), "approved\n");
      makeBranch("unavailable-hook-directory");
      const unavailable = await ask();
      await approve(unavailable, 3);
      const hookDir = base + "/userdata/push-hooks";
      await rename(hookDir, hookDir + "-saved");
      try {
        await writeFile(hookDir, "occupied");
        const failed = await read(
          "cannot prepare approved hooks",
          args,
          reply(unavailable, "accept"),
        );
        assert.equal(failed.isError, true);
        assert.match(
          failed.content[0].text,
          /Could not prepare the approved push hooks/,
        );
        assert.equal(readFileSync(marker, "utf8"), "approved\n");
      } finally {
        await unlink(hookDir);
        await rename(hookDir + "-saved", hookDir);
      }
    } finally {
      active = false;
      actions.setState(undefined);
      save.run(original);
    }
  }
  return { respond, run };
}
