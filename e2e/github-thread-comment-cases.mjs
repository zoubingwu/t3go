import assert from "node:assert/strict";
import { firstFrame, until } from "./server-fixture.mjs";

export function threadCommentResponse({ after, threadId }) {
  const user = (login) => ({ __typename: "User", login });
  const group = (content, totalCount, nodes) => ({
    content, viewerHasReacted: content === "HEART", reactors: { totalCount, nodes },
  });
  const comment = {
    id: " c1 ", author: { __typename: "Bot", login: " ReviewBot ", avatarUrl: " bot.png " },
    body: "  keep\n", createdAt: "created", lastEditedAt: null, url: " comment-url ",
    isMinimized: false, pullRequestReview: { url: " review-url " },
    reactionGroups: [
      group("HEART", 5, [user(" VIEWER "), user("first"), null]),
      group("THUMBS_UP", 0, [user("viewer"), user("second"), user("second")]),
      group("LAUGH", 2, null), group("EYES", 0, []), group("OTHER", 3, []),
    ],
  };
  const nodes = [null, comment, { ...comment, isMinimized: true }, {
    ...comment, id: after === "blankId" ? " " : "c2", author: null, lastEditedAt: "edited",
    reactionGroups: null, url: " ", pullRequestReview: null,
  }];
  const pageInfo = { hasNextPage: after !== "last", endCursor: after === "emptyCursor" ? " " : " next " };
  const thread = {
    __typename: "PullRequestReviewThread", pullRequest: { id: threadId === "foreign" ? "other" : "pr" },
    comments: { nodes: after === "empty" ? null : nodes, pageInfo },
  };
  if (after === "malformed") delete thread.comments.pageInfo;
  return { data: {
    viewer: { login: " Viewer " }, repository: threadId === "noRepo" ? null : { pullRequest: { id: "pr" } },
    node: threadId === "other" ? { __typename: "Issue" } : threadId === "gone" ? null : thread,
  } };
}

export async function threadCommentCases({ capture, fault, c, block, seen, calls, session, db }) {
  const ref = { number: 730, cursor: "start", threadId: "thread" };
  const read = (label, patch = {}) => capture("comment page " + label, { ...ref, ...patch }, "threadComments");
  const first = await read("first", { threadId: " thread ", cursor: " start " });
  assert.equal(first.value.hiddenCount, 1);
  assert.equal(first.value.nextCursor, "next");
  assert.deepEqual(first.value.comments[0].reactions[1], {
    content: "thumbs-up", count: 3, actors: ["second", "second"], viewerHasReacted: false,
  });
  await read("repeat");
  for (const cursor of ["last", "emptyCursor", "empty", "blankId", "malformed"])
    await read(cursor, { cursor });
  for (const threadId of ["foreign", "other", "gone", "noRepo", " "])
    await read("thread " + threadId, { threadId });
  await read("missing cursor", { cursor: undefined });
  await read("bad account", { host: "github.com", expectedAccountId: "wrong" });
  await read("missing project", { projectId: "missing" });
  for (const mode of ["graph", "missingRoot", "invalidType"]) {
    fault("ReviewThreadComments", mode);
    await read(mode);
  }
  fault("", "");
  const input = { ...ref, projectId: "local", repository: "Org/Repo" };
  const call = () => c.call("pullRequests.threadComments", input);
  await block("ReviewThreadComments", async (entered, release) => {
    const before = calls.length;
    const a = call();
    await entered;
    const b = call();
    await until(() => calls.length >= before + 2, "two thread comment reads");
    release();
    const result = await Promise.all([a, b]);
    assert.deepEqual(result[1], result[0]);
    seen["comment page concurrent"] = { result: result[0], calls: calls.slice(before) };
  });
  await block("ReviewThreadComments", async (entered, release) => {
    const stream = c.stream("pullRequests.threadComments", input);
    await entered;
    stream.stop();
    await until(() => stream.exit(), "comment pagination interrupt");
    seen["comment page interrupted"] = stream.exit().cause[0]._tag;
    release();
  });
  const { scopes } = db.prepare("SELECT scopes FROM auth_sessions WHERE revoked_at IS NULL LIMIT 1").get();
  db.exec("UPDATE auth_sessions SET scopes='[]'");
  try {
    const denied = await firstFrame(session, "pullRequests.threadComments", input);
    assert.equal(denied.cause[0].error.requiredPermission, "orchestration:read");
    seen["comment page scope"] = denied;
  } finally {
    db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
  }
}
