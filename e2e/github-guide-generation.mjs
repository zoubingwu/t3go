import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { readFile, writeFile, readdir, rm } from "node:fs/promises";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { firstFrame } from "./server-fixture.mjs";
import { mcpClient, peerProvider } from "./peer-mcp-checks.mjs";
import { guideClaudeCases } from "./github-guide-claude.mjs";
import { outsideCall } from "./mcp-transport.mjs";

export async function guideGenerationFixture(root, repo) {
  const env = {
    ...process.env,
    GIT_CONFIG_GLOBAL: "/dev/null",
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_AUTHOR_NAME: "A",
    GIT_COMMITTER_NAME: "A",
    GIT_AUTHOR_EMAIL: "a@example.com",
    GIT_COMMITTER_EMAIL: "a@example.com",
    GIT_AUTHOR_DATE: "2026-01-01T00:00:00Z",
    GIT_COMMITTER_DATE: "2026-01-01T00:00:00Z",
  };
  const git = (...args) =>
    execFileSync("git", ["-C", repo, ...args], { env, encoding: "utf8" }).trim();
  git("symbolic-ref", "HEAD", "refs/heads/main");
  await writeFile(join(repo, "story.txt"), "one\n");
  git("add", ".");
  git("commit", "-qm", "base");
  const baseSha = git("rev-parse", "HEAD");
  git("switch", "-qc", "feature");
  await writeFile(join(repo, "story.txt"), "one\ntwo\nthree\nfour\n");
  await writeFile(join(repo, "extra.txt"), "extra\n");
  git("add", ".");
  git("commit", "-qm", "change");
  const head = git("rev-parse", "HEAD");
  git("config", "url." + repo + ".insteadOf", "https://github.com/Org/Repo.git");
  const provider = await peerProvider(root);
  const real = join(root, "bin/codex"),
    script = join(root, "guide-model.mjs");
  await writeFile(
    script,
    `
import {existsSync,readFileSync,writeFileSync,appendFileSync} from "node:fs";
import {setTimeout as delay} from "node:timers/promises";
import {execFileSync} from "node:child_process";
const args=process.argv.slice(2),root=process.env.GUIDE_FIXTURE_DIR;
if(args.includes("mcp") && args.includes("list")){console.log(JSON.stringify([{name:"a.b",enabled:true},{name:"docs",enabled:true}]));process.exit(0)}
if(!args.includes("exec"))process.exit(1);
let prompt="";for await(const chunk of process.stdin)prompt+=chunk;
appendFileSync(root+"/guide-calls",JSON.stringify({args,prompt,cwd:process.cwd()})+"\\n");
const gate=root+"/gate-"+execFileSync("git",["rev-parse","HEAD"],{encoding:"utf8"}).trim();
for(let i=0;(existsSync(root+"/gate")||existsSync(gate))&&i<1600;i++)await delay(25);
writeFileSync(args[args.indexOf("--output-last-message")+1],readFileSync(root+"/answer"));
`,
  );
  await writeFile(
    join(root, "codex"),
    '#!/bin/sh\ncase " $* " in *" mcp list "*|*" exec "*) exec "' +
      process.execPath +
      '" "' +
      script +
      '" "$@" ;; *) exec "' +
      real +
      '" "$@" ;; esac\n',
    { mode: 0o755 },
  );
  const output = {
    stops: [
      {
        title: "Change",
        summary: "Review",
        attention: null,
        excerpts: [
          { path: "story.txt", side: "new", start: 4, end: 1, caption: "lines" },
          { path: "absent", side: "old", start: 1, end: 1, caption: "omit" },
        ],
        files: [{ path: "story.txt", note: "inline" }],
        notes: [],
        questions: [],
      },
    ],
  };
  await writeFile(join(root, "answer"), JSON.stringify(output));
  const advance = async () => {
    await writeFile(join(repo, "extra.txt"), "more\n");
    git("add", ".");
    git("commit", "-qm", "new head");
    return git("rev-parse", "HEAD");
  };
  return {
    head,
    baseSha,
    git,
    advance,
    env: {
      ...provider,
      PATH: root + ":" + join(root, "bin") + ":/usr/bin:/bin",
      GUIDE_FIXTURE_DIR: root,
      GIT_ALLOW_PROTOCOL: "file",
    },
  };
}

export async function guideGenerationCases(
  root,
  base,
  auth,
  ref,
  fixture,
  seen,
  reader,
  reportHead,
) {
  const generate = (extra = {}) =>
    firstFrame(auth, "pullRequests.generateReviewGuide", { ...ref, ...extra });
  const read = () => firstFrame(auth, "pullRequests.reviewGuide", ref);
  const writer = await mcpClient(auth, "full-access");
  const target = { host: ref.host, repository: ref.repository, number: ref.number };
  const batch = async (token, targets) => {
    const r = await outsideCall(auth.base, token, "write_pull_request_guides", {
      pullRequests: targets,
    });
    delete r._meta;
    return r;
  };
  seen["disabled generate"] = await generate();
  seen["batch permissions"] = await batch(reader, [target]);
  seen["disabled batch"] = await batch(writer, [
    {},
    target,
    { host: ref.host, repository: "other/repo", number: 8 },
  ]);
  assert.equal(
    (
      await firstFrame(auth, "server.updateSettings", {
        patch: { reviewGuidesEnabled: true, reviewGuideInstructions: "Explain ownership." },
      })
    )._tag,
    "Success",
  );
  seen["foreign project"] = await generate({ repository: "other/repo" });
  seen["missing project generate"] = await generate({ projectId: "absent" });
  await writeFile(join(root, "gate"), "");
  const started = await generate();
  assert.equal(started.value?.run?._tag, "Running", JSON.stringify(started));
  const timestamp = started.value.run.startedAt;
  const joined = await generate();
  assert.equal(joined.value.run.startedAt, timestamp);
  seen["joins existing run"] = [
    joined.value.guide.headSha,
    joined.value.run.headSha,
    joined.value.currentHeadSha,
  ];
  const mixed = await batch(writer, [{}, target]);
  assert.equal(mixed.structuredContent.guides[1].outcome, "running");
  seen["ordered mixed batch"] = mixed;
  let call;
  for (let i = 0; i < 200; i++) {
    const text = await readFile(join(root, "guide-calls"), "utf8").catch(() => "");
    if (text) {
      call = JSON.parse(text.trim());
      break;
    }
    const state = (await read()).value.run;
    assert.notEqual(state?._tag, "Failed", JSON.stringify(state));
    await delay(25);
  }
  assert.ok(call, "model call");
  assert.ok(call.prompt.includes(fixture.baseSha));
  assert.ok(call.args.includes("read-only"));
  seen["generation prompt"] = call.prompt;
  seen["Codex command"] = call.args.map((v, i) =>
    ["--output-schema", "--output-last-message"].includes(call.args[i - 1]) ? "<file>" : v,
  );
  await rm(join(root, "gate"));
  const settled = async () => {
    for (let i = 0; i < 200; i++) {
      const value = (await read()).value;
      if (value.run?._tag !== "Running") return value;
      await delay(25);
    }
    throw Error("guide did not finish");
  };
  let written = await settled();
  assert.equal(written.run, null, JSON.stringify(written));
  assert.equal(written.guide.stops[0].excerpts[0].start, 2);
  assert.equal(written.guide.stops[1].files[0].path, "extra.txt");
  const guide = { ...written.guide, generatedAt: "<time>" };
  seen["generated guide"] = guide;
  assert.ok(!(await readdir(join(base, "worktrees"))).some((n) => n.startsWith("review-guide-")));
  assert.equal(fixture.git("for-each-ref", "refs/t3/review-guide"), "");
  const oldGate = join(root, "gate-" + fixture.head);
  await writeFile(oldGate, "");
  assert.equal((await generate()).value.run.headSha, fixture.head);
  for (let i = 0; i < 200; i++) {
    if ((await readFile(join(root, "guide-calls"), "utf8")).trim().split("\n").length >= 2) break;
    await delay(25);
  }
  assert.equal((await readFile(join(root, "guide-calls"), "utf8")).trim().split("\n").length, 2);
  const newer = await fixture.advance();
  reportHead(newer);
  assert.equal((await generate()).value.run.headSha, newer);
  written = await settled();
  assert.equal(written.guide.headSha, newer);
  await rm(oldGate);
  for (
    let i = 0;
    i < 200 &&
    (fixture.git("for-each-ref", "refs/t3/review-guide") ||
      (await readdir(join(base, "worktrees"))).some((n) => n.startsWith("review-guide-")));
    i++
  )
    await delay(25);
  assert.equal(fixture.git("for-each-ref", "refs/t3/review-guide"), "");
  const afterOld = (await read()).value;
  assert.equal(afterOld.guide.generatedAt, written.guide.generatedAt);
  assert.equal(afterOld.guide.headSha, newer);
  seen["superseded generation"] = [written.guide.headSha, afterOld.run];
  await writeFile(join(root, "answer"), "{}");
  const retry = await batch(writer, [target]);
  assert.equal(retry.structuredContent.guides[0].outcome, "started");
  const failed = await settled();
  assert.equal(failed.run._tag, "Failed");
  assert.deepEqual(failed.guide, written.guide);
  seen["failed generation"] = { ...failed.run, failedAt: "<time>" };
  await guideClaudeCases(root, auth, generate, settled, seen);
}
