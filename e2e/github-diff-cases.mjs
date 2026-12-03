import assert from "node:assert/strict";

const sha = "abc12345".repeat(5);
const section =
  'diff --git "a/a\\tb" "b/a\\tb"\n--- "a/a\\tb"\n+++ "b/a\\tb"\n@@ -1 +1 @@\n-x\n+' +
  "z".repeat(2400) +
  "\n";
const patch =
  section +
  "diff --git a/gone b/gone\ndeleted file mode 100644\n--- a/gone\n+++ /dev/null\n@@ -1 +0,0 @@\n-before\n";
const rows = [
  { filename: "new", status: " added ", patch: "@@ -0,0 +1 @@\n+new" },
  { filename: "gone", status: "removed", deletions: 3 },
  {
    filename: "same",
    status: "renamed",
    previous_filename: "old",
    additions: 0,
  },
  {
    filename: 'renamed\t"\u4e2d"',
    status: "renamed",
    previous_filename: "a\nb",
    patch: "@@ -1 +1 @@\n-x\n+y\n",
  },
  { filename: "binary", status: "modified" },
  { filename: "bad", patch: true },
  ...Array(24).fill(null),
];

export function diffResponse(req, res) {
  const m =
    /^\/repos\/Org\/Repo\/(?:pulls\/(780[0-9])|commits\/([a-f0-9]{40}))(.*)$/.exec(
      req.url,
    );
  if (!m) return false;
  const [, id, commit, query] = m;
  if (commit && (commit !== sha || (query && !query.startsWith("?per_page="))))
    return false;
  const diff = req.headers.accept === "application/vnd.github.diff";
  const code =
    id === "7802" || (id === "7801" && diff) ? 406 : id === "7806" ? 404 : 200;
  const send = (body) => {
    res.writeHead(code, {
      "content-type": diff ? "application/vnd.github.diff" : "application/json",
    });
    res.end(body);
    return true;
  };
  if (code !== 200)
    return send(
      JSON.stringify({ message: query ? "files failed" : "raw failed" }),
    );
  if (diff && id === "7809")
    return send(
      section +
        "diff --git a/emoji b/emoji\n@@ -1 +1 @@\n-" +
        "a".repeat(999) +
        "🎨old\n+" +
        "b".repeat(999) +
        "🍎new\n",
    );
  if (diff && id === "7808") return send("x".repeat((32 << 20) + 1));
  if (commit && query.endsWith("page=3")) return send('{"files":false}');
  if (commit && query.endsWith("page=4")) return send("null");
  if (commit && query.endsWith("page=5")) return send('{"files":null}');
  if (diff) return send(id === "7803" ? "x".repeat((8 << 20) + 1) : patch);
  if (id === "7804") return send("!");
  if (id === "7805") return send("{}");
  if (id === "7807") return send(" ".repeat((8 << 20) + 1));
  const files = query.endsWith("page=1") ? rows : [];
  return send(JSON.stringify(commit ? { files } : files));
}

export async function diffCases({ session, db, calls, seen, setActivity }) {
  const read = async (
    label,
    extra,
    cookie = session.cookie,
    media = "application/json",
  ) => {
    const at = calls.length;
    const res = await fetch(session.base + "/api/pull-requests/diff", {
      method: "POST",
      headers: { cookie, "content-type": media },
      body: JSON.stringify({
        projectId: "local",
        repository: "Org/Repo",
        number: 7800,
        ...extra,
      }),
    });
    const raw = await res.text();
    const body = raw && res.status !== 415 ? JSON.parse(raw) : raw || null;
    if (body?.traceId) body.traceId = "<trace>";
    const requests = calls.slice(at).map(([op, token]) => [op, token]);
    requests.sort(([a], [b]) => a.localeCompare(b));
    seen["diff " + label] = { status: res.status, body, requests };
    return body;
  };
  assert.equal((await read("whole patch", {})).patch, patch);
  await read("warm", {});
  assert.equal(seen["diff warm"].requests.length, 0);
  await read("single file and long line", { path: "a\tb", cursor: "invalid" });
  await read("deleted file", { path: "gone" });
  await read("missing file", { path: "other" });
  await read("invalid cursor", { cursor: "01" });
  await read("large cursor", { cursor: "10000000" });
  await read("invalid body", { path: " " });
  await read(
    "unsupported media",
    {},
    session.cookie,
    "text/plain; charset=UTF-8",
  );
  await read(
    "media with parameters",
    {},
    session.cookie,
    "APPLICATION/JSON; charset=utf-8",
  );
  await read("unknown project", { projectId: "missing" });
  await read("unscoped account hint", { expectedAccountId: "bad" });
  for (const [label, number, params] of [
    ["page", 7801, { cursor: "1" }],
    ["last page", 7801, { cursor: "2" }],
    ["406 fallback", 7801, {}],
    ["406 both failed", 7802, {}],
    ["over byte limit", 7803, {}],
    ["invalid JSON", 7804, { cursor: "1" }],
    ["wrong page shape", 7805, { cursor: "1" }],
    ["upstream missing", 7806, {}],
    ["oversized page", 7807, { cursor: "2" }],
    ["split Unicode hunk lines", 7809, { path: "emoji" }],
    ["oversized single file", 7808, { path: "a" }],
  ])
    await read(label, { number, ...params });
  setActivity("rich");
  await read("expanded commit", { commit: sha.slice(0, 7).toUpperCase() });
  await read("same commit", { commit: sha });
  await read("commit file", { commit: sha, path: "gone" });
  for (const cursor of ["3", "4", "5"])
    await read("commit page " + cursor, { commit: sha, cursor });
  await read("unlisted commit", { commit: "1234567" });
  setActivity("");
  await read("unauthenticated", {}, "");
  const old = db.prepare("SELECT session_id,scopes FROM auth_sessions").all();
  try {
    db.exec("UPDATE auth_sessions SET scopes='[]'");
    await read("missing scope", {});
    await read("invalid before scope", { number: -1 });
  } finally {
    for (const row of old)
      db.prepare("UPDATE auth_sessions SET scopes=? WHERE session_id=?").run(
        row.scopes,
        row.session_id,
      );
  }
}
