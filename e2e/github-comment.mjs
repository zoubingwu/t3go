import { mcpCreateFixture } from "./github-mcp-create.mjs";
import { mcpReviewDiff } from "./github-mcp-review.mjs";
import { diffContentsCases, diffContentsResponse } from "./github-diff-contents-cases.mjs";
import { diffCases, diffResponse } from "./github-diff-cases.mjs";
import {activityCases, activityResponse} from "./github-activity-cases.mjs";
import {detailCases, detailCore, detailResponse} from "./github-detail-cases.mjs";
import { listCases, listResponse } from "./github-list-cases.mjs";
import { filterCases, filterResponse } from "./github-filter-cases.mjs";
import { listStatsCases, listStatsResponse } from "./github-list-stats-cases.mjs";
import { previewCases, previewResponse } from "./github-preview-cases.mjs";
import { threadCommentCases, threadCommentResponse } from "./github-thread-comment-cases.mjs";
import { viewedCases, viewedFixture } from "./github-viewed-cases.mjs";
import { breakdownCases, breakdownResponse } from "./github-breakdown-cases.mjs";
// Observe public PR comment requests, including the identity and bearer token at each GitHub call.
import { summaryReadCases } from "./github-summary-read-cases.mjs";
import { stackReadCases } from "./github-stack-read-cases.mjs";
import { threadMergeCases } from "./github-mcp-merge.mjs";
import { workflowFixture } from "./github-workflow-cases.mjs";
import { actionFixture } from "./github-action-cases.mjs";
import { candidateCases, candidatePath, candidateResponse } from "./github-candidate-cases.mjs";
import { reviewFixture } from "./github-review-cases.mjs";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { isDeepStrictEqual } from "node:util";
import { once } from "node:events";
import { setTimeout as delay } from "node:timers/promises";
import {
  mkdtemp,
  mkdir,
  readFile,
  realpath,
  rm,
  writeFile,
} from "node:fs/promises";
import http from "node:http";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";

async function bounded(promise) {
  let timer;
  try {
    return await Promise.race([
      promise,
      new Promise((_, reject) => {
        timer = setTimeout(
          () => reject(Error("mock GitHub did not settle")),
          9000,
        );
      }),
    ]);
  } finally {
    clearTimeout(timer);
  }
}
const discussionWrites = {
  UpdatePullRequest: [
    "updatePullRequest",
    { pullRequest: { id: "edited-pr" } },
  ],
  UpdateIssueComment: [
    "updateIssueComment",
    { issueComment: { id: "edited" } },
  ],
  UpdateReviewComment: [
    "updatePullRequestReviewComment",
    { pullRequestReviewComment: { id: "edited" } },
  ],
  AddReviewThreadReply: [
    "addPullRequestReviewThreadReply",
    { comment: { id: "reply" } },
  ],
  ResolveReviewThread: [
    "resolveReviewThread",
    { thread: { isResolved: true } },
  ],
  UnresolveReviewThread: [
    "unresolveReviewThread",
    { thread: { isResolved: false } },
  ],
  AddReaction: ["addReaction", { reaction: { content: "HEART" } }],
  RemoveReaction: ["removeReaction", { reaction: null }],
};
function subjectResult({ subjectId, number }) {
  const expected = { id: "node-" + number };
  const [type, state] = subjectId.split(":");
  const parent =
    state === "foreign"
      ? { id: "outside" }
      : state === "absent"
        ? null
        : expected;
  let node = { __typename: type, id: subjectId };
  switch (type) {
    case "IssueComment":
      node.pullRequest = parent;
      break;
    case "PullRequestReviewComment":
      node.reviewCommentPullRequest = parent;
      break;
    case "PullRequestReview":
      node.reviewPullRequest = parent;
      break;
    case "PullRequestReviewThread":
      node.threadPullRequest = parent;
      break;
    case "unknownDiscriminator":
      node.__typename = null;
      break;
    case "missingDiscriminator":
      delete node.__typename;
      break;
    case "badPRID":
      expected.id = 7;
      break;
    case "missing":
      node = null;
      break;
    default:
      node.id = parent?.id ?? "other";
  }
  return {
    repository: { pullRequest: state === "noPR" ? null : expected },
    node,
  };
}
async function exercise(binary, peer) {
  let detailScenario = "";
  const root = await realpath(await mkdtemp("/tmp/t3-comment-")),
    base = root + "/base",
    repo = root + "/repo";
  await Promise.all([mkdir(base), mkdir(repo)]);
  const cacheDir = base + "/caches/pull-requests";
  const cacheFile = cacheDir + "/revisions";
  const revisions = async () => JSON.parse(await readFile(cacheFile, "utf8"));
  const key = (n) => JSON.stringify(["local", "github.com", "org/repo", n]);
  await mkdir(cacheDir, { recursive: true });
  const held = { revision: "previous", expiresAt: Date.now() + 120000 };
  await writeFile(
    cacheFile,
    JSON.stringify({
      "another scope": held,
      expired: { revision: "old", expiresAt: 0 },
    }),
  );
  const env = {
    PATH: root + ":/usr/bin:/bin",
    SHELL: root + "/shell",
    GH_CONFIG_DIR: root,
    GH_TOKEN: "personal",
    GITHUB_TOKEN: "",
    GIT_CONFIG_GLOBAL: "/dev/null",
    GIT_CONFIG_NOSYSTEM: "1",
    T3CODE_FEATURE_FLAGS: "github_app_client_id=mock",
  };
  execFileSync("git", ["init", "-q", repo]);
  execFileSync("git", [
    "-C",
    repo,
    "remote",
    "add",
    "origin",
    "https://github.com/Org/Repo.git",
  ]);
  await writeFile(
    root + "/gh",
    '#!/bin/sh\nif [ "$1 $2" = "config get" ]; then echo "' +
      root +
      '/gh.sock";else exit 1;fi\n',
    { mode: 0o755 },
  );
  await writeFile(
    root + "/shell",
    '#!/bin/sh\necho __T3CODE_ENV_PATH_START__; echo "' +
      env.PATH +
      '"; echo __T3CODE_ENV_PATH_END__\n',
    { mode: 0o755 },
  );
  const create = mcpCreateFixture();
  const review = reviewFixture();
  const viewed = viewedFixture();
  const actions = actionFixture();
  const workflows = workflowFixture();
  const calls = [],
    seen = {};
  let listingMode = "";
  let activityScenario = "";
  let contentsScenario = "";
  let mode = "",
    phase = "",
    gate,
    entered,
    blockMatches = () => true,
    covered = false,
    coverageFails = false,
    quotaHeaders = {},
    viewerPermission = "READ",
    didAuthor = false;
  const api = http.createServer(async (req, res) => {
    let body = "";
    for await (const data of req) body += data;
    const token = req.headers.authorization?.slice(7),
      json = body ? JSON.parse(body) : null;
    const op = json?.operationName ?? req.url;
    if (op === "ViewerPermissions")
      for (const [k, v] of Object.entries(quotaHeaders)) res.setHeader(k, v);
    const call = [op, token, json];
    if (
      (detailScenario.startsWith("validators") && req.url.startsWith("/repos/")) ||
      req.url.includes("/merge-async") ||
      req.url.includes("/stacks?") ||
      req.url.endsWith("/approve") ||
      req.url.endsWith("/reviews") ||
      candidatePath(req.url) ||
      req.url.includes("/actions/runs?")
    ) {
      call.push({
        method: req.method,
        match: req.headers["if-none-match"] ?? null,
        type: req.headers["content-type"] ?? null,
      });
    }
    calls.push(call);
    let value;
    if (phase === op && mode === "block" && blockMatches(json?.variables)) {
      entered.resolve();
      await bounded(gate.promise);
    }
    if (phase === op && mode === "cancel") {
      entered.resolve();
      await once(res, "close");
      gate.resolve();
      return;
    }
    if (
      diffContentsResponse(contentsScenario, req, res) ||
      create.respond(req,res,json) ||
      mcpReviewDiff(req, res) ||
      diffResponse(req, res) ||
      activityResponse(activityScenario, req, res, json) ||
      detailResponse(detailScenario, req, res, json) ||
      workflows.respond(req, res, json) ||
      actions.respond(res, json, req.url, req.headers) ||
      review.respond(req, res, json, (repo) => {
        workflows.core(repo);
        if (detailScenario === "detailRich" || detailScenario.startsWith("validators")) detailCore(repo);
      })
    )
      return;
    if (req.url === "/user/installations?per_page=100&page=1") {
      if (coverageFails) res.statusCode = 503;
      value = {
        installations: covered
          ? [{ id: 5, repository_selection: "all", account: { login: "Org" } }]
          : [],
      };
    } else if (req.url === "/user")
      value = {
        login: token,
        id: { app: 2, personal: 1, manual: 3, new: 4, moved: 5 }[token],
      };
    else if (req.url === "/graphql") {
      if (phase === op && mode === "badToken") {
        res.statusCode = 401;
        value = { message: "Bad credentials" };
      } else if (phase === op && mode === "missingHTTP") {
        res.statusCode = 404;
        value = { message: "missing" };
      } else if (phase === op && mode === "invalidJson") {
        res.setHeader("content-type", "application/graphql-response+json");
        res.end("!");
        return;
      } else if (phase === op && mode === "invalidType") {
        res.setHeader("content-type", "text/plain");
        res.end("{}");
        return;
      } else if (phase === op && mode === "integration" && token === "app") {
        value = {
          errors: [
            {
              type: "FORBIDDEN",
              message: "Resource not accessible by integration",
            },
          ],
        };
      } else if (phase === op && mode === "shut") {
        req.socket.destroy();
        return;
      } else if (phase === op && mode === "nullMutation")
        value = { data: { addComment: null } };
      else if (phase === op && mode === "nullRepo") {
        value = { data: { repository: null } };
      } else if (phase === op && mode === "missingRoot") {
        value = { data: {} };
      } else if (phase === op && mode === "http") {
        res.statusCode = 403;
        value = { message: "fixture rejected" };
      } else if (phase === op && mode === "graph") {
        value = {
          errors: [
            {
              message: "fixture graph failure",
              type: "FORBIDDEN",
              path: ["repository", "pullRequest"],
            },
          ],
        };
      } else if (phase === op && mode === "absent") {
        value = { data: { repository: { pullRequest: null } } };
      } else if (op === "ViewerPermissions")
        value = {
          data: {
            repository: {
              mergeCommitAllowed: false,
              rebaseMergeAllowed: true,
              squashMergeAllowed: true,
              autoMergeAllowed: false,
              viewerPermission,
              pullRequest: {
                viewerCanUpdate: false,
                viewerDidAuthor: didAuthor,
                headRepository: null,
              },
            },
          },
        };
      else if (["RepositoryLabels", "RepositoryAuthors", "RepositoryReferences"].includes(op))
        value = filterResponse(op,json.variables);
      else if (["PullRequestSearch", "PullRequestList", "PullRequestStackMembership"].includes(op))
        value = listResponse(op, json.variables, listingMode, res);
      else if (op === "PullRequestStats")
        value = listStatsResponse(json.variables);
      else if (op === "PullRequestPreview")
        value = previewResponse(json.variables);
      else if (op === "ReviewThreadComments")
        value = threadCommentResponse(json.variables);
      else if (op === "PullRequestFilesViewed" || op === "SetFileViewed")
        value = viewed.response(op, json.variables, phase === op ? mode : "");
      else if (op === "PullRequestFileStats")
        value = breakdownResponse(json.variables);
      else if (op === "LabelCandidates" || op === "ReviewerCandidates")
        value = candidateResponse(op);
      else if (op === "PullRequestNodeId")
        value = {
          data: {
            repository: {
              pullRequest: { id: "node-" + json.variables.number },
            },
          },
        };
      else if (op === "PullRequestSubject")
        value = { data: subjectResult(json.variables) };
      else if (Object.hasOwn(discussionWrites, op)) {
        const [field, payload] = discussionWrites[op];
        value = { data: { [field]: payload } };
      } else if (op === "AddComment")
        value = { data: { addComment: { clientMutationId: null } } };
      else {
        res.statusCode = 500;
        value = { message: "unrecognized operation " + op };
      }
    } else if (candidatePath(req.url)) {
      res.statusCode = req.url.endsWith("/fail") ? 422 : 200;
      value = res.statusCode === 422 ? { message: "label vanished" } : [];
    } else {
      res.statusCode = 404;
      value = { message: "missing" };
    }
    res.setHeader(
      "content-type",
      req.url === "/graphql"
        ? "application/graphql-response+json"
        : "application/json",
    );
    res.end(JSON.stringify(value));
  });
  api.listen(root + "/gh.sock");
  await once(api, "listening");
  try {
    await withServer(
      binary,
      base,
      async (db, _get, session) => {
        const c = await connect(session);
        const ref = {
          projectId: "local",
          repository: "Org/Repo",
          number: 17,
          body: " line 1\n\n\u4e2d\u6587 @user \n",
        };
        const capture = async (label, changes = {}, method = "comment") => {
          const start = calls.length;
          const result = await c.call("pullRequests." + method, {
            ...ref,
            ...changes,
          });
          seen[label] = { result, calls: calls.slice(start) };
          return result;
        };
        const save = async (fields) =>
          assert.equal(
            (
              await c.call("server.updateSettings", {
                patch: { sourceControlHosts: { github: fields } },
              })
            )._tag,
            "Success",
          );
        const app = {
          accessToken: "app",
          accessTokenExpiresAt: null,
          refreshToken: null,
          refreshTokenExpiresAt: null,
        };
        const pinned = { host: " GitHub.COM ", expectedAccountId: "1" };
        const flush = async () => {
          for (let i = 0; i < 8; i++)
            await c.call("sourceControl.appAccess", {
              provider: "github",
              host: i + ".invalid",
              repository: "a/b",
            });
        };
        try {
          await capture("noProject");
          await capture("badProjectPinned", pinned);
          assert.equal(
            (
              await c.call("projects.mutate", {
                type: "project.create",
                projectId: "local",
                commandId: "p",
                title: "fixture",
                workspaceRoot: repo,
              })
            )._tag,
            "Success",
          );
          for (const [label, arg] of [
            ["empty", { body: "" }],
            ["blank", { body: " \t " }],
            ["missing", { body: undefined }],
            ["tooLong", { body: "x".repeat(65537) }],
            ["wrongNumber", { number: 0 }],
            ["badRef", { repository: "Other/Name" }],
            ["missingHost", { expectedAccountId: "1" }],
            ["wrongUser", { ...pinned, expectedAccountId: "wrong" }],
          ])
            await capture(label, arg);
          const stream = c.stream("pullRequests.subscribeRefreshes", {}, false);
          assert.equal(
            (await capture("readOnlyCanComment", pinned))._tag,
            "Success",
          );
          await until(() => stream.list.length > 0, "first PR update");
          seen.firstRevision = stream.list.slice();
          const initial = await revisions();
          seen.persisted = {
            keys: Object.keys(initial).sort(),
            preserved: initial["another scope"].revision === held.revision,
            validId: /^[0-9a-f-]{36}$/.test(initial[key(17)].revision),
            fresh:
              Math.abs(initial[key(17)].expiresAt - Date.now() - 60000) < 5000,
          };
          await capture("again", pinned);
          await capture("caseRef", { ...pinned, repository: "org/repo" });
          for (const [index, [op, error]] of [
            ["ViewerPermissions", "absent"],
            ["PullRequestNodeId", "absent"],
            ["ViewerPermissions", "graph"],
            ["AddComment", "graph"],
            ["ViewerPermissions", "http"],
            ["AddComment", "http"],
            ["ViewerPermissions", "badToken"],
            ["AddComment", "missingHTTP"],
            ["ViewerPermissions", "nullRepo"],
            ["ViewerPermissions", "missingRoot"],
            ["AddComment", "invalidJson"],
            ["ViewerPermissions", "invalidType"],
            ["AddComment", "nullMutation"],
            ["AddComment", "shut"],
          ].entries()) {
            mode = error;
            phase = op;
            await capture(op + error, { ...pinned, number: 30 + index });
          }
          phase = mode = "";
          await save({ signIns: { "github.com": JSON.stringify(app) } });
          await flush();
          await capture("notCovered", pinned);
          await capture("notCoveredWrong", {
            ...pinned,
            expectedAccountId: "2",
          });
          coverageFails = true;
          await flush();
          await capture("installListUnavailable", pinned);
          coverageFails = false;
          covered = true;
          await flush();
          await capture("covered", { ...pinned, expectedAccountId: "2" });
          phase = "AddComment";
          mode = "integration";
          await capture("unpinnedIntegration", { number: 111 });
          await capture("pinnedIntegration", {
            ...pinned,
            expectedAccountId: "2",
            number: 112,
          });
          phase = mode = "";
          await save({ tokens: { "github.com": "manual" } });
          await capture("saved", { ...pinned, expectedAccountId: "3" });
          phase = "ViewerPermissions";
          mode = "block";
          entered = Promise.withResolvers();
          gate = Promise.withResolvers();
          const inFlight = capture("pinnedSwitch", {
            ...pinned,
            expectedAccountId: "3",
            number: 88,
          });
          await bounded(entered.promise);
          const beforeMutation = (await revisions())[key(88)].revision;
          await save({ tokens: { "github.com": "new" } });
          gate.resolve();
          await inFlight;
          seen.invalidatedAfterMutation =
            beforeMutation !== (await revisions())[key(88)].revision;
          phase = mode = "";
          await capture("oldRejected", { ...pinned, expectedAccountId: "3" });
          await capture("newAccount", {
            ...pinned,
            expectedAccountId: "4",
            number: 88,
          });
          phase = "ViewerPermissions";
          mode = "block";
          entered = Promise.withResolvers();
          gate = Promise.withResolvers();
          const switched = capture("unpinnedSwitch", { number: 99 });
          await bounded(entered.promise);
          await save({ tokens: { "github.com": "manual" } });
          gate.resolve();
          await switched;
          phase = "PullRequestNodeId";
          mode = "cancel";
          entered = Promise.withResolvers();
          gate = Promise.withResolvers();
          const interrupted = c.stream("pullRequests.comment", {
            ...ref,
            number: 100,
          });
          await bounded(entered.promise);
          interrupted.stop();
          await until(() => interrupted.exit(), "interrupted comment");
          await bounded(gate.promise);
          seen.cancel = interrupted.exit().cause[0]._tag;
          phase = mode = "";
          await capture("retry", { number: 100 });
          quotaHeaders = {
            "x-ratelimit-remaining": "0",
            "x-ratelimit-limit": "100",
            "x-ratelimit-resource": "graphql",
            "x-ratelimit-reset": String(Math.ceil(Date.now() / 1000) + 5),
          };
          await capture("pinExhausted", {
            ...pinned,
            expectedAccountId: "3",
            number: 150,
          });
          quotaHeaders = {};
          await capture("pinStillExhausted", {
            ...pinned,
            expectedAccountId: "3",
            number: 150,
          });
          await capture("sameCredentialWithoutPin", { number: 150 });
          await save({ tokens: { "github.com": "new" } });
          await capture("differentCredential", {
            ...pinned,
            expectedAccountId: "4",
            number: 150,
          });
          await capture(
            "review:hostPauseAfterAccountSwitch",
            { expectedHeadSha: "abcdef1", verdict: "approve", comments: [] },
            "submitReview",
          );
          await capture(
            "review:newAccountPinAfterPause",
            {
              ...pinned,
              expectedAccountId: "4",
              expectedHeadSha: "abcdef1",
              verdict: "approve",
              comments: [],
            },
            "submitReview",
          );
          phase = "AddComment";
          mode = "cancel";
          entered = Promise.withResolvers();
          gate = Promise.withResolvers();
          const writing = c.stream("pullRequests.comment", {
            ...ref,
            number: 151,
          });
          await bounded(entered.promise);
          writing.stop();
          await until(
            () => writing.exit(),
            "cancel while GitHub is processing comment",
          );
          await bounded(gate.promise);
          seen.cancelMutation = writing.exit().cause[0]._tag;
          const latestEntries = await revisions();
          seen.failedAndCancelledCacheKeys = [30, 31, 100, 151].map((n) =>
            Object.hasOwn(latestEntries, key(n)),
          );
          phase = mode = "";
          await save({ tokens: { "github.com": "moved" } });
          phase = "/user";
          mode = "block";
          entered = Promise.withResolvers();
          gate = Promise.withResolvers();
          const moved = capture("projectLostDuringVerification", {
            ...pinned,
            expectedAccountId: "5",
            number: 152,
          });
          await bounded(entered.promise);
          db.exec(
            "ALTER TABLE projection_projects RENAME TO test_hidden_projects",
          );
          try {
            gate.resolve();
            await moved;
          } finally {
            db.exec(
              "ALTER TABLE test_hidden_projects RENAME TO projection_projects",
            );
          }
          phase = mode = "";
          const latest = await firstFrame(
            session,
            "pullRequests.subscribeRefreshes",
            {},
          );
          seen.latest = latest;
          await delay(100);
          seen.beforeAck = stream.list.slice();
          while (stream.list.at(-1) !== latest) {
            const count = stream.chunks();
            stream.ack();
            await until(() => stream.chunks() > count, "PR refresh backlog");
          }
          seen.revisions = stream.list.slice();
          stream.stop();
          await until(() => stream.exit(), "refresh subscription cancelled");
          await save({ tokens: { "github.com": "" } });
          const update = (label, changes) =>
            capture(
              "update:" + label,
              { body: undefined, number: 175, ...changes },
              "update",
            );
          for (const [label, fields] of [
            ["empty", {}],
            ["clear", { body: "" }],
            ["spaces", { body: "  \n " }],
            ["title", { title: "  New title  " }],
            ["allowEdits", { maintainerCanModify: true }],
            ["denyEdits", { maintainerCanModify: false }],
            [
              "all",
              {
                title: "Title",
                body: "  Updated  ",
                maintainerCanModify: false,
              },
            ],
            ["blankTitle", { title: "  " }],
            ["nulls", { title: null, body: null, maintainerCanModify: null }],
            ["badTitle", { title: "x".repeat(1025) }],
            ["badBody", { body: "x".repeat(65537) }],
            ["nullPin", { expectedAccountId: null, title: "Same user" }],
            [
              "wrongUser",
              { ...pinned, expectedAccountId: "wrong", body: "wrong user" },
            ],
          ])
            await update(label, fields);
          for (const [op, error] of [
            ["PullRequestNodeId", "absent"],
            ["PullRequestNodeId", "invalidJson"],
            ["UpdatePullRequest", "graph"],
            ["UpdatePullRequest", "missingRoot"],
          ]) {
            phase = op;
            mode = error;
            await update(op + error, { title: "denied", number: 180 });
          }
          phase = mode = "";
          const allChanges = await update("combined-authored-edit", {
            title: " Authored title ",
            body: "",
            maintainerCanModify: false,
          });
          assert.equal(allChanges._tag, "Success");
          const edit = {
            kind: "issue-comment",
            commentId: "IssueComment",
            number: 176,
          };
          const thread = { threadId: "PullRequestReviewThread", number: 177 };
          const react = { content: "heart", reacted: true, number: 178 };
          const write = (method, label, input) =>
            capture(method + ":" + label, input, method);
          for (const [method, input] of [
            ["updateComment", edit],
            ["replyToThread", thread],
            ["setThreadResolution", { ...thread, resolved: true }],
            ["setReaction", react],
          ]) {
            await write(method, "wrongAccount", {
              ...input,
              host: "github.com",
              expectedAccountId: "other",
            });
          }
          for (const [kind, id] of [
            ["issue-comment", " IssueComment "],
            ["review-comment", "PullRequestReviewComment"],
            ["issue-comment", "PullRequestReview"],
            ["issue-comment", "PullRequestReviewThread"],
            ["issue-comment", "FutureType"],
            ["issue-comment", "FutureType:foreign"],
            ["issue-comment", "IssueComment:absent"],
            ["review-comment", "PullRequestReviewComment:foreign"],
            ["issue-comment", "missing"],
            ["issue-comment", "unknownDiscriminator"],
            ["issue-comment", "missingDiscriminator"],
            ["issue-comment", "badPRID"],
            ["issue-comment", "IssueComment:noPR"],
            ["review-comment", "PullRequestReviewComment:absent"],
            ["bad", "wrong"],
            ["issue-comment", "   "],
          ])
            await write("updateComment", kind + id, {
              ...edit,
              kind,
              commentId: id,
            });
          await write("updateComment", "blank", { ...edit, body: " \n " });
          const result = await write("replyToThread", "readOnly", thread);
          assert.equal(result._tag, "Success");
          await write("replyToThread", "foreign", {
            ...thread,
            threadId: "PullRequestReviewThread:foreign",
          });
          await write("replyToThread", "blank", { ...thread, body: "  " });
          for (const permission of [
            "READ",
            "TRIAGE",
            "ADMIN",
            "WRITE",
            "MAINTAIN",
            " write ",
            "FUTURE_ROLE",
            null,
          ]) {
            viewerPermission = permission;
            await write("setThreadResolution", String(permission), {
              ...thread,
              resolved: true,
            });
          }
          viewerPermission = "READ";
          didAuthor = true;
          await write("setThreadResolution", "authorReopen", {
            ...thread,
            resolved: false,
          });
          await write("setThreadResolution", "foreign", {
            ...thread,
            resolved: true,
            threadId: "PullRequestReviewThread:foreign",
          });
          didAuthor = false;
          for (const content of [
            "thumbs-up",
            "thumbs-down",
            "laugh",
            "hooray",
            "confused",
            "heart",
            "rocket",
            "eyes",
          ]) {
            const added = await write("setReaction", content, {
              ...react,
              content,
            });
            assert.equal(added._tag, "Success");
          }
          await write("setReaction", "remove", {
            ...react,
            subjectId: "PullRequestReviewComment",
            reacted: false,
          });
          await write("setReaction", "foreign", {
            ...react,
            subjectId: "PullRequestReview:foreign",
          });
          await write("setReaction", "badContent", {
            ...react,
            content: "bad",
          });
          await write("setReaction", "nullId", { ...react, subjectId: null });
          for (const [method, op, input] of [
            ["updateComment", "UpdateIssueComment", edit],
            [
              "updateComment",
              "UpdateReviewComment",
              { ...edit, kind: "review-comment" },
            ],
            ["replyToThread", "AddReviewThreadReply", thread],
            [
              "setThreadResolution",
              "ResolveReviewThread",
              { ...thread, resolved: true },
            ],
            ["setReaction", "RemoveReaction", { ...react, reacted: false }],
            [
              "setReaction",
              "PullRequestSubject",
              { ...react, subjectId: "IssueComment" },
            ],
          ]) {
            viewerPermission = "WRITE";
            phase = op;
            mode = "graph";
            await write(method, op + "Graph", input);
            mode = "missingRoot";
            await write(method, op + "Decode", input);
          }
          phase = mode = "";
          viewerPermission = "READ";
          // Changing the active token between checking the PR and editing the comment.
          for (const pinned of [true, false]) {
            await save({ tokens: { "github.com": "new" } });
            phase = "PullRequestSubject";
            mode = "block";
            entered = Promise.withResolvers();
            gate = Promise.withResolvers();
            const editing = write(
              "updateComment",
              pinned ? "pinSwitch" : "switch",
              {
                ...edit,
                ...(pinned
                  ? { host: "github.com", expectedAccountId: "4" }
                  : {}),
              },
            );
            await bounded(entered.promise);
            await save({ tokens: { "github.com": "moved" } });
            gate.resolve();
            await editing;
          }
          await save({ tokens: { "github.com": "" } });
          phase = "AddReviewThreadReply";
          mode = "integration";
          await write("replyToThread", "integrationFallback", thread);
          await write("replyToThread", "pinnedRefusal", {
            ...thread,
            host: "github.com",
            expectedAccountId: "2",
          });
          phase = "PullRequestSubject";
          mode = "cancel";
          entered = Promise.withResolvers();
          gate = Promise.withResolvers();
          const beforeCancel = calls.length;
          const cancelling = c.stream("pullRequests.setReaction", {
            ...ref,
            ...react,
            subjectId: "IssueComment",
          });
          await bounded(entered.promise);
          cancelling.stop();
          await until(() => cancelling.exit(), "reaction cancelled");
          await bounded(gate.promise);
          seen.cancelBeforeReaction = [
            cancelling.exit().cause[0]._tag,
            calls.slice(beforeCancel),
          ];
          assert.equal(seen.cancelBeforeReaction[1].length, 1);
          phase = mode = "";
          await write("setReaction", "retry", {
            ...react,
            subjectId: "IssueComment",
          });
          seen.afterDiscussion = await firstFrame(
            session,
            "pullRequests.subscribeRefreshes",
            {},
          );
          db.prepare("UPDATE auth_sessions SET scopes='[]'").run();
          for (const [method, input] of [
            ["updateComment", edit],
            ["replyToThread", thread],
            ["setThreadResolution", { ...thread, resolved: true }],
            ["setReaction", react],
          ]) {
            seen[method + ":denied"] = await firstFrame(
              session,
              "pullRequests." + method,
              { ...ref, ...input },
            );
          }
          seen["review:scope"] = await firstFrame(
            session,
            "pullRequests.submitReview",
            { ...ref, verdict: "approve", comments: [] },
          );
          seen["update:denied"] = await firstFrame(
            session,
            "pullRequests.update",
            { ...ref, title: "denied" },
          );
          seen.denied = await firstFrame(session, "pullRequests.comment", ref);
          seen.deniedSubscribe = await firstFrame(
            session,
            "pullRequests.subscribeRefreshes",
            {},
          );
        } finally {
          c.close();
        }
      },
      env,
    );
    covered = false;
    mode = phase = "";
    await withServer(
      binary,
      base,
      async (db, get, session) => {
        const c = await connect(session);
        try {
          const sub = c.stream("pullRequests.subscribeRefreshes", {});
          const start = calls.length;
          seen.appOnly = await c.call("pullRequests.comment", {
            projectId: "local",
            host: "github.com",
            repository: "Org/Repo",
            number: 17,
            body: "restart",
            expectedAccountId: "2",
          });
          seen.appOnlyRequests = calls.slice(start);
          db.prepare("UPDATE auth_sessions SET scopes=?").run(
            JSON.stringify(["source-control:write"]),
          );
          seen.writeOnly = await firstFrame(session, "pullRequests.comment", {
            projectId: "local",
            host: "github.com",
            repository: "Org/Repo",
            number: 17,
            body: "writer",
          });
          await until(() => sub.list.length > 1, "refresh after restart");
          seen.restarted = sub.list.slice();
          const afterRestart = await revisions();
          seen.cacheAfterRestart = [
            afterRestart["another scope"].revision,
            !!afterRestart[key(88)],
            !!afterRestart[key(17)],
          ];
          sub.stop();
        } finally {
          c.close();
        }
      },
      { ...env, GH_TOKEN: "", GITHUB_TOKEN: "" },
    );
    const captureWith = (c, session) => async (label, fields, method) => {
      const stack = fields.stackNumber && session;
      const old = stack && await revisions();
      const beforeEpoch = stack && await firstFrame(session,"pullRequests.subscribeRefreshes",{});
      const before = calls.length;
      const result = await c.call("pullRequests." + method, {
        projectId: "local",
        repository: "Org/Repo",
        ...fields,
      }, label === "stack poll deadline" ? 325000 : 8000);
      seen[label] = { result, calls: calls.slice(before) };
      if (stack) {
        const after = await revisions();
        seen[label].changed = Object.keys(after).filter(k=>after[k]?.revision !== old[k]?.revision).sort();
        seen[label].delta = await firstFrame(session, "pullRequests.subscribeRefreshes",{}) - beforeEpoch;
      }
      return result;
    };
    const stale = cacheDir + "/pr-v2%3A" + "a".repeat(64);
    await writeFile(stale, "stale PR data");
    await writeFile(cacheFile, JSON.stringify({ bad: { expiresAt: "bad" } }));
    await withServer(
      binary,
      base,
      async (db, _get, session) => {
        const result = await firstFrame(session, "pullRequests.comment", {
          projectId: "local",
          host: "github.com",
          repository: "Org/Repo",
          number: 17,
          body: "cache recovery",
        });
        seen.corruptCache = [
          result,
          Object.keys(await revisions()),
          await readFile(stale).then(
            () => true,
            (e) => {
              if (e.code !== "ENOENT") throw e;
              return false;
            },
          ),
        ];
        covered = true;
        const c = await connect(session);
        const capture = captureWith(c, session);
        try {
          const setToken = async (token) => {
            const result = await c.call("server.updateSettings", {
              patch: {
                sourceControlHosts: {
                  github: { tokens: { "github.com": token } },
                },
              },
            });
            assert.equal(result._tag, "Success");
          };
          const switchDuring = async (op, fn, token) => {
            phase = op;
            mode = "block";
            entered = Promise.withResolvers();
            gate = Promise.withResolvers();
            const pending = fn();
            await bounded(entered.promise);
            await setToken(token);
            gate.resolve();
            try {
              await pending;
            } finally {
              phase = mode = "";
            }
          };
          const cancelOperation = async (
            op,
            method,
            fields,
            label = "review:cancel" + op,
          ) => {
            phase = op;
            mode = "cancel";
            entered = Promise.withResolvers();
            gate = Promise.withResolvers();
            const start = calls.length;
            const stream = c.stream("pullRequests." + method, {
              projectId: "local",
              repository: "Org/Repo",
              ...fields,
            });
            await bounded(entered.promise);
            stream.stop();
            await until(() => stream.exit(), "review cancelled");
            await bounded(gate.promise);
            phase = mode = "";
            seen[label] = [stream.exit().cause[0]._tag, calls.slice(start)];
          };
          const cancelReview = (op) =>
            cancelOperation(op, "submitReview", {
              number: 209,
              verdict: "approve",
              body: "",
              comments: [],
              expectedHeadSha: "abcdef1",
            });
          await actions.run(
            capture,
            c,
            seen,
            review.setScenario,
            cancelOperation,
            switchDuring,
            setToken,
            async (patch) => {
              assert.equal(
                (await c.call("server.updateSettings", { patch }))._tag,
                "Success",
              );
            },
          );
          const invalidateRef = {
            projectId: "local",
            repository: "Org/Repo",
            number: 777,
          };
          let revision = await firstFrame(
            session,
            "pullRequests.subscribeRefreshes",
            {},
          );
          const invalidate = async (label, input) => {
            const before = await revisions();
            const start = calls.length;
            const result = await c.call("pullRequests.invalidate", input);
            const after = await revisions();
            const published = await firstFrame(
              session,
              "pullRequests.subscribeRefreshes",
              {},
            );
            const changed = Object.keys(after)
              .filter((key) => before[key]?.revision !== after[key]?.revision)
              .sort();
            seen["invalidate " + label] = {
              result,
              changed,
              delta: published - revision,
              calls: calls.slice(start),
            };
            revision = published;
          };
          for (const [label, input] of [
            ["global", {}],
            ["global files", { filesViewedOnly: true }],
            ["ref files", { filesViewedOnly: true, reference: invalidateRef }],
            ["scope", { reference: invalidateRef }],
            ["repeat", { reference: invalidateRef }],
            [
              "case and host",
              {
                reference: {
                  ...invalidateRef,
                  host: " GitHub.COM ",
                  repository: "org/repo",
                },
              },
            ],
            [
              "unresolved",
              {
                reference: {
                  projectId: "none",
                  repository: "no/match",
                  number: 8,
                },
              },
            ],
            [
              "files unresolved",
              {
                filesViewedOnly: true,
                reference: {
                  projectId: "none",
                  repository: "else/other",
                  number: 3,
                },
              },
            ],
            ["null", { reference: null, filesViewedOnly: null }],
            ["files false", { filesViewedOnly: false }],
            ["invalid ref", { reference: { number: 0 } }],
            ["invalid flag", { filesViewedOnly: "true" }],
          ])
            await invalidate(label, input);
          const originalScopes = db
            .prepare("SELECT scopes FROM auth_sessions LIMIT 1")
            .get().scopes;
          try {
            for (const scope of [
              "orchestration:read",
              "source-control:write",
            ]) {
              db.prepare("UPDATE auth_sessions SET scopes=?").run(
                JSON.stringify([scope]),
              );
              const result = await firstFrame(
                session,
                "pullRequests.invalidate",
                { reference: invalidateRef },
              );
              seen["invalidate scope " + scope] = result;
              assert.equal(
                result._tag,
                scope === "orchestration:read" ? "Success" : "Failure",
              );
            }
          } finally {
            db.prepare("UPDATE auth_sessions SET scopes=?").run(originalScopes);
          }
          await workflows.run(
            capture,
            seen,
            switchDuring,
            setToken,
            cancelOperation,
          );
          await review.run({
            setToken,
            switchDuring,
            cancelReview,
            capture,
            seen,
            author: (v) => {
              didAuthor = v;
            },
          });
        } finally {
          c.close();
        }
      },
      env,
    );
    await withServer(binary, base, async (_db, _get, session) => {
      const c = await connect(session);
      try {
        await workflows.runLimits(captureWith(c), seen);
      } finally {
        c.close();
      }
    }, env);
    review.setScenario("");
    const blockStackRead = async (path, visit, matches = () => true) => {
      blockMatches = matches;
      phase = path;
      mode = "block";
      entered = Promise.withResolvers();
      gate = Promise.withResolvers();
      try {
        await visit(bounded(entered.promise), gate.resolve);
      } finally {
        gate.resolve();
        blockMatches = () => true;
        phase = mode = "";
      }
    };
    await summaryReadCases({ binary, peer, base, env, actions, calls, seen, block: blockStackRead });
    await stackReadCases({ binary, peer, base, repo, env, actions, calls, seen, blockStackRead });
    await threadMergeCases(binary, root, repo, env, actions, calls, seen, (value) => {
      activityScenario = value;
      detailScenario = value ? "detailRich" : "";
      review.setScenario(detailScenario);
    }, (op, kind) => {
      phase = op;
      mode = kind;
    }, create.run);
    await withServer(binary, base, async (db, _get, session) => {
      const c = await connect(session);
      try {
        await previewCases({ capture: captureWith(c), c, seen, calls, block: blockStackRead,
          fault: (op, kind) => { phase = op; mode = kind; },
        });
        await threadCommentCases({ capture: captureWith(c), c, seen, calls, session, db, block: blockStackRead,
          fault: (op, kind) => { phase = op; mode = kind; },
        });
        await candidateCases({
          capture: captureWith(c), setPermission: value => { viewerPermission = value; },
          fault: (op, kind) => { phase = op; mode = kind; }, db, session, seen,
        });
        await viewedCases({
          capture: captureWith(c), c, session, db, seen, calls, block: blockStackRead,
          fault: (op, kind) => { phase = op; mode = kind; },
        });
        await breakdownCases({session, db, c, capture: captureWith(c), seen, calls, block: blockStackRead});
      } finally {
        c.close();
      }
    }, env);
    await withServer(binary, base, async (db, _get, session) => {
      const c = await connect(session);
      try {
        await listStatsCases({ c, session, db, root, capture: captureWith(c), seen, calls, block:blockStackRead });
      } finally {
        c.close();
      }
    }, { ...env, GH_ENTERPRISE_TOKEN: "enterprise" });
    await withServer(binary, base, async (db, _get, session) => {
      const c = await connect(session);
      try {
        await captureWith(c)("list stats after restart", { refs: [{ projectId: "local", repository: "Org/Repo", number: 863 }] }, "listStats");
        assert.equal(seen["list stats after restart"].calls.length, 1);
        await filterCases({c,db,session,capture:captureWith(c),seen,block:blockStackRead});
      } finally {
        c.close();
      }
    }, env);
    await withServer(binary, base, async (db, _get, session) => {
      const c = await connect(session);
      try {
        await listCases({
          c, db, session, calls, seen, until, firstFrame,
          capture: captureWith(c), block: blockStackRead,
          setListingMode: value => { listingMode = value; },
        });
      } finally {
        c.close();
      }
    }, env);
    await withServer(binary, base, async (_db, _get, session) => {
      const c = await connect(session);
      try {
        await detailCases({
          capture: captureWith(c), seen, repo, c, calls, block: blockStackRead,
          setScenario(value) { detailScenario = value; review.setScenario(value); },
        });
      } finally { c.close(); }
    }, env);
    await withServer(binary, base, async (db, _get, session) => {
      await diffCases({session, db, calls, seen, setActivity: value => { activityScenario = value; }});
    }, env);
    await withServer(binary, base, async (db, _get, session) => {
      const c = await connect(session);
      try {
        await activityCases({c, db, session, calls, seen, block: blockStackRead, capture: captureWith(c), set: value => { activityScenario = value; }});
      } finally { c.close(); }
    }, env);
    await withServer(binary, base, async (db, _get, session) => {
      await diffContentsCases({session, db, calls, seen, set: value => { contentsScenario = value; }, setActivity: value => { activityScenario = value; }});
    }, env);
    return seen;
  } finally {
    api.closeAllConnections();
    await new Promise((done) => api.close(done));
    await rm(root, { recursive: true, force: true });
  }
}
const [official, native] = process.argv.slice(2);
const ref = await exercise(official, native);
const actual = await exercise(native, official);
const differences = Object.keys(ref).filter(
  (key) => !isDeepStrictEqual(actual[key], ref[key]),
);
if (differences.length)
  assert.deepEqual(
    actual[differences[0]],
    ref[differences[0]],
    differences.join(", "),
  );
console.log(Object.keys(ref).length + " PR discussion observations matched");
