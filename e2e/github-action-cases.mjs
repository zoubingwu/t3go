// Drive the public action RPC while the fixture records the actual GitHub requests.
import assert from "node:assert/strict";
import { until } from "./server-fixture.mjs";

export function actionFixture() {
  let state;
  const writes = new Set([
    "ClosePullRequest",
    "ReopenPullRequest",
    "ConvertPullRequestToDraft",
    "MarkPullRequestReadyForReview",
    "UpdatePullRequestBranch",
    "RevertPullRequest",
    "DisablePullRequestAutoMerge",
    "DisableStackAutoMerge",
    "EnablePullRequestAutoMerge",
    "MergePullRequest",
  ]);
  const sha = "abcdeffedcba".repeat(3) + "abcd";
  const mergedAt = "2026-04-25T12:00:00Z";
  function respond(res, json, url, headers) {
    if (state?.stack && url.startsWith("/repos/Org/Repo/")) {
      let body;
      if (url.includes("/stacks?")) {
        state.reads = (state.reads ?? 0) + 1;
        if (state.etag && !state.usedEtag) {
          state.usedEtag = true;
          res.setHeader("etag", state.etag);
          if (headers["if-none-match"] === state.etag) {
            res.writeHead(304);
            res.end();
            return true;
          }
        }
        body =
          state.noStack || (state.changed && state.reads > 1)
            ? []
            : [
                {
                  number: 50,
                  base: "main",
                  url: "https://github.com/Org/Repo",
                  pull_requests: state.layers,
                },
              ];
        if (state.raw !== undefined) body = state.raw;
      } else if (url.includes("/stacks/")) {
        body = {
          number: 50,
          base: "main",
          url: "https://github.com/Org/Repo",
          pull_requests: state.layers,
          ...state.detail,
        };
      } else if (url.includes("/merge-async")) {
        body = url.includes("/merge-async/") ? state.poll : state.mergeReply;
        body ??= { status: "merged", details: {} };
      } else return false;
      res.writeHead(state.http ?? 200, { "Content-Type": "application/json" });
      res.end(
        state.broken === (url.includes("/stacks?") ? "read" : "merge") ? "{" : JSON.stringify(body),
      );
      return true;
    }
    if (!state || !json) return false;
    const op = json.operationName;
    let data;
    if (op === "ViewerPermissions") {
      data = {
        repository: {
          viewerPermission: state.permission,
          mergeCommitAllowed: false,
          rebaseMergeAllowed: true,
          squashMergeAllowed: true,
          autoMergeAllowed: state.auto,
          pullRequest: {
            viewerDidAuthor: false,
            viewerCanUpdate: state.update,
            headRepository:
              state.headPermission === undefined
                ? null
                : { viewerPermission: state.headPermission },
          },
        },
      };
    } else if (op === "PullRequestBranchToDelete") {
      data = {
        repository: {
          pullRequest: {
            state: state.prState ?? "MERGED",
            headRefName: state.head ?? "branch",
            baseRefName: "main",
            headRefOid: sha,
            headRepository: state.noSource ? null : { id: "source-repo" },
          },
        },
      };
    } else if (op === "PullRequestSourceBranch") {
      data = {
        node: state.noRepo
          ? null
          : {
              __typename: "Repository",
              defaultBranchRef: state.noDefault ? null : { name: state.default ?? "main" },
              ref: state.gone ? null : { target: { oid: state.moved ? "other" : sha } },
            },
      };
    } else if (op === "DeletePullRequestBranch") {
      data = { updateRefs: { clientMutationId: null } };
    } else if (op === "PullRequestActionState") {
      data = {
        repository: {
          pullRequest: {
            id: "action-node",
            headRefOid: sha,
            isMergeQueueEnabled: state.queue,
            mergeStateStatus: state.status,
            baseRef: state.behind === undefined ? null : { compare: { behindBy: state.behind } },
          },
        },
      };
    } else if (op === "PullRequestMergeMessage") {
      data = {
        repository: {
          pullRequest: {
            headRefOid: sha,
            isMergeQueueEnabled: state.queue,
            viewerMergeBodyText: state.text,
          },
        },
      };
    } else if (op === "PullRequestSummary") {
      const merged = state.confirmed === true;
      data = {};
      for (const [key, number] of Object.entries(json.variables)) {
        if (!key.endsWith("_number")) continue;
        data[key.replace("number", "repository")] = {
          pullRequest: state.missing ? null : {
            number,
            title: "Ship",
            url: "https://github.com/org/repo/pull/" + number,
            state: merged ? "MERGED" : "OPEN",
            isDraft: false,
            mergeable: "UNKNOWN",
            reviewDecision: null,
            additions: 1,
            deletions: 0,
            changedFiles: 1,
            updatedAt: mergedAt,
            mergedAt: merged ? mergedAt : null,
            closedAt: merged ? mergedAt : null,
            headRefName: "work",
            baseRefName: "main",
            author: null,
            latestReviews: { nodes: [] },
            commits: { nodes: [] },
            stack: null,
            stackEntry: null,
            ...state.summaryFields,
          },
        };
      }
    } else if (writes.has(op)) {
      const key = op[0].toLowerCase() + op.slice(1);
      const merged = op === "MergePullRequest";
      data = {
        [key]:
          op === "RevertPullRequest"
            ? { revertPullRequest: null }
            : {
                pullRequest: {
                  number: 710,
                  title: "Ship",
                  url: "https://github.com/org/repo/pull/710",
                  headRefName: "work",
                  baseRefName: "main",
                  state: merged ? "MERGED" : "OPEN",
                  isDraft: false,
                  updatedAt: mergedAt,
                  mergedAt: merged ? mergedAt : null,
                  closedAt: merged ? mergedAt : null,
                  headRefOid: sha,
                  author: {
                    login: "dev",
                    avatarUrl: "https://avatars.example/dev",
                    name: "Dev",
                    __typename: "User",
                  },
                  autoMergeRequest:
                    op === "EnablePullRequestAutoMerge" ? { mergeMethod: "SQUASH" } : null,
                },
              },
      };
      if (state.invalid) data = {};
    } else return false;
    if (state.error === op) {
      res.writeHead(200, {
        "Content-Type": "application/graphql-response+json",
      });
      res.end(
        JSON.stringify({
          errors: [{ message: state.errorMessage ?? "fixture refusal", type: "FORBIDDEN" }],
        }),
      );
      return true;
    }
    res.setHeader("Content-Type", "application/json");
    res.end(JSON.stringify({ data }));
    return true;
  }
  async function run(capture, c, seen, setCore, cancelOperation, switchDuring, setToken, settings) {
    const doAction = async (label, action, fields = {}, overrides = {}) => {
      state = {
        permission: "WRITE",
        update: true,
        auto: true,
        status: "BLOCKED",
        queue: false,
        ...overrides,
      };
      const res = await capture(
        label,
        { number: 710, action, replyWithSummary: true, ...fields },
        "runAction",
      );
      if (res.value?.observedAt !== undefined) {
        assert.ok(Math.abs(res.value.observedAt - Date.now()) < 15000);
        res.value.observedAt = "<observed>";
      }
      return res;
    };
    try {
      for (const action of [
        "ready",
        "draft",
        "close",
        "reopen",
        "disable-auto-merge",
        "revert",
        "merge",
        "enable-auto-merge",
      ]) {
        await doAction("action " + action, action);
        await doAction(
          "action denied " + action,
          action,
          {},
          { permission: "READ", update: false },
        );
      }
      for (const method of ["squash", "rebase", "fast-forward"])
        await doAction("merge " + method, "merge", { mergeMethod: method });
      for (const status of ["CLEAN", "HAS_HOOKS", "UNSTABLE", "DIRTY"])
        await doAction("auto when " + status, "enable-auto-merge", {}, { status });
      await doAction("queue requires auto", "merge", {}, { status: "CLEAN", queue: true });
      for (const confirmed of [true, false]) {
        const response = await doAction(
          "queued merge confirmed " + confirmed,
          "merge",
          {},
          { queue: true, confirmed },
        );
        assert.equal(response.value.state, "open");
      }
      const refusedRead = await doAction(
        "queued merge confirmation unavailable",
        "merge",
        {},
        { queue: true, error: "PullRequestSummary" },
      );
      assert.equal(refusedRead.value.state, "open");
      await doAction("action bad schema", "magic-action");
      await doAction("action invalid stack head", "merge", {
        stackNumber: 1,
        expectedStackHeads: [{}],
      });
      await doAction("action unknown project", "merge", {
        projectId: "absent",
      });
      await doAction("action different repository", "merge", {
        repository: "other/else",
      });
      await doAction("auto disabled", "enable-auto-merge", {}, { auto: false });
      await doAction(
        "installation merge",
        "merge",
        { replyWithSummary: false },
        { permission: null },
      );
      await doAction("discard unreadable action summary", "ready", {}, { invalid: true });
      await doAction("update method on merge", "merge", {
        updateMethod: "merge",
      });
      await doAction("stack missing revisions", "merge", { stackNumber: 1 });
      const stackLayers = [709, 710, 711].map((number) => ({
        number,
        head: { ref: "layer-" + number, sha: "revision-" + number },
      }));
      const pinned = stackLayers
        .slice(0, 2)
        .map(({ number, head }) => ({ number, headSha: head.sha }));
      const stack = (label, action, state, input) =>
        doAction(
          "stack " + label,
          action,
          { stackNumber: 50, expectedStackHeads: pinned, ...input },
          { stack: true, layers: stackLayers, ...state },
        );
      await stack("direct", "merge");
      await stack("squash", "merge", {}, { mergeMethod: "squash" });
      await stack("arm", "enable-auto-merge");
      await stack("disarm", "disable-auto-merge", {}, { expectedStackHeads: undefined });
      await stack("immediate", "enable-auto-merge", {
        error: "EnablePullRequestAutoMerge",
        errorMessage: "already mergeable",
      });
      await stack("moved on fallback", "enable-auto-merge", {
        changed: true,
        error: "EnablePullRequestAutoMerge",
        errorMessage: "already mergeable",
      });
      await stack("denied", "merge", { permission: "READ" });
      await stack("wrong strategy", "merge", {}, { mergeMethod: "fast-forward" });
      await stack("gone", "merge", { noStack: true });
      await stack("different", "merge", {}, { stackNumber: 51 });
      await stack(
        "stale",
        "merge",
        {},
        { expectedStackHeads: [pinned[1], { ...pinned[0], headSha: "old" }] },
      );
      await stack("duplicate", "merge", {}, { expectedStackHeads: [pinned[0], pinned[0]] });
      await stack("missing target", "merge", { layers: [stackLayers[0]] });
      for (const [label, change] of Object.entries({
        draft: { draft: true },
        closed: { state: "CLOSED" },
        missingHead: { head: { ref: "layer" } },
      }))
        await stack(label, "merge", { layers: [{ ...stackLayers[0], ...change }, stackLayers[1]] });
      await stack(
        "merged base",
        "merge",
        { layers: [{ ...stackLayers[0], merged_at: "2026-11-01" }, stackLayers[1]] },
        { expectedStackHeads: [pinned[1]] },
      );
      await stack("closed target", "merge", {
        layers: [stackLayers[0], { ...stackLayers[1], state: "closed" }],
      });
      for (const [label, mergeReply] of Object.entries({
        enqueued: { status: "enqueued", details: {} },
        failed: { status: "failed", details: { message: "conflict" } },
        pending: { status: "pending", details: {} },
        malformed: { status: "other", details: {} },
        poll: { status: "pending", details: { uuid: "a/b ?" } },
      }))
        await stack(label, "merge", { mergeReply, poll: { status: "enqueued", details: {} } });
      await stack("raw malformed", "merge", { raw: [{ number: "bad" }] });
      await stack("raw object", "merge", { raw: {} });
      await stack("broken list JSON", "merge", { broken: "read" });
      await stack("broken merge JSON", "merge", { broken: "merge" });
      await stack("missing details", "merge", { mergeReply: { status: "merged" } });
      await stack("unknown layers after target", "merge", {
        layers: [...stackLayers.slice(0, 2), { ...stackLayers[2], draft: true }],
      });
      await stack(
        "pin with reversed order",
        "merge",
        {},
        { expectedStackHeads: [...pinned].reverse() },
      );
      await stack("arm refused", "enable-auto-merge", { error: "EnablePullRequestAutoMerge" });
      await stack("arm changed", "enable-auto-merge", { noStack: true });
      await stack("disable refused", "disable-auto-merge", { error: "DisableStackAutoMerge" });
      await stack("retry after failure", "merge");
      const pending = { status: "pending", details: { uuid: "cancel" } };
      if (process.env.T3GO_SLOW_STACK_MERGE) {
        const started = Date.now();
        const result = await stack("poll deadline", "merge", {
          mergeReply: pending,
          poll: pending,
        });
        assert.match(result.cause[0].error.detail, /still running on GitHub/);
        assert.ok(Date.now() - started >= 300000);
      }
      state = {
        stack: true,
        layers: stackLayers,
        permission: "WRITE",
        auto: true,
        update: true,
        mergeReply: pending,
        poll: pending,
      };
      await cancelOperation(
        "/repos/Org/Repo/pulls/710/merge-async/cancel",
        "runAction",
        { number: 710, action: "merge", stackNumber: 50, expectedStackHeads: pinned },
        "stack cancel during poll",
      );
      await stack("HTTP fail", "merge", { http: 503 });

      await doAction("expected head changed", "merge", {
        expectedHeadSha: "1234567",
      });
      for (const [label, overrides] of [
        ["verified fork", { permission: "READ", headPermission: "WRITE" }],
        ["installation", { headPermission: null }],
        ["no source permission", {}],
        ["read source", { headPermission: "READ" }],
        ["open", { headPermission: "WRITE", prState: "OPEN" }],
        ["same as base", { headPermission: "WRITE", head: "main" }],
        ["default", { headPermission: "WRITE", default: "branch" }],
        ["unknown default", { headPermission: "WRITE", noDefault: true }],
        ["missing source", { headPermission: "WRITE", noSource: true }],
        ["missing repo", { headPermission: "WRITE", noRepo: true }],
        ["already gone", { headPermission: "WRITE", gone: true }],
        ["head moved", { headPermission: "WRITE", moved: true }],
        ["atomic update refused", { headPermission: "WRITE", error: "DeletePullRequestBranch" }],
      ])
        await doAction("branch deletion " + label, "delete-branch", {}, overrides);
      await doAction("permission before cancellation", "merge");
      await cancelOperation("PullRequestActionState", "runAction", {
        number: 710,
        action: "merge",
      });
      await setToken("personal");
      await switchDuring(
        "PullRequestActionState",
        () =>
          doAction("merge keeps verified account", "merge", {
            host: "github.com",
            expectedAccountId: "1",
          }),
        "moved",
      );
      await setToken("");
      const stream = c.stream("pullRequests.subscribeRefreshes", {});
      await until(() => stream.list.length, "initial action revision");
      const revision = stream.list[0];
      for (const [i, [action, fields, overrides]] of [
        ["close", {}, {}],
        ["merge", {}, { permission: "READ" }],
        ["merge", {}, { error: "PullRequestActionState" }],
        ["merge", {}, { error: "MergePullRequest" }],
      ].entries()) {
        await doAction("action refresh " + i, action, fields, overrides);
        await until(() => stream.list.length >= i + 2, "action refresh");
      }
      seen.actionRefreshes = stream.list.map((v) => v - revision);
      assert.deepEqual(seen.actionRefreshes, [0, 2, 4, 6, 8]);
      stream.stop();
      setCore("open");
      for (const [key, fields, overrides] of [
        ["merge", {}, { behind: 3 }],
        ["rebase", { updateMethod: "rebase" }, { behind: 2 }],
        ["current", { updateMethod: "rebase" }, { behind: 0 }],
        ["null compare", {}, {}],
        ["pinned", { expectedHeadSha: "ABCDEF1" }, { behind: 1 }],
      ]) {
        assert.equal(
          (await doAction("branch update " + key, "update-branch", fields, overrides))._tag,
          "Success",
        );
      }
      setCore("badCore");
      await doAction("update access fallback", "update-branch");
      setCore("");
      await doAction("closed PR branch update", "update-branch");
      await doAction("pin expanded for write", "merge", {
        expectedHeadSha: "ABCDEF1",
      });
      await doAction("wrong pinned account", "merge", {
        host: "github.com",
        expectedAccountId: "no",
      });
      await doAction("project override rewrite", "merge", {}, { text: "Generated by Codex" });
      await settings({
        projectSettingsOverrides: {
          local: { removeAgentCreditsOnMerge: true },
        },
      });
      await doAction("project enables rewrite", "merge", {}, { text: "Generated by Codex" });
      await settings({ projectSettingsOverrides: {} });
      await settings({ removeAgentCreditsOnMerge: true });
      for (const [key, text] of Object.entries({
        unchanged: "Generated by a person",
        credits:
          "Human\r\n\r\nCo-authored-by: Ada <noreply@github.com>\r\nCo-authored-by: Copilot <noreply@github.com>\r\n- 🤖 Generated with [Claude Code](https://claude.ai/code).\r\n",
        code: "```md\nGenerated by Codex\n```\n    Generated by Cursor\nGenerated by OpenCode!",
        empty: "Co-authored-by: Agent <codex@openai.com>",
      }))
        await doAction("merge credits " + key, "merge", { mergeMethod: "squash" }, { text });
      await doAction("rebase skips rewrite", "merge", {
        mergeMethod: "rebase",
      });
      await doAction(
        "queued message untouched",
        "enable-auto-merge",
        {},
        { queue: true, text: "Generated by Codex" },
      );
      await settings({ removeAgentCreditsOnMerge: false });
    } finally {
      state = undefined;
    }
  }
  return {
    respond,
    run,
    setState(value) {
      state = value;
    },
  };
}
