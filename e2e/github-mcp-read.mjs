import assert from "node:assert/strict";

export async function mcpReadCases(request, seen, setScenario) {
  const read = async (label, args) => {
    const result = await request("pull_request_read", args);
    seen["mcp PR read " + label] = result;
    return result;
  };
  try {
    setScenario("rich");
    const named = { number: 7800 };
    await read("default", {});
    const basic = await read("summary", named);
    assert.equal(basic.structuredContent.number, 7800);
    const checks = await read("nonempty checks", {
      number: 7371,
      include: ["body", "checks"],
    });
    assert.ok(checks.structuredContent.checkRuns.length > 0);
    const all = await read("all sections", {
      ...named,
      include: ["body", "checks", "threads", "comments", "diff"],
      includeResolved: true,
    });
    assert.equal(all.structuredContent.conversation.reviewThreads.length, 2);
    assert.ok(all.structuredContent.diff.patch.includes("diff --git"));
    await read("unresolved", { ...named, include: ["threads"] });
    const page = await read("paged diff", { number: 7801, include: ["diff"] });
    const cursor = page.structuredContent.diff.nextCursor;
    assert.equal(typeof cursor, "string");
    await read("continue diff", {
      number: 7801,
      include: ["comments"],
      cursor,
    });
    await read("invalid cursor", { cursor: "!" });
    await read("invalid sections", {
      include: ["bad"],
      includeResolved: "yes",
      number: 0,
    });
    await read("include type", { include: false });
    await read("unlinked", { environmentId: "missing" });
    await read("invalid repository", { number: 1, repository: "x/y/z" });
    setScenario("mcp long comments");
    const long = { number: 7411, include: ["comments"] };
    const first = await read("large comments", long);
    const next = first.structuredContent.conversation.nextCursor;
    assert.equal(typeof next, "string");
    await read("continue comments", {
      ...long,
      include: ["body"],
      cursor: next,
    });
    setScenario("thread failure");
    await read("partial conversation", {
      number: 7412,
      include: ["threads", "comments"],
    });
  } finally {
    setScenario("");
  }
}
