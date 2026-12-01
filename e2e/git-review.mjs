// Exercise the Changes panel against independently populated repositories.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import {
  mkdtemp,
  mkdir,
  readFile,
  realpath,
  rm,
  symlink,
  truncate,
  writeFile,
} from "node:fs/promises";
import os from "node:os";
import { setTimeout as delay } from "node:timers/promises";
import { pathToFileURL } from "node:url";
import path from "node:path";
import { connect, firstFrame, until, withServer } from "./server-fixture.mjs";

if (process.platform === "darwin")
  process.env.PATH = "/usr/bin:/bin:" + process.env.PATH;
const digest = (data) => createHash("sha256").update(data).digest("hex");

async function exercise(binary) {
  const dir = await realpath(
    await mkdtemp(path.join(os.tmpdir(), "t3go-review-")),
  );
  const base = path.join(dir, "server"),
    repo = path.join(base, "repo"),
    outside = path.join(dir, "external");
  const git = (args, input, cwd = repo) =>
    execFileSync("git", ["-C", cwd, ...args], {
      input,
      encoding: "utf8",
      stdio: ["pipe", "pipe", "pipe"],
    }).trimEnd();
  const write = (name, data) => writeFile(path.join(repo, name), data);
  const checkpoint = () => readFile(path.join(repo, ".git/index")).then(digest);
  Object.assign(process.env, {
    GIT_CONFIG_GLOBAL: path.join(dir, "gitconfig"),
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_AUTHOR_DATE: "2004-05-01T08:00:00+03:00",
    GIT_COMMITTER_DATE: "2004-05-01T08:00:00+03:00",
    GIT_ALLOW_PROTOCOL: "file",
  });
  const results = [];
  function capture(label, value) {
    const reduced = JSON.stringify(value, (_, v) =>
      typeof v === "string" && v.length > 4096
        ? { size: v.length, sha256: digest(v) }
        : v,
    );
    results.push([label, JSON.parse(reduced.replaceAll(dir, "<fixture>"))]);
  }
  let firstSha, secondSha, emptyTree;
  try {
    for (const d of [repo, outside, path.join(repo, "sub")])
      await mkdir(d, { recursive: true });
    await writeFile(
      process.env.GIT_CONFIG_GLOBAL,
      "[init]\n defaultBranch = main\n[user]\n name = Sample\n email = sample@localhost\n",
    );
    await withServer(binary, base, async (db, _, conn) => {
      const call = (m, p) =>
        firstFrame(conn, "review." + m, { cwd: repo, ...p });
      const check = async (m, p = {}, expect = "Success", label) => {
        const out = await call(m, p);
        assert.equal(
          out._tag,
          expect,
          JSON.stringify({ m, p, out }).slice(0, 1500),
        );
        const v = structuredClone(out);
        if (v.value?.generatedAt) {
          assert.equal(
            new Date(v.value.generatedAt).toISOString(),
            v.value.generatedAt,
          );
          v.value.generatedAt = "<time>";
        }
        if (v.value?.completionToken) {
          assert.match(v.value.completionToken, /^[a-f\d-]{36}$/);
          v.value.completionToken = "<token>";
        }
        capture(
          label ??
            m +
              " " +
              JSON.stringify({
                ...p,
                ...(p.completionToken && { completionToken: "<token>" }),
              }).replaceAll(dir, "<fixture>"),
          v,
        );
        return out.value;
      };
      const preview = (p, e, l) => check("getDiffPreview", p, e, l);
      const commits = (p, e, l) => check("getBranchCommits", p, e, l);
      const contents = (file, p = {}, e) =>
        check(
          "getDiffFileContents",
          {
            sourceKind: "working-tree",
            changeType: "change",
            baseRef: "HEAD",
            headRef: null,
            oldPath: file,
            newPath: file,
            ...p,
          },
          e,
        );
      await commits();
      await preview();
      await contents("readme", {}, "Failure");
      await commits({ cwd: outside }, "Failure");
      await preview({ cwd: outside }, "Failure");
      await contents("readme", { cwd: outside }, "Failure");
      for (const p of [
        { mergeBase: "main" },
        { ignoreWhitespace: null },
        { sourceKind: "commit" },
        { trackedOnly: 0 },
        { file: { path: "", previousPath: null, sourceKind: "working-tree" } },
        { file: null },
      ])
        await preview(p, "Failure");
      git(["init", "-q"]);
      await commits();
      await preview();
      await write("hello.txt", "one\ntwo\n");
      await write("move", "renamed\n");
      await write("rm", "gone\n");
      await write("bin", Buffer.from([1, 0, 2]));
      await write("gb", Buffer.from([0xc4, 0xe3, 0xba, 0xc3, 10]));
      await write(".gitattributes", "ident.txt ident\n");
      await write("ident.txt", "$Id$\n");
      await preview();
      await preview({ trackedOnly: true, metadataOnly: true });
      await contents("hello.txt", { changeType: "new" });
      git(["add", "."]);
      git(["commit", "-qm", "root"]);
      firstSha = git(["rev-parse", "HEAD"]);
      emptyTree = git(["hash-object", "-t", "tree", "--stdin"], "");
      await commits();
      await preview({ commitSha: firstSha });
      await preview({ commitSha: firstSha, metadataOnly: true });
      await contents("hello.txt", {
        sourceKind: "commit",
        changeType: "new",
        baseRef: emptyTree,
        headRef: firstSha,
      });
      git(["switch", "-qc", "feature"]);
      await write("hello.txt", "one\nnew\n");
      git(["mv", "move", "move&<"]);
      git(["rm", "rm"]);
      git(["add", "hello.txt"]);
      git(["commit", "-qm", "feat 🙂"]);
      secondSha = git(["rev-parse", "HEAD"]);
      await commits();
      await commits({ baseRef: "main" });
      await commits({ baseRef: "missing" }, "Failure");
      await preview();
      await preview({
        cwd: path.join(repo, "sub"),
        sourceKind: "branch-range",
      });
      await preview({ commitSha: secondSha.toUpperCase() });
      await preview({
        commitSha: secondSha,
        metadataOnly: true,
        file: {
          path: "move&<",
          previousPath: "move",
          sourceKind: "commit",
          changeType: "rename-pure",
        },
      });
      await contents("move", {
        sourceKind: "commit",
        changeType: "rename-pure",
        newPath: "move&<",
        baseRef: firstSha,
        headRef: secondSha,
      });
      await contents("rm", {
        sourceKind: "commit",
        changeType: "deleted",
        baseRef: firstSha,
        headRef: secondSha,
      });
      await contents(
        "hello.txt",
        { sourceKind: "commit", baseRef: "HEAD", headRef: secondSha },
        "Failure",
      );
      await contents(
        "hello.txt",
        { sourceKind: "commit", headRef: null },
        "Failure",
      );
      await preview({ commitSha: "unknown" }, "Failure");
      await preview({ baseRef: "missing" }, "Failure");
      await preview(
        {
          sourceKind: "branch-range",
          file: {
            sourceKind: "working-tree",
            path: "hello.txt",
            previousPath: null,
          },
        },
        "Failure",
      );
      await write("hello.txt", "one \nnew\nunsaved 🙂\n");
      await write("ident.txt", "$Id: payload $\n");
      const prior = await checkpoint();
      const tracked = await preview({ trackedOnly: true, metadataOnly: true });
      const complete = await preview({
        completionToken: tracked.completionToken,
        metadataOnly: true,
      });
      assert(!complete.incomplete);
      const original = await preview({
        trackedOnly: true,
        sourceKind: "working-tree",
      });
      await write("hello.txt", "changed after token\n");
      await preview({
        file: {
          path: "hello.txt",
          previousPath: null,
          sourceKind: "working-tree",
        },
        completionToken: original.completionToken,
      });
      const reused = await preview({
        sourceKind: "working-tree",
        completionToken: original.completionToken,
      });
      assert.deepEqual(reused.sources, original.sources);
      const fresh = await preview({
        sourceKind: "working-tree",
        completionToken: original.completionToken,
      });
      assert.notEqual(fresh.sources[0].diffHash, original.sources[0].diffHash);
      await write("hello.txt", "one \nnew\nunsaved 🙂\n");
      await write("added<>&", "mixed\n");
      await write(
        "gb",
        Buffer.from([0xc4, 0xe3, 0xba, 0xc3, 10, 0xca, 0xc0, 0xbd, 0xe7, 10]),
      );
      await contents("gb");
      await contents("ident.txt");
      await contents("added<>&", { changeType: "new" });
      await preview({ metadataOnly: true });
      await preview({ ignoreWhitespace: true });
      await preview({ sourceKind: "working-tree" });
      await preview({
        file: {
          sourceKind: "working-tree",
          path: "added<>&",
          previousPath: null,
          changeType: "new",
        },
      });
      await preview({
        file: {
          sourceKind: "branch-range",
          path: "hello.txt",
          previousPath: null,
        },
        mergeBase: firstSha,
      });
      await contents("hello.txt", {
        sourceKind: "branch-range",
        baseRef: "main",
      });
      await contents("bin", { changeType: "new" }, "Failure");
      await contents("bin", { changeType: "deleted" }, "Failure");
      await contents("sub", { changeType: "new" }, "Failure");
      await contents("absent", { changeType: "new" }, "Failure");
      await symlink("hello.txt", path.join(repo, "alias"));
      await contents("alias", { changeType: "new" });
      const again = await preview({ trackedOnly: true });
      await preview({ completionToken: again.completionToken });
      await preview({ completionToken: again.completionToken });
      assert.equal(
        await checkpoint(),
        prior,
        "a preview modified the real index",
      );
      capture("index unchanged", true);
      await write("large", "x".repeat(190000));
      const patch = await preview({ sourceKind: "working-tree" });
      assert.equal(patch.sources[0].truncated, true);
      await preview({
        file: { path: "large", previousPath: null, sourceKind: "working-tree" },
      });
      await write("large", "x".repeat(1048577));
      await contents("large", { changeType: "new" }, "Failure");
      await rm(path.join(repo, "large"));
      const orig = db.prepare("SELECT scopes FROM auth_sessions").get().scopes;
      db.prepare("UPDATE auth_sessions SET scopes=?").run(
        '["orchestration:read"]',
      );
      await commits({}, "Failure");
      await preview({}, "Failure");
      await contents("hello.txt", {}, "Failure");
      db.prepare("UPDATE auth_sessions SET scopes=?").run(
        '["filesystem:read"]',
      );
      await commits();
      await preview({ metadataOnly: true });
      await contents("hello.txt");
      db.prepare("UPDATE auth_sessions SET scopes=?").run(orig);
      git(["init", "-q"], undefined, outside);
      const created = await firstFrame(conn, "projects.mutate", {
        type: "project.create",
        commandId: "create-external",
        projectId: "external",
        title: "External",
        workspaceRoot: outside,
      });
      assert.equal(created._tag, "Success");
      await commits({ cwd: outside });
      await preview({ cwd: outside });
      const parallel = await Promise.all(
        Array.from({ length: 4 }, () =>
          call("getDiffPreview", { metadataOnly: true }),
        ),
      );
      for (const p of parallel) {
        assert.equal(p._tag, "Success");
        assert.deepEqual(p.value.sources, parallel[0].value.sources);
      }
      capture("parallel metadata", parallel[0].value.sources);
      await write("oversize", "");
      await truncate(path.join(repo, "oversize"), (256 << 20) + 1);
      const capped = await preview({
        metadataOnly: true,
        sourceKind: "working-tree",
      });
      assert.equal(capped.sources[0].truncated, true);
      assert.equal(capped.sources[0].files, undefined);
      assert(capped.sources[0].diff.includes("added<>&"));
      await rm(path.join(repo, "oversize"));
      git(["update-index", "--split-index"]);
      const split = await checkpoint();
      await preview({ metadataOnly: true });
      await preview({ sourceKind: "working-tree" });
      assert.equal(await checkpoint(), split);
      capture("split index unchanged", true);
      git(["rm", "move&<"]);
      await write("move&<", "recreated\n");
      const staged = await preview({
        metadataOnly: true,
        sourceKind: "working-tree",
      });
      assert.equal(
        staged.sources[0].files.find((f) => f.path === "move&<").changeType,
        "deleted",
      );
      await preview({
        file: {
          path: "move&<",
          previousPath: null,
          sourceKind: "working-tree",
          changeType: "deleted",
        },
      });
      const shallow = path.join(base, "shallow");
      git(
        [
          "clone",
          "-q",
          "--depth=1",
          "--branch",
          "feature",
          pathToFileURL(repo).href,
          shallow,
        ],
        undefined,
        base,
      );
      await preview({ cwd: shallow, commitSha: secondSha }, "Failure");
      await contents(
        "hello.txt",
        {
          cwd: shallow,
          sourceKind: "commit",
          baseRef: firstSha,
          headRef: secondSha,
        },
        "Failure",
      );
      git(["branch", "baseline", firstSha]);
      git(["config", "branch.feature.gh-merge-base", "baseline"]);
      const legacy = await preview({
        sourceKind: "branch-range",
        metadataOnly: true,
      });
      assert.equal(legacy.sources[0].baseRef, "baseline");
      git(["remote", "add", "peer", pathToFileURL(repo).href]);
      git(["update-ref", "refs/remotes/peer/stable", firstSha]);
      git([
        "config",
        "branch.feature.t3-merge-base-ref",
        "refs/remotes/peer/stable",
      ]);
      const pinned = await preview({
        sourceKind: "branch-range",
        metadataOnly: true,
      });
      assert.equal(pinned.sources[0].baseRef, "peer/stable");
      await commits({ baseRef: "peer/stable" });
      git(["branch", "peer/stable", secondSha]);
      await commits({ baseRef: "peer/stable" });
      await commits({ baseRef: "refs/heads/peer/stable" });
      const budgetRepo = path.join(base, "budget");
      await mkdir(budgetRepo);
      git(["init", "-q"], undefined, budgetRepo);
      await writeFile(path.join(budgetRepo, "tracked"), "initial\n");
      git(["add", "tracked"], undefined, budgetRepo);
      git(["commit", "-qm", "base"], undefined, budgetRepo);
      const readBudget = (p, e, l) =>
        preview({ cwd: budgetRepo, sourceKind: "working-tree", ...p }, e, l);

      await writeFile(path.join(budgetRepo, "tracked"), "new\n");
      const oldest = await readBudget({ trackedOnly: true });
      await writeFile(path.join(budgetRepo, "tracked"), "another\n");
      for (let i = 0; i < 16; i++)
        assert(
          (
            await call("getDiffPreview", {
              cwd: budgetRepo,
              sourceKind: "working-tree",
              trackedOnly: true,
            })
          ).value.completionToken,
        );
      const evicted = await readBudget({
        completionToken: oldest.completionToken,
      });
      assert.notEqual(evicted.sources[0].diffHash, oldest.sources[0].diffHash);
      const ttl = await readBudget({ trackedOnly: true });
      const ttlAt = Date.now();
      await writeFile(path.join(budgetRepo, "tracked"), "after TTL\n");
      const files = path.join(budgetRepo, "batch");
      await mkdir(files);
      for (let i = 0; i < 5001; i += 100)
        await Promise.all(
          Array.from({ length: Math.min(100, 5001 - i) }, (_, j) =>
            writeFile(path.join(files, "entry-" + (i + j)), ""),
          ),
        );
      const limited = await readBudget({ metadataOnly: true });
      assert.equal(limited.sources[0].truncated, true);
      assert.equal(limited.sources[0].files, undefined);
      const socket = await connect(conn);
      try {
        const req = socket.stream("review.getDiffPreview", { cwd: budgetRepo });
        req.stop();
        const [exit, read] = await Promise.all([
          until(req.exit, "cancel review"),
          socket.call("review.getBranchCommits", { cwd: budgetRepo }),
        ]);
        assert.equal(read._tag, "Success");
        capture(
          "interrupt while another request continues",
          exit.cause.map((c) => c._tag),
        );
      } finally {
        socket.close();
      }
      await rm(files, { recursive: true });
      await commits({ cwd: path.join(repo, "hello.txt", "sub") }, "Failure");
      const stream = [];
      for (let i = 0; i < 103; i++) {
        const subject = i === 102 ? "a".repeat(299) + "🙂end" : "version " + i;
        stream.push(
          "commit refs/heads/long",
          "committer Sample <sample@localhost> 1083387600 +0300",
          "data " + Buffer.byteLength(subject),
          subject,
          ...(i === 0 ? ["from " + firstSha] : []),
          "",
        );
      }
      git(["fast-import", "--quiet"], stream.join("\n") + "\n");
      const longCheckout = path.join(base, "long");
      git(["worktree", "add", "-q", longCheckout, "long"]);
      const log = await commits({ cwd: longCheckout, baseRef: "main" });
      assert.equal(log.commits.length, 100);
      assert.equal(log.commits[0].subject.length, 299);
      assert.equal(log.truncated, true);
      await delay(Math.max(0, ttlAt + 30300 - Date.now()));
      const expired = await readBudget({
        completionToken: ttl.completionToken,
      });
      assert.notEqual(expired.sources[0].diffHash, ttl.sources[0].diffHash);

      git(
        ["commit", "--allow-empty", "--cleanup=verbatim", "-F", "-"],
        "s".repeat(140000),
        longCheckout,
      );
      await commits(
        { cwd: longCheckout, baseRef: "main" },
        "Failure",
        "oversized commit subject",
      );
      const merge = git([
        "commit-tree",
        git(["rev-parse", "HEAD^{tree}"]),
        "-p",
        firstSha,
        "-p",
        secondSha,
        "-m",
        "merge",
      ]);
      const merged = await preview({ commitSha: merge });
      assert.equal(merged.sources[0].baseRef, firstSha);
      const shaRepo = path.join(base, "sha256");
      git(["init", "-q", "--object-format=sha256", shaRepo], undefined, base);
      await writeFile(path.join(shaRepo, "sample"), "sha256 contents\n");
      git(["add", "sample"], undefined, shaRepo);
      git(["commit", "-qm", "first"], undefined, shaRepo);
      const full = git(["rev-parse", "HEAD"], undefined, shaRepo);
      const shaResult = await preview({ cwd: shaRepo, commitSha: full });
      assert.equal(shaResult.sources[0].baseRef.length, 64);
      await contents("sample", {
        cwd: shaRepo,
        sourceKind: "commit",
        changeType: "new",
        headRef: full,
        baseRef: shaResult.sources[0].baseRef,
      });
    });
    await withServer(binary, base, async (_, __, conn) => {
      const out = await firstFrame(conn, "review.getDiffPreview", {
        cwd: repo,
        commitSha: secondSha,
        metadataOnly: true,
      });
      assert.equal(out._tag, "Success");
      capture("restart commit preview", out.value.sources);
    });
    return results;
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}
const [released, native] = process.argv.slice(2);
assert(released && native);
const expected = await exercise(path.resolve(released)),
  actual = await exercise(path.resolve(native));
assert.equal(actual.length, expected.length);
for (let i = 0; i < expected.length; i++)
  assert.deepEqual(actual[i], expected[i], expected[i][0]);
console.log(`${actual.length} review RPC and repository observations matched`);
