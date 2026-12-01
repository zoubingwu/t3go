import assert from "node:assert/strict";

export async function mcpRespondCases(request, actions, calls, seen, fault) {
  const ref = { number: 713 };
  const thread = { ...ref, reviewThreadId: "  PullRequestReviewThread:ok " };
  const respond = async (label, args) => {
    const start = calls.length;
    const result = await request("pull_request_respond", args);
    const requests = calls
      .slice(start)
      .filter(([op]) => op !== "PullRequestsByHead");
    seen["mcp PR respond " + label] = { result, requests };
    return result;
  };
  actions.setState({
    permission: "WRITE",
    update: true,
    auto: true,
    queue: false,
    status: "BLOCKED",
  });
  try {
    await respond("empty", {});
    await respond("only resolved", { resolved: true });
    await respond("resolved without thread", { body: "text", resolved: false });
    await respond("invalid inputs", {
      number: 0,
      body: " ",
      resolved: "no",
      reviewThreadId: " ",
    });
    await respond("unknown branch", { body: "text" });
    await respond("comment", { ...ref, body: "  comment  " });
    await respond("reply", { ...thread, body: "  reply  " });
    await respond("resolve", { ...thread, resolved: true });
    await respond("reopen", { ...thread, resolved: false });
    const both = await respond("reply and resolve", {
      ...thread,
      body: "done",
      resolved: true,
    });
    assert.equal(both.structuredContent?.replied, true);
    assert.equal(both.structuredContent?.resolved, true);
    await respond("wrong PR", {
      ...ref,
      reviewThreadId: "PullRequestReviewThread:foreign",
      body: "test",
      resolved: true,
    });
    fault("ResolveReviewThread", "graph");
    const partial = await respond("reply succeeded before resolution failed", {
      ...thread,
      body: "posted",
      resolved: true,
    });
    assert.match(partial.content[0].text, /Retry without body\./);
    fault("", "");
    const retried = await respond("retry only resolution", {
      ...thread,
      resolved: true,
    });
    assert.equal(retried.structuredContent?.replied, false);
    assert.equal(retried.structuredContent?.resolved, true);
  } finally {
    fault("", "");
    actions.setState(undefined);
  }
}
