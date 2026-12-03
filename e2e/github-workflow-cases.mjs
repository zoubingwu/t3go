import assert from "node:assert/strict";

const sha = "abcdef1234567890abcdef1234567890abcdef12";
const number = 291;
const branch = "feature/\u4e00 #two";
const row = (id, numbers) => ({
  id,
  ...(numbers ? { pull_requests: numbers.map((number) => ({ number })) } : {}),
});

export function workflowFixture() {
  let state;
  function core(repo) {
    if (!state) return;
    state.round++;
    state.reads = {
      head: Promise.withResolvers(),
      runs: Promise.withResolvers(),
    };
    Object.assign(repo.pullRequest, {
      state: "OPEN",
      headRefName: branch,
      headRefOid: sha,
      isCrossRepository: state.fork !== false,
      headRepositoryOwner: { __typename: "User", login: "Owner" },
      ...(state.round > 1 ? state.changed : {}),
      ...state.initial,
    });
    if (state.badCore) delete repo.viewerPermission;
  }
  function respond(req, res, json) {
    if (!state) return false;
    const send = (value, code = 200) => {
      res.writeHead(code, { "content-type": "application/json" });
      res.end(JSON.stringify(value));
      return true;
    };
    const balance = (resource, amount) => {
      res.setHeader("x-ratelimit-remaining", String(amount));
      res.setHeader("x-ratelimit-resource", resource);
      res.setHeader("x-ratelimit-limit", "100");
      res.setHeader(
        "x-ratelimit-reset",
        String(Math.ceil(Date.now() / 1000) + 60),
      );
    };
    // Synchronize the two mock reads so an immediate refusal cannot race the other request's arrival.
    const replyRead = (kind, value, code = 200) => {
      const reads = state.reads;
      if (!reads || state.unsynchronized) return send(value, code);
      reads[kind].resolve();
      reads[kind === "head" ? "runs" : "head"].promise.then(() => {
        if (!res.destroyed) send(value, code);
      });
      return true;
    };
    if (json?.operationName === "ViewerPermissions") {
      if (state.graphBalance !== undefined)
        balance("graphql", state.graphBalance);
      return send({
        data: {
          repository: {
            mergeCommitAllowed: true,
            squashMergeAllowed: true,
            rebaseMergeAllowed: true,
            autoMergeAllowed: true,
            viewerPermission: state.access ?? "WRITE",
            pullRequest: {
              viewerCanUpdate: true,
              viewerDidAuthor: false,
              headRepository: null,
            },
          },
        },
      });
    }
    if (json?.operationName === "PullRequestHeads") {
      const page = json.variables.after;
      const head = {
        number,
        headRefOid: sha,
        isCrossRepository: state.fork !== false,
        headRepositoryOwner: { __typename: "User", login: "owner" },
      };
      const heads = state.heads ?? [{}];
      const nodes =
        page || !state.nextHead
          ? heads.map((x) => ({ ...head, ...x }))
          : [{ ...head, number: 2, headRefOid: "other" }];
      return replyRead("head", {
        data: {
          repository: {
            pullRequests: {
              nodes,
              pageInfo: {
                hasNextPage: !!state.nextHead && (!page || !!state.repeatHead),
                endCursor: state.nextHead || null,
              },
            },
          },
        },
      });
    }
    const u = new URL(req.url, "http://fixture");
    if (u.pathname.endsWith("/actions/runs") && u.searchParams.has("status")) {
      const page = Number(u.searchParams.get("page"));
      if (state.readError)
        return replyRead(
          "runs",
          { message: "fixture failed" },
          state.readError,
        );
      if (state.brokenJson) {
        state.reads.runs.resolve();
        state.reads.head.promise.then(() => {
          res.writeHead(200);
          res.end("broken json");
        });
        return true;
      }
      if (state.invalid !== undefined) return replyRead("runs", state.invalid);
      let rows = state.runs ?? [];
      if (state.round > 1 && state.later)
        rows = state.later[state.round - 2] ?? [];
      if (state.pages) rows = state.pages(page);
      return replyRead("runs", { workflow_runs: rows });
    }
    const m = /\/actions\/runs\/(\d+)\/approve$/.exec(u.pathname);
    if (m) {
      state.attempts.push(Number(m[1]));
      assert.equal(req.method, "POST");
      assert.equal(json, null);
      if (Number(m[1]) === state.failId)
        return send({ message: "approval refused" }, state.failStatus ?? 403);
      res.writeHead(201);
      res.end("not JSON");
      return true;
    }
    return false;
  }
  // Heads and runs are fetched concurrently within each recheck. Retain order within each paged read.
  function normalize(calls) {
    let i = 0;
    const group = (k) =>
      k === "PullRequestHeads"
        ? 1
        : k.includes("/actions/runs?")
          ? k.includes("status=action_required")
            ? 2
            : 3
          : 0;
    while (i < calls.length) {
      if (!group(calls[i][0])) {
        i++;
        continue;
      }
      const start = i++;
      while (i < calls.length && group(calls[i][0])) i++;
      calls.splice(
        start,
        i - start,
        ...calls.slice(start, i).sort((a, b) => group(a[0]) - group(b[0])),
      );
    }
  }
  function workflowTest(capture, seen) {
    return async (label, opts, ok, expected = [], fields = {}) => {
      state = { round: 0, attempts: [], ...opts };
      const key = "workflow " + label;
      const result = await capture(
        key,
        { number, action: "approve-workflows", ...fields },
        "runAction",
      );
      normalize(seen[key].calls);
      assert.equal(
        result._tag,
        ok ? "Success" : "Failure",
        key + " " + JSON.stringify(result),
      );
      assert.deepEqual(state.attempts, expected, key);
    };
  }
  async function run(capture, seen, switchDuring, setToken, cancelOperation) {
    const test = workflowTest(capture, seen);
    try {
      await test("permission", { access: "READ" }, false);
      await test("no owner", { initial: { headRepositoryOwner: null } }, false);
      await test("no SHA", { initial: { headRefOid: "" } }, false);
      await test("no matching head", { heads: [] }, false);
      await test("another PR", { heads: [{ number: 3 }] }, false);
      await test("ambiguous", { heads: [{}, {}] }, false);
      await test(
        "different owner",
        {
          heads: [
            { headRepositoryOwner: { __typename: "User", login: "Other" } },
          ],
        },
        false,
      );
      await test(
        "different fork",
        { heads: [{ isCrossRepository: false }] },
        false,
      );
      await test(
        "different revision",
        { heads: [{ headRefOid: "new" }] },
        false,
      );
      await test("no waiting runs", {}, true);
      await test("second heads page", { nextHead: "page-two" }, true);
      await test(
        "repeating cursor",
        { nextHead: "again", repeatHead: true },
        false,
      );
      await test("head count limit", { heads: Array(1001).fill({}) }, false);
      await test(
        "run count limit",
        {
          pages: (page) =>
            Array.from({ length: 100 }, (_, i) => row((page - 1) * 100 + i)),
        },
        false,
      );
      await test("foreign runs", { runs: [row(77, [5])] }, true);
      await test(
        "base without association",
        { fork: false, runs: [row(70, [number]), row(80)] },
        false,
      );
      await test(
        "base with association",
        { fork: false, runs: [row(70, [3, number])] },
        true,
        [70],
      );
      await test("fork without association", { runs: [row(71)] }, true, [71]);
      await test(
        "order and recheck",
        {
          runs: [row(72), row(75), row(79)],
          later: [[row(75)], [row(75), row(90)], [row(79)]],
        },
        true,
        [75, 79],
      );
      await test(
        "exactly one thousand",
        {
          pages: (i) =>
            i <= 10
              ? Array.from({ length: 100 }, (_, j) => row(i * 100 + j, [3]))
              : [],
        },
        true,
      );
      await test(
        "next runs page",
        {
          pages: (i) =>
            i === 1
              ? Array.from({ length: 100 }, (_, j) => row(j, [3]))
              : [row(99, [number])],
        },
        true,
        [99],
      );
      for (const [key, changed] of Object.entries({
        sha: { headRefOid: "new" },
        branch: { headRefName: "other" },
        owner: {
          headRepositoryOwner: { login: "Another", __typename: "User" },
        },
        fork: { isCrossRepository: false },
        unavailable: { headRepositoryOwner: null },
      }))
        await test("change " + key, { runs: [row(83)], changed }, false);
      await test(
        "owner capitalization",
        {
          runs: [row(84)],
          changed: {
            headRepositoryOwner: { login: "OWNER", __typename: "User" },
          },
        },
        true,
        [84],
      );
      await test("bad core", { badCore: true }, false);
      await test("read failed", { readError: 503 }, false);
      await test("runs not found", { readError: 404 }, false);
      await test("malformed JSON", { brokenJson: true }, false);
      for (const [label, invalid] of Object.entries({
        missing: {},
        rootArray: [],
        runId: { workflow_runs: [{ id: "x" }] },
        fraction: { workflow_runs: [{ id: 1.5 }] },
        associations: { workflow_runs: [{ id: 1, pull_requests: null }] },
        number: {
          workflow_runs: [{ id: 1, pull_requests: [{ number: "3" }] }],
        },
        name: { workflow_runs: [{ id: 2, name: 3 }] },
        status: { workflow_runs: [{ id: 2, status: [] }] },
      }))
        await test("invalid " + label, { invalid }, false);
      await test(
        "stops on failed approval",
        { runs: [row(41), row(42), row(43)], failId: 42 },
        false,
        [41, 42],
      );
      await test(
        "interactive reserve",
        { graphBalance: 3, unsynchronized: true, runs: [row(101)] },
        true,
        [101],
      );
      await test("balance restored", { graphBalance: 100 }, true);
      await test("stale expected SHA", {}, false, [], {
        expectedHeadSha: "7654321",
      });
      await setToken("personal");
      await switchDuring(
        "PullRequestCore",
        () =>
          test("pinned account", { runs: [row(81)] }, true, [81], {
            host: "github.com",
            expectedAccountId: "1",
          }),
        "moved",
      );
      await setToken("");
      state = { round: 0, attempts: [], runs: [row(90)] };
      await cancelOperation(
        "PullRequestCore",
        "runAction",
        { number, action: "approve-workflows" },
        "workflow cancel before head",
      );
      assert.deepEqual(state.attempts, []);
      state = { round: 0, attempts: [], runs: [row(37), row(38), row(39)] };
      const label = "workflow cancel second approval";
      await cancelOperation(
        "/repos/Org/Repo/actions/runs/38/approve",
        "runAction",
        { number, action: "approve-workflows" },
        label,
      );
      normalize(seen[label][1]);
      assert.deepEqual(state.attempts, [37]);
    } finally {
      state = undefined;
    }
  }
  async function runLimits(capture, seen) {
    const test = workflowTest(capture, seen);
    try {
      await test("run list rate limited", { readError: 429 }, false);
      await test("retry after read limit", { runs: [row(87)] }, true, [87]);
      await test(
        "approval rate limited",
        { runs: [row(88), row(89)], failId: 88, failStatus: 429 },
        false,
        [88],
      );
      await test("retry after approve limit", { runs: [row(89)] }, true, [89]);
    } finally {
      state = undefined;
    }
  }
  return { core, respond, run, runLimits };
}
