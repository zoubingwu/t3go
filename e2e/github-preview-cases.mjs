import assert from "node:assert/strict";
import { until } from "./server-fixture.mjs";

export function previewResponse({ number }) {
  const author = {
    __typename: number === 782 ? "Bot" : "User",
    login: " reader ",
    avatarUrl: " avatar ",
    name: " Display Name ",
  };
  return {
    data: {
      repository: {
        pullRequest: {
          number: { 790: 0, 792: 2147483648, 793: 3.5 }[number] ?? number,
          title: number === 791 ? " " : "  PR title ",
          state:
            { 781: "CLOSED", 782: "MERGED", 783: "FUTURE" }[number] ?? "OPEN",
          isDraft: number === 783,
          createdAt: "created",
          url: " url ",
          author: number === 781 ? null : author,
        },
      },
    },
  };
}

export async function previewCases({ capture, c, calls, seen, fault, block }) {
  const base = { projectId: "local", repository: "Org/Repo", number: 780 };
  const read = (label, patch = {}) =>
    capture("preview " + label, { ...base, ...patch }, "preview");
  const first = await read("open");
  assert.equal(first.value.title, "PR title");
  assert.equal(first.value.author.name, "Display Name");
  for (const [label, number] of [
    ["closed", 781],
    ["merged", 782],
    ["unknown", 783],
    ["invalid number", 790],
    ["blank title", 791],
    ["oversize response number", 792],
    ["fraction response number", 793],
  ])
    await read(label, { number });
  await read("cached", { repository: "org/repo" });
  assert.equal(seen["preview cached"].calls.length, 0);
  await read("outside GraphQL Int", { number: 2147483648 });
  await read("cached invalid number", { number: 790 });
  for (const [label, invalidation] of [
    ["files", { reference: base, filesViewedOnly: true }],
    ["other", { reference: { ...base, number: 781 } }],
    ["listings", {}],
    ["self", { reference: base }],
  ]) {
    await c.call("pullRequests.invalidate", invalidation);
    await read("invalidate " + label);
  }
  for (const mode of [
    "missingRoot",
    "nullRepo",
    "absent",
    "graph",
    "invalidJson",
  ]) {
    fault("PullRequestPreview", mode);
    const result = await read(mode, { number: 788 });
    assert.equal(result._tag, "Failure");
  }
  fault("", "");
  await read("retry", { number: 788 });
  await read("bad pin", { expectedAccountId: "wrong", host: "github.com" });
  await read("wrong project", { projectId: "missing" });
  await read("addressed repository", {
    host: "github.com",
    repository: "Other/Repo",
  });
  await block("PullRequestPreview", async (entered, release) => {
    const before = calls.length;
    const call = () => c.call("pullRequests.preview", { ...base, number: 795 });
    const a = call();
    await entered;
    const b = call();
    release();
    const result = await Promise.all([a, b]);
    assert.deepEqual(result[1], result[0]);
    seen["preview concurrent"] = {
      result: result[0],
      calls: calls.slice(before),
    };
  });
  await block("PullRequestPreview", async (entered, release) => {
    const stream = c.stream("pullRequests.preview", { ...base, number: 796 });
    await entered;
    stream.stop();
    await until(() => stream.exit(), "preview interrupt");
    seen["preview interrupted"] = stream.exit().cause[0]._tag;
    release();
  });
  await read("after interrupt", { number: 796 });
}
