// Verify repository grouping and enrichment frames over paired HTTP and WebSocket clients.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import {
  mkdir,
  mkdtemp,
  readFile,
  realpath,
  rm,
  writeFile,
  symlink,
} from "node:fs/promises";
import { connect, until, withServer } from "./server-fixture.mjs";
import { createHash } from "node:crypto";
import { createRequire } from "node:module";
import path from "node:path";

async function browserGroups(auth) {
  const { chromium } = createRequire(
    path.resolve(
      process.env.T3GO_IDENTITY_BROWSER,
      "node_modules/.pnpm/node_modules/package.json",
    ),
  )("playwright");
  const browser = await chromium.launch({
    executablePath: process.env.CHROMIUM_EXECUTABLE,
  });
  try {
    const ctx = await browser.newContext({
      viewport: { width: 1600, height: 1050 },
    });
    await ctx.route("**/*", (r) =>
      new URL(r.request().url()).origin === auth.base
        ? r.continue()
        : r.abort(),
    );
    const eq = auth.cookie.indexOf("=");
    await ctx.addCookies([
      {
        name: auth.cookie.slice(0, eq),
        value: auth.cookie.slice(eq + 1),
        url: auth.base,
        httpOnly: true,
      },
    ]);
    await ctx.addInitScript(() =>
      localStorage.setItem(
        "t3code:client-settings:v1",
        JSON.stringify({
          boringSidebarEnabled: true,
          sidebarProjectGroupingMode: "repository",
        }),
      ),
    );
    const page = await ctx.newPage();
    page.setDefaultTimeout(10000);
    await page.goto(auth.base);
    const row = page.locator(
      '[data-sidebar-row="folder:github.com/person/tool"]',
    );
    await row.waitFor();
    assert.equal(await row.count(), 1);
    return await row.innerText();
  } finally {
    await browser.close();
  }
}

const github = "https://github.com/";
async function exercise(binary) {
  const root = await realpath(await mkdtemp("/tmp/t3-identity-"));
  const home = root + "/home";
  const env = {
    SHELL: root + "/bash",
    T3GO_FIXTURE_GATE: root + "/release",
    T3GO_FIXTURE_LOG: root + "/native",
    PATH: root + ":/usr/bin:/bin",
    GIT_CONFIG_GLOBAL: root + "/gitconfig",
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_ALLOW_PROTOCOL: "file",
    GH_CONFIG_DIR: root + "/ghconfig",
    GH_TOKEN: "",
    GITHUB_TOKEN: "",
    GH_ENTERPRISE_TOKEN: "",
    GITHUB_ENTERPRISE_TOKEN: "",
    GH_HOST: "github.com",
  };
  const git = (cwd, ...args) =>
    execFileSync("/usr/bin/git", ["-C", cwd, ...args], {
      env: { ...process.env, ...env },
      stdio: "pipe",
    });
  const records = [];
  function save(label, value) {
    records.push([
      label,
      JSON.parse(JSON.stringify(value).replaceAll(root, "<root>")),
    ]);
  }
  const dirs = new Map();
  async function repo(id, remotes = {}, config = {}) {
    const dir = root + "/" + id;
    dirs.set(id, dir);
    await mkdir(dir);
    git(dir, "init", "-qb", "main");
    for (const [name, url] of Object.entries(remotes))
      git(dir, "remote", "add", name, url);
    for (const [key, v] of Object.entries(config)) git(dir, "config", key, v);
    return dir;
  }
  const ref = github + "Upstream/Tool.git",
    fork = github + "Person/Tool.git";
  try {
    await mkdir(home);
    await writeFile(
      root + "/codex",
      "#!" +
        process.execPath +
        "\n" +
        (await readFile(
          new URL("./fixtures/codex-attachments.mjs", import.meta.url),
          "utf8",
        )),
      { mode: 0o755 },
    );
    await writeFile(root + "/bash", '#!/bin/sh\nexec /bin/sh -c "$2"\n', {
      mode: 0o755,
    });
    await writeFile(root + "/gh", "#!/bin/sh\nexit 1\n", { mode: 0o755 });
    await writeFile(
      root + "/ssh",
      '#!/bin/sh\n[ "$1" = "-G" ] && echo "hostname github.com"\n',
      { mode: 0o755 },
    );
    const main = await repo("main", { origin: fork, upstream: ref });
    git(
      main,
      "-c",
      "user.name=Fixture",
      "-c",
      "user.email=fixture@example.test",
      "commit",
      "--allow-empty",
      "-qm",
      "seed",
    );
    const wt = root + "/worktree";
    git(main, "worktree", "add", "-qb", "second", wt);
    dirs.set("worktree", wt);
    await mkdir(main + "/sub");
    dirs.set("sub", main + "/sub");
    await symlink(main, root + "/alias");
    dirs.set("alias", root + "/alias");
    await repo("creds", {
      origin:
        "https://fixture:private@github.com/Mixed/%54ool.git?token=secret#frag",
    });
    await repo(
      "mirror",
      { origin: ref },
      { ["url." + root + "/offline.insteadOf"]: github },
    );
    await repo(
      "shorthand",
      { origin: "shortcut:Space/Tool.git" },
      { ["url." + github + ".insteadOf"]: "shortcut:" },
    );
    await repo("suffix", { origin: github + "Org/Tool.git.git" });
    await repo(
      "marked",
      { origin: fork, upstream: ref },
      { "remote.origin.gh-resolved": "base" },
    );
    await repo(
      "parent",
      { origin: fork, upstream: ref, third: github + "Chosen/Repo.git" },
      { "remote.origin.gh-resolved": "chosen/repo" },
    );
    await repo(
      "ambiguous",
      { origin: fork, upstream: ref },
      {
        "remote.origin.gh-resolved": "base",
        "remote.upstream.gh-resolved": "base",
      },
    );
    await repo("sorted", { Zoo: fork, alpha: ref });
    await repo("enterprise", {
      origin: "ssh://git@github.company.test:2222/Team/Name.git",
    });
    await repo("ssh-alias", { origin: "git@work-alias:Owner/Repo.git" });
    await repo("local", {
      origin: "file:///tmp/no-repository",
      upstream: "../path",
    });
    await mkdir(root + "/plain");
    dirs.set("plain", root + "/plain");
    const bare = root + "/bare.git";
    git(main, "clone", "-q", "--bare", main, bare);
    git(bare, "remote", "set-url", "origin", ref);
    dirs.set("bare", bare);
    const cloneUrl = github + "Fixture/Cloned.git";
    git(
      main,
      "config",
      "--global",
      "url.file://" + bare + ".insteadOf",
      cloneUrl,
    );
    const shell = (get) =>
      get("/api/orchestration/shell").then((r) => r.json());
    async function inspect(db, get, auth, restart) {
      const allRoots = [...dirs.values()];
      const client = await connect(auth);
      try {
        if (!restart) {
          const descriptor = await (
            await get("/.well-known/t3/environment")
          ).json();
          assert.equal(descriptor.capabilities.repositoryIdentity, true);
          for (const [id, dir] of dirs) {
            const result = await client.call("projects.mutate", {
              type: "project.create",
              commandId: "make-" + id,
              projectId: id,
              title: id,
              workspaceRoot: dir,
            });
            assert.equal(
              result._tag,
              "Success",
              id + " " + JSON.stringify(result),
            );
          }
        }
        const live = client.stream("orchestration.subscribeShell", {
          requestCompletionMarker: true,
        });
        const resolved = new Map();
        await until(() => {
          for (const frame of live.list) {
            if (!frame.resolvedRepositoryIdentityRoots) continue;
            assert.deepEqual(frame.snapshot.threads, []);
            assert.deepEqual(frame.snapshot.archivedThreads, []);
            for (const p of frame.snapshot.projects) {
              assert(
                frame.resolvedRepositoryIdentityRoots.includes(p.workspaceRoot),
              );
              resolved.set(p.workspaceRoot, p.repositoryIdentity);
            }
          }
          return allRoots.every((dir) => resolved.has(dir));
        }, "resolved project metadata");
        assert.equal(live.list[0].kind, "snapshot");
        assert.equal(live.list[0].resolvedRepositoryIdentityRoots, undefined);
        const snapshot = await shell(get);
        const api = await (await get("/api/projects")).json();
        const archived = await client.call(
          "orchestration.getArchivedShellSnapshot",
          {},
        );
        assert.equal(archived._tag, "Success");
        for (const [id, dir] of dirs) {
          const value = resolved.get(dir);
          for (const rows of [
            snapshot.projects,
            api.projects,
            archived.value.projects,
          ]) {
            assert.deepEqual(
              rows.find((p) => p.id === id).repositoryIdentity,
              value,
              id,
            );
          }
          assert(
            !JSON.stringify(value).includes("fixture:private@") &&
              !JSON.stringify(value).includes("token=secret"),
          );
          save((restart ? "restart " : "") + id, value);
        }
        assert.equal(
          resolved.get(dirs.get("main")).canonicalKey,
          resolved.get(dirs.get("worktree")).canonicalKey,
        );
        assert.equal(resolved.get(dirs.get("plain")), null);
        if (!restart) assert.equal(resolved.get(dirs.get("local")), null);
        const warm = client.stream("orchestration.subscribeShell", {
          requestCompletionMarker: true,
        });
        await until(
          () => warm.list.some((v) => v.kind === "synchronized"),
          "warm metadata",
        );
        assert.deepEqual(
          warm.list
            .slice(0, 3)
            .map((x) => [x.kind, !!x.resolvedRepositoryIdentityRoots]),
          [
            ["snapshot", false],
            ["snapshot", true],
            ["synchronized", false],
          ],
        );
        assert.deepEqual(
          warm.list[1].resolvedRepositoryIdentityRoots.toSorted(),
          allRoots.toSorted(),
        );
        const hash = createHash("sha256");
        for (const p of snapshot.projects) {
          const v = p.repositoryIdentity;
          const ordered = v && {
            canonicalKey: v.canonicalKey,
            locator: {
              source: v.locator.source,
              remoteName: v.locator.remoteName,
              remoteUrl: v.locator.remoteUrl,
            },
            rootPath: v.rootPath,
            displayName: v.displayName,
            provider: v.provider,
            owner: v.owner,
            name: v.name,
            origin: v.origin && {
              canonicalKey: v.origin.canonicalKey,
              remoteUrl: v.origin.remoteUrl,
              displayName: v.origin.displayName,
            },
          };
          hash.update(JSON.stringify([p.id, ordered]));
        }
        assert.equal(
          snapshot.projectIdentities,
          hash.digest("base64url"),
          "HTTP identity digest",
        );
        const known = snapshot.projectIdentities;
        const resume = client.stream("orchestration.subscribeShell", {
          afterSequence: snapshot.snapshotSequence,
          knownProjectIdentities: known,
          requestCompletionMarker: true,
        });
        await until(
          () => resume.list.some((f) => f.kind === "synchronized"),
          "head resume",
        );
        assert.deepEqual(
          resume.list.map((f) => f.kind),
          ["snapshot", "synchronized"],
        );
        assert.deepEqual(
          resume.list[0].resolvedRepositoryIdentityRoots.toSorted(),
          (restart
            ? [dirs.get("plain")]
            : [dirs.get("local"), dirs.get("plain")]
          ).toSorted(),
        );
        save(
          (restart ? "restart " : "") + "head resume",
          resume.list[0].resolvedRepositoryIdentityRoots
            .map((r) => r.slice(root.length))
            .toSorted(),
        );
        const resumable = await (
          await get(
            "/api/orchestration/shell?resumeFrom=" + snapshot.snapshotSequence,
          )
        ).json();
        assert.deepEqual(resumable, { resumable: true });
        const ahead = client.stream("orchestration.subscribeShell", {
          afterSequence: snapshot.snapshotSequence + 5000,
          httpSnapshotFallback: true,
        });
        await until(() => ahead.list.length, "ahead of head");
        assert.equal(ahead.list[0].kind, "snapshot-required");
        const change = await client.call("projects.mutate", {
          type: "project.update",
          commandId: "rename-" + restart,
          projectId: "main",
          title: restart ? "New" : "Renamed",
        });
        assert.equal(change._tag, "Success");
        await until(
          () =>
            live.list.some(
              (x) =>
                x.kind === "project.updated" &&
                x.project?.title === change.value.title,
            ),
          "live project edit",
        );
        const replay = client.stream("orchestration.subscribeShell", {
          afterSequence: snapshot.snapshotSequence,
          knownProjectIdentities: known,
          requestCompletionMarker: true,
        });
        await until(
          () => replay.list.some((x) => x.kind === "synchronized"),
          "project edit replay",
        );
        assert.deepEqual(
          replay.list.map((f) => f.kind),
          ["snapshot", "project.updated", "synchronized"],
        );
        assert.deepEqual(
          replay.list[1].project.repositoryIdentity,
          resolved.get(dirs.get("main")),
        );
        save(
          (restart ? "restart " : "") + "project replay",
          replay.list.map((f) => f.kind),
        );
        if (!restart) {
          const dest = root + "/checkout";
          await mkdir(dest);
          let r = await client.call("projects.mutate", {
            type: "project.create",
            commandId: "empty",
            projectId: "cloned",
            title: "Cloned",
            workspaceRoot: dest,
          });
          assert.equal(r._tag, "Success");
          const notice = () =>
            live.list
              .filter((f) => f.resolvedRepositoryIdentityRoots?.includes(dest))
              .flatMap((f) =>
                f.snapshot.projects.filter((p) => p.workspaceRoot === dest),
              );
          await until(
            () => notice().some((p) => p.repositoryIdentity === null),
            "empty destination resolved",
          );
          r = await client.call("projectClone.start", {
            projectId: "replacement",
            title: "Cloned",
            createdAt: "2024-01-01T00:00:00.000Z",
            remoteUrl: cloneUrl,
            destinationPath: dest,
          });
          assert.equal(r._tag, "Success", JSON.stringify(r));
          const filled = await until(
            () =>
              notice().find(
                (p) =>
                  p.repositoryIdentity?.canonicalKey ===
                  "github.com/fixture/cloned",
              ),
            "clone invalidates cached miss",
          );
          dirs.set("cloned", dest);
          save("newly cloned identity", filled.repositoryIdentity);
          const working = dirs.get("local");
          git(
            working,
            "-c",
            "user.name=Fixture",
            "-c",
            "user.email=fixture@example.test",
            "commit",
            "--allow-empty",
            "-qm",
            "baseline",
          );
          const launched = await client.call("orchestration.launchThread", {
            threadId: "turn",
            commandId: "launch",
            projectId: "local",
            title: "Adds remote",
            modelSelection: { instanceId: "codex", model: "fixture" },
            runtimeMode: "auto",
            interactionMode: "default",
            workspaceStrategy: { type: "root" },
            initialMessage: {
              messageId: "first",
              text: "first prompt",
              attachments: [],
            },
          });
          assert.equal(launched._tag, "Success", JSON.stringify(launched));
          await until(
            () =>
              db
                .prepare(
                  "SELECT 1 FROM orchestration_v2_projection_runs WHERE thread_id='turn' AND status='running'",
                )
                .get(),
            "running turn",
          );
          git(
            working,
            "remote",
            "set-url",
            "upstream",
            github + "New/After-Turn.git",
          );
          await writeFile(env.T3GO_FIXTURE_GATE, "");
          const updated = await until(
            () =>
              live.list
                .filter((f) =>
                  f.resolvedRepositoryIdentityRoots?.includes(working),
                )
                .flatMap((f) => f.snapshot.projects)
                .find(
                  (p) =>
                    p.repositoryIdentity?.canonicalKey ===
                    "github.com/new/after-turn",
                ),
            "turn invalidates cached miss",
          );
          save("identity after turn", updated.repositoryIdentity);
        }
        if (restart && process.env.T3GO_IDENTITY_BROWSER) {
          for (const id of ["main", "worktree"]) {
            const pin = await client.call("projects.mutate", {
              type: "project.update",
              commandId: "pin-" + id,
              projectId: id,
              pinned: true,
            });
            assert.equal(pin._tag, "Success");
          }
          save("browser repository group", await browserGroups(auth));
        }
        live.stop();
        warm.stop();
        resume.stop();
        replay.stop();
      } finally {
        client.close();
      }
    }
    await withServer(binary, home, (...args) => inspect(...args, false), env);
    git(main, "remote", "set-url", "upstream", github + "Moved/Remote.git");
    await withServer(binary, home, (...args) => inspect(...args, true), env);
    return records;
  } finally {
    await rm(root, { recursive: true, force: true });
  }
}
const [official, candidate] = process.argv.slice(2);
const [a, b] = await Promise.all([exercise(official), exercise(candidate)]);
assert.deepEqual(b, a);
console.log(a.length + " repository identity cases matched");
