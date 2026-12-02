// Issue composer templates served by the repository's GraphQL templates and YAML tree entries.
import assert from "node:assert/strict";
import { firstFrame } from "./server-fixture.mjs";
const form = `name: " Bug report "
description: "A report"
title: "Bug: "
labels: bug, triage
assignees: [octo, " "]
body:
  - type: markdown
    attributes: { value: "Read me" }
  - type: textarea
    id: log
    attributes: { label: "Logs", description: "Paste log", placeholder: " line1\\nline2 ", render: "shell", value: "sample" }
    validations: { required: true, accept: ".log" }
  - type: dropdown
    attributes:
      label: "Platforms"
      options: ["Mac", {label: Linux}]
      default: [0, 1]
      multiple: true
  - type: checkboxes
    id: checks
    attributes: {options: ["One", {label: "Two", required: true}]}
`;
export function issueTemplateResponse(op, vars) {
  if (op !== "IssueTemplates") return;
  if (vars.name === "Absent") return { data: { repository: null } };
  const md = {
    filename: ".github/ISSUE_TEMPLATE/note.md",
    name: "Note",
    title: null,
    body: "Words",
    about: null,
    labels: { nodes: [{ name: "triage" }, null] },
    assignees: { nodes: [{ login: "octo" }, null] },
  };
  const entry = (name, text) => ({
    name,
    object: { __typename: "Blob", isTruncated: false, text },
  });
  const entries = [
    entry("config.YAML", "blank_issues_enabled: false"),
    entry("form.yml", form),
    entry("ignored.yml", "name: missing body"),
    entry("data.json", "{}"),
  ];
  if (vars.name === "Truncated") entries[1].object.isTruncated = true;
  if (vars.name === "InvalidConfig") entries[0].object.text = "blank_issues_enabled: yes";
  if (vars.name === "EmptyConfig") entries[0].object.text = "";
  if (vars.name === "Override") md.filename = ".github/ISSUE_TEMPLATE/form.yml";
  const tree = vars.name === "NoDirectory" ? null : { __typename: "Tree", entries };
  return { data: { repository: { issueTemplates: [md], templateDirectory: tree } } };
}
export async function issueTemplateCases(auth, calls, seen) {
  for (const name of [
    "Repo",
    "Override",
    "NoDirectory",
    "EmptyConfig",
    "Truncated",
    "InvalidConfig",
    "Absent",
  ]) {
    calls.length = 0;
    const result = await firstFrame(auth, "issues.templates", {
      projectId: "local",
      tracker: "github",
      scope: "Org/" + name,
    });
    if (name === "Repo") {
      assert.equal(result._tag, "Success", JSON.stringify(result));
      assert.equal(result.value.blankIssuesEnabled, false);
      assert.equal(result.value.templates.length, 2);
      assert.match(result.value.templates[1].body, /Linux \(default\)/);
    }
    seen["templates " + name] = [result, [...calls]];
  }
}
