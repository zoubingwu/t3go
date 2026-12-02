import { appendFileSync, readFileSync, statSync } from "node:fs";
import { dirname } from "node:path";
const args = process.argv.slice(2),
  root = process.env.GUIDE_FIXTURE_DIR;
if (args.includes("--version")) {
  console.log("2.1.290 (Claude Code)");
  process.exit(0);
}
if (args.includes("auth")) {
  console.log('{"loggedIn":true,"authMethod":"oauth_token","email":"fixture@example.com"}');
  process.exit(0);
}
if (args[0] !== "-p") process.exit(1);
const flag = (name) => args[args.indexOf(name) + 1];
const file = flag("--settings");
const settings = JSON.parse(readFileSync(file, "utf8"));
const prompt = readFileSync(0, "utf8");
const normalized = args.map((a, i) =>
  i === args.indexOf("--settings") + 1
    ? "<file>"
    : i === args.indexOf("--json-schema") + 1
      ? JSON.parse(a)
      : a,
);
appendFileSync(
  root + "/claude-calls",
  JSON.stringify({
    args: normalized,
    settings,
    file,
    entrypoint: process.env.CLAUDE_CODE_ENTRYPOINT,
    inheritedSession: process.env.CLAUDE_CODE_SESSION_ID ?? null,
    privateSettings: !(statSync(file).mode & 0o077) || !(statSync(dirname(file)).mode & 0o077),
    prompt,
  }) + "\n",
);
const mode = readFileSync(root + "/claude-behavior", "utf8");
const guide = { stops: [] };
if (mode === "legacy" && args.includes("--no-session-persistence")) {
  console.error("error: unknown option '--no-session-persistence'");
  process.exit(1);
}
if (mode === "error") {
  console.log(
    JSON.stringify([
      { is_error: true, result: "older" },
      { is_error: true, errors: ["[ede_diagnostic] ignored", "request failed"] },
    ]),
  );
  console.error("wrapper notice");
  process.exit(1);
}
console.log(
  mode === "malformed"
    ? "{}"
    : JSON.stringify(
        mode === "invalid"
          ? { structured_output: {} }
          : mode === "legacy"
            ? [
                { type: "result", structured_output: {} },
                { type: "result", structured_output: guide },
              ]
            : { structured_output: guide },
      ),
);
