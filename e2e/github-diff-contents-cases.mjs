import assert from "node:assert/strict";
import { connect, firstFrame } from "./server-fixture.mjs";

const head = "abc12345".repeat(5);
const base = "a".repeat(40);
const mergeBase = "c".repeat(40);
const prPath = "/repos/Org/Repo/pulls/";
const commitPath = "/repos/Org/Repo/commits/" + head;

export function diffContentsResponse(scenario, req, res) {
  if (!scenario) return false;
  const raw = req.headers.accept === "application/vnd.github.raw+json";
  const send = (value, code = 200) => {
    res.writeHead(code, {
      "content-type": raw ? "application/octet-stream" : "application/json",
    });
    res.end(raw ? value : JSON.stringify(value));
    return true;
  };
  if (
    (req.url === commitPath ||
      [prPath + "7800", prPath + "7801"].includes(req.url)) &&
    req.headers.accept === "application/vnd.github+json"
  ) {
    if (scenario === "bad revisions")
      return send({ head: { sha: head }, base: { sha: 123 } });
    const parents = scenario.startsWith("root commit") ? [] : [{ sha: base }];
    return send(
      req.url === commitPath
        ? { sha: head, parents }
        : { base: { sha: base }, head: { sha: head } },
    );
  }
  if (req.url === prPath + "7801/files?per_page=30&page=2")
    return send([
      {
        filename: " dir/new name ",
        previous_filename: "dir/old & #",
        status: "renamed",
      },
    ]);
  if (req.url.startsWith("/repos/Org/Repo/compare/")) {
    if (scenario === "compare failed") return send({ message: "missing" }, 404);
    return send(
      scenario === "bad merge base"
        ? {}
        : { merge_base_commit: { sha: mergeBase } },
    );
  }
  if (raw && req.url.startsWith("/repos/Org/Repo/contents/")) {
    if (scenario === "binary") return send(Buffer.from([0x61, 0, 0x62]));
    if (scenario === "invalid utf8") return send(Buffer.from([0xff]));
    if (scenario === "large") return send("a".repeat((1 << 20) + 1));
    if (scenario === "BOM") return send("\uFEFF\u4e2d\u6587\r\n");
    if (scenario === "missing contents") return send("missing", 404);
    return send("side from " + req.url);
  }
  return false;
}

export async function diffContentsCases({
  session,
  db,
  calls,
  seen,
  set,
  setActivity,
}) {
  const client = await connect(session);
  const ref = {
    projectId: "local",
    repository: "Org/Repo",
    number: 7800,
    changeType: "change",
    oldPath: "a\tb",
    newPath: "a\tb",
  };
  const read = async (label, fields = {}, scenario = label) => {
    set(scenario);
    const from = calls.length;
    const result = await client.call("pullRequests.diffFileContents", {
      ...ref,
      ...fields,
    });
    seen["file contents " + label] = {
      result,
      requests: calls
        .slice(from)
        .map(([op, token]) => [op, token])
        .sort(([a], [b]) => a.localeCompare(b)),
    };
    return result;
  };
  try {
    const denied = await read("outside PR", { newPath: "absent" });
    assert.equal(denied.cause[0].error.reason, "not-found");
    assert.ok(
      seen["file contents outside PR"].requests.every(
        ([op]) => !op.includes("/contents/"),
      ),
    );
    await read("missing old side", { oldPath: "other" });
    const both = await read("both");
    assert.ok(both.value.oldContents.endsWith(mergeBase));
    assert.ok(both.value.newContents.endsWith(head));
    for (const label of ["compare failed", "bad revisions", "bad merge base"])
      await read(label);
    await read("deleted", {
      changeType: "deleted",
      oldPath: "gone",
      newPath: "gone",
    });
    for (const label of [
      "new",
      "binary",
      "invalid utf8",
      "large",
      "BOM",
      "missing contents",
    ])
      await read(label, { changeType: "new" });
    const moved = {
      number: 7801,
      changeType: "rename-changed",
      oldPath: "dir/old & #",
      newPath: " dir/new name ",
    };
    const renamed = await read("later page rename", moved);
    assert.equal(renamed._tag, "Success", JSON.stringify(renamed));
    await read("wrong rename pair", { ...moved, oldPath: " dir/new name " });
    await read("rename reread", { ...moved, changeType: "rename-pure" });
    await read("pinned active account", {
      host: "github.com",
      expectedAccountId: "1",
    });
    await read("account mismatch", {
      host: "github.com",
      expectedAccountId: "wrong",
    });
    setActivity("rich");
    const commit = {
      commit: head.slice(0, 9).toUpperCase(),
      oldPath: "new",
      newPath: "new",
    };
    await read("commit first parent", commit);
    await read("root commit new", { ...commit, changeType: "new" });
    await read("root commit modified", commit);
    await read("commit outside PR", { ...commit, commit: "1234567" });
    const invalid = await read("invalid kind", { changeType: "moved" });
    assert.equal(invalid._tag, "Failure");
    db.exec("UPDATE auth_sessions SET scopes='[]'");
    const deniedScope = await firstFrame(
      session,
      "pullRequests.diffFileContents",
      ref,
    );
    assert.equal(
      deniedScope.cause[0].error.requiredPermission,
      "orchestration:read",
    );
    seen["file contents scope"] = deniedScope;
  } finally {
    client.close();
    set("");
    setActivity("");
  }
}
