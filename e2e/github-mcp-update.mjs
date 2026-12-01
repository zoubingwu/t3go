import assert from "node:assert/strict";

export async function mcpUpdateCases(request, actions, calls, seen) {
  const writable = {
    permission: "WRITE",
    update: true,
    auto: true,
    queue: false,
    status: "BLOCKED",
  };
  const update = async (label, args, state = writable) => {
    actions.setState(state);
    const start = calls.length;
    const result = await request("pull_request_update", args);
    const requests = calls
      .slice(start)
      .filter(([op]) => op !== "PullRequestsByHead");
    seen["mcp PR update " + label] = { result, requests };
    return result;
  };
  try {
    await update("nothing", {});
    await update("optional nulls", { body: null, ready: null, state: null });
    await update("no branch", { title: "new" });
    await update("invalid inputs", {
      number: -1,
      title: " ",
      body: 4,
      state: 1,
      ready: "no",
      addLabels: ["", null, 9],
      removeLabels: [],
      requestReviewers: Array(26).fill("x"),
    });
    await update("missing environment", {
      environmentId: "missing",
      ready: false,
    });
    const all = await update("ordered changes", {
      number: 713,
      title: "  new title ",
      body: "   body  \n",
      addLabels: [" feature ", "fix"],
      removeLabels: [" old "],
      requestReviewers: [" ExTrA ", "reader"],
      ready: true,
      state: "closed",
    });
    assert.equal(all.structuredContent?.number, 713, JSON.stringify(all));
    await update("clear body", { number: 713, body: "" });
    await update("draft and reopen", {
      number: 713,
      ready: false,
      state: "open",
    });
    const mismatch = await update("reviewer not found", {
      number: 713,
      requestReviewers: ["reader", "absent"],
      state: "closed",
    });
    assert.equal(mismatch.isError, true);
    const partial = await update("partial label failure", {
      number: 713,
      title: "committed",
      removeLabels: ["one", "fail", "later"],
      ready: true,
    });
    assert.equal(partial.isError, true);
    await update(
      "triage cannot request review",
      { number: 713, requestReviewers: ["reader"] },
      {
        ...writable,
        permission: "TRIAGE",
        update: false,
      },
    );
  } finally {
    actions.setState(undefined);
  }
}
