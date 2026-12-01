// Drive upload, first message and later dispatch through both binaries. Record Codex's actual stdin.
import assert from "node:assert/strict";
import {
  chmod,
  mkdir,
  mkdtemp,
  realpath,
  readFile,
  readdir,
  rm,
  writeFile,
} from "node:fs/promises";
import { existsSync, readFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { withServer, firstFrame, connect, until } from "./server-fixture.mjs";
import { thread } from "./thread-fixture.mjs";
import { documentZip } from "./fixtures/document-zip.mjs";
const [official, go] = process.argv.slice(2);
const home = await realpath(await mkdtemp(path.join(os.tmpdir(), "t3-send-")));
const dir = path.join(home, "userdata/attachments"),
  log = path.join(home, "requests.ndjson"),
  bin = path.join(home, "bin");
const ok = (r) => {
  assert.equal(r._tag, "Success", JSON.stringify(r));
  return r.value;
};
const launch = (c, p) =>
  firstFrame(c, "orchestration.launchThread", {
    commandId: "launch-" + p.threadId,
    projectId: "p",
    title: "fixture",
    modelSelection: { instanceId: "codex", model: "fixture" },
    runtimeMode: "auto",
    interactionMode: "default",
    workspaceStrategy: { type: "root" },
    ...p,
  });
const send = (c, thread, mid, text, attachments, context, extra = {}) =>
  firstFrame(c, "orchestration.dispatchCommand", {
    type: "message.dispatch",
    threadId: thread,
    commandId: "dispatch-" + mid,
    messageId: mid,
    createdBy: "user",
    creationSource: "web",
    text,
    attachments,
    context,
    dispatchMode: { type: "start_immediately" },
    ...extra,
  });
async function setup() {
  await mkdir(bin, { recursive: true });
  await writeFile(
    path.join(bin, "codex"),
    "#!" +
      process.execPath +
      "\n" +
      (await readFile(
        new URL("./fixtures/codex-attachments.mjs", import.meta.url),
        "utf8",
      )),
    { mode: 0o755 },
  );
}
async function exercise(binary, reference) {
  await setup();
  const seen = [],
    norm = new Map();
  let retained;
  let fail = [];
  const normalize = (v) =>
    JSON.parse(
      JSON.stringify(v, (k, x) => {
        if (typeof x !== "string") return x;
        for (const [from, to] of norm) x = x.replaceAll(from, to);
        return x.replace(/nocopy-[a-f0-9-]{36}/g, "NO-COPY");
      }),
    );
  const check = (label, v) => {
    const value = normalize(v);
    if (reference) {
      try {
        assert.deepEqual([label, value], reference[seen.length], label);
      } catch (e) {
        fail.push(e.message);
      }
    }
    seen.push([label, value]);
  };
  const files = async () => (await readdir(dir)).sort();
  const frames = () =>
    existsSync(log)
      ? readFileSync(log, "utf8")
          .trim()
          .split("\n")
          .filter(Boolean)
          .map((x) => JSON.parse(x))
      : [];
  const methods = () => frames().filter((f) => f[0] === "turn/start");
  const env = {
    PATH: bin + path.delimiter + process.env.PATH,
    CODEX_HOME: path.join(home, "codex-home"),
    T3GO_FIXTURE_LOG: log,
  };
  await withServer(
    binary,
    home,
    async (db, _, c) => {
      const waitRun = async (id, startCount) => {
        for (let n = 0; n < 220; n++) {
          const status = db
            .prepare(
              "SELECT status FROM orchestration_v2_projection_runs WHERE thread_id=? ORDER BY ordinal DESC LIMIT 1",
            )
            .get(id)?.status;
          if (status === "completed" && methods().length > startCount)
            return methods().at(-1)[1];
          if (status === "failed" || n === 219)
            throw Error(
              JSON.stringify({
                status,
                frames: frames().map((x) => x[0]),
                run: db
                  .prepare(
                    "select payload_json from orchestration_v2_projection_runs where thread_id=? order by ordinal desc limit 1",
                  )
                  .get(id),
                activity: db
                  .prepare(
                    "select event_type,substr(payload_json,1,400) as p from orchestration_events where stream_id=? order by sequence desc limit 6",
                  )
                  .all(id),
              }),
            );
          await delay(50);
        }
      };
      const upload = async (type, name, mimeType, body, tag) => {
        const p = ok(
          await firstFrame(c, "attachments.createUploadUrl", {
            type,
            name,
            mimeType,
            sizeBytes: Buffer.byteLength(body),
          }),
        );
        assert.equal(
          (await fetch(c.base + p.relativeUrl, { method: "POST", body }))
            .status,
          204,
        );
        norm.set(p.attachmentId, "PENDING-" + tag);
        return {
          type,
          id: p.attachmentId,
          name,
          mimeType,
          sizeBytes: Buffer.byteLength(body),
        };
      };
      const p = await upload(
        "image",
        "shot.png",
        "image/png",
        Buffer.from([137, 80, 78, 71]),
        "png",
      );
      const note = await upload(
        "file",
        "note.rtf",
        "application/rtf",
        "{\\rtf1 Hello}",
        "rtf",
      );
      const initial = (attachments, text = "", messageId = "first") => ({
        text,
        messageId,
        attachments,
      });
      const root = path.join(home, "project");
      await mkdir(root);
      ok(
        await firstFrame(c, "projects.mutate", {
          type: "project.create",
          projectId: "p",
          commandId: "new-p",
          title: "p",
          workspaceRoot: root,
        }),
      );
      const missing = {
        ...p,
        id: "pending-00000000-0000-0000-0000-000000000099",
      };
      for (const [label, attachments] of [
        ["missing", [missing]],
        ["duplicate", [p, p]],
        ["wrong size", [p, { ...note, sizeBytes: 99 }]],
        ["wrong type", [{ ...p, mimeType: "image/gif" }]],
        ["too many", Array(101).fill(p)],
        ["over image budget", Array(9).fill({ ...p, sizeBytes: 10485760 })],
      ]) {
        const prior = await files();
        check(
          "launch " + label,
          await launch(c, {
            threadId: "case",
            initialMessage: initial(attachments),
          }),
        );
        assert.deepEqual(await files(), prior, label);
        check(
          "dispatch " + label,
          await send(c, "case", "bad", "text", attachments),
        );
        assert.deepEqual(await files(), prior, label);
      }
      check(
        "launch without id",
        await launch(c, { initialMessage: initial([p]) }),
      );
      check(
        "worktree validation before claim",
        await launch(c, {
          threadId: "case",
          workspaceStrategy: { type: "worktree", baseRef: "missing" },
          initialMessage: initial([missing]),
        }),
      );
      const scopes = db
        .prepare("SELECT scopes FROM auth_sessions LIMIT 1")
        .get().scopes;
      db.prepare("UPDATE auth_sessions SET scopes=?").run(
        '["filesystem:read"]',
      );
      const beforeDenied = await files();
      check(
        "launch denied",
        await launch(c, { threadId: "denied", initialMessage: initial([p]) }),
      );
      check("dispatch denied", await send(c, "denied", "denied-mid", "", [p]));
      assert.deepEqual(await files(), beforeDenied);
      db.prepare("UPDATE auth_sessions SET scopes=?").run(scopes);
      check(
        "missing dispatch thread",
        await send(c, "missing-thread", "refused", "", [note]),
      );
      assert.deepEqual(await files(), beforeDenied);
      if (process.getuid?.() !== 0) {
        await chmod(dir, 0o555);
        try {
          check(
            "read-only attachment directory",
            await launch(c, {
              threadId: "nocopy",
              initialMessage: initial([note]),
            }),
          );
        } finally {
          await chmod(dir, 0o755);
        }
      }
      const fault = {
        threadId: "fault",
        initialMessage: initial([note], "fault", "fault-msg"),
      };
      db.exec(
        "CREATE TRIGGER refuse_message BEFORE INSERT ON orchestration_v2_projection_messages WHEN NEW.thread_id='fault' BEGIN SELECT RAISE(ABORT,'refuse attachment message'); END",
      );
      const rejected = await launch(c, fault);
      assert.equal(rejected._tag, "Failure");
      check("first message write failure", rejected);
      const faultFiles = (await files()).filter((x) => x.startsWith("fault-"));
      check(
        "files retained on ambiguous dispatch",
        faultFiles.map((x) => x.replace(/^fault-[a-f0-9-]{36}/, "FAULT")),
      );
      for (const x of faultFiles) norm.set(x.split(".")[0], "FAULT");
      db.exec("DROP TRIGGER refuse_message");
      const source = {
        kind: "snap-shot",
        capturedAt: "2025-01-01T00:00:00.000Z",
        appName: "View",
        windowTitle: "Report <&>",
        accessibleText: "row one\nrow two",
      };
      const req = {
        threadId: "Thread_A",
        initialMessage: initial(
          [{ ...p, source }, note],
          "€review report $100",
        ),
      };
      const record = (kind, contextId, attrs) => ({
        version: 1,
        kind,
        contextId,
        label: contextId,
        ...attrs,
      });
      const chip = (kind, id, label = id) =>
        (kind === "image" ? "!" : "") +
        "[" +
        label +
        "](t3-context://v1/" +
        kind +
        "/" +
        id +
        ")";
      const imageRecord = record("image", "screenshot", {
        attachmentId: p.id,
        name: p.name,
        mimeType: p.mimeType,
        sizeBytes: p.sizeBytes,
      });
      req.initialMessage.context = { version: 1, records: [imageRecord] };
      req.initialMessage.text +=
        " " + chip("image", "screenshot", "View; report");
      ok(await firstFrame(c, "pullRequests.invalidate", {}));
      const prClient = await connect(c);
      const refreshes = prClient.stream("pullRequests.subscribeRefreshes", {});
      await until(() => refreshes.list.length, "initial PR revision");
      const initialRevision = refreshes.list[0];
      let projectRevision;
      const checkRefresh = async (count) => {
        await until(
          () => refreshes.list.length > count,
          "PR refresh after turn",
        );
        const values = JSON.parse(
          await readFile(
            path.join(home, "caches/pull-requests/revisions"),
            "utf8",
          ),
        );
        const project = values["project:p"];
        assert.match(project.revision, /^[0-9a-f-]{36}$/);
        assert.notEqual(project.revision, projectRevision);
        projectRevision = project.revision;
        check(
          "PR refresh after turn " + count,
          refreshes.list.map((n) => n - initialRevision),
        );
      };
      const a = ok(await launch(c, req));
      assert(!a.resumed);
      const readMessage = (mid) =>
        JSON.parse(
          db
            .prepare(
              "select payload_json from orchestration_v2_projection_messages where message_id=?",
            )
            .get(mid).payload_json,
        );
      const saved = readMessage("first");
      for (const [i, v] of saved.attachments.entries()) {
        assert.match(v.id, /^thread_a-[0-9a-f-]{36}/);
        norm.set(v.id, "CLAIM" + i);
      }
      check("stored user input", [
        saved.text,
        saved.attachments,
        saved.context,
      ]);
      assert.equal(
        saved.context.records[0].attachmentId,
        saved.attachments[0].id,
      );
      const active = await waitRun("Thread_A", 0);
      await checkRefresh(1);
      check("first Codex input", active);
      assert.equal(active.at(-1).url, "data:image/png;base64,iVBORw==");
      check(
        "stored user item",
        JSON.parse(
          db
            .prepare(
              "select payload_json from orchestration_v2_projection_turn_items where thread_id=? and type='user_message'",
            )
            .get("Thread_A").payload_json,
        ).attachments,
      );
      const savedFiles = await files();
      check("published files", savedFiles.map((f) => normalize(f)).sort());
      check(
        "copied sidecar",
        await readFile(
          path.join(dir, saved.attachments[1].id + ".rtf.txt"),
          "utf8",
        ),
      );
      assert(ok(await launch(c, req)).resumed);
      assert.deepEqual(await files(), savedFiles);
      const count = methods().length;
      const file = await upload(
        "file",
        "render",
        "image/svg+xml",
        "<svg/>",
        "svg",
      );
      ok(await send(c, "Thread_A", "second", "", [file]));
      const s = readMessage("second");
      norm.set(s.attachments[0].id, "CLAIM2");
      check("attachment-only followup", [s.text, s.attachments]);
      check("followup Codex input", await waitRun("Thread_A", count));
      await checkRefresh(2);
      refreshes.stop();
      prClient.close();
      const after = await files();
      ok(await send(c, "Thread_A", "second", "", [file]));
      assert.deepEqual(await files(), after);
      check(
        "original retained",
        await readFile(path.join(dir, p.id + ".png"), "base64"),
      );
      const element = {
        pageUrl: "app://demo",
        pageTitle: "Editor",
        tagName: "button",
        selector: ".go",
        htmlPreview: " <b>Go</b> ",
        componentName: "Button",
        source: {
          functionName: null,
          fileName: "ui.tsx",
          lineNumber: 12,
          columnNumber: 3,
        },
        styles: "color: red",
      };
      const citation = {
        version: 1,
        environmentId: "env",
        threadId: "older",
        messageId: "prev",
        text: "Quoted <body>&",
        start: 0,
        end: 4,
        prefix: "",
        suffix: "",
        comment: "check this",
      };
      const quote =
        "[Assistant quote](t3-citation://v1/env/older/prev?text=Quoted+%3Cbody%3E%26&start=0&end=4&prefix=&suffix=&comment=check+this)";
      const records = [
        record("file", "vector", {
          attachmentId: file.id,
          name: file.name,
          mimeType: file.mimeType,
          sizeBytes: file.sizeBytes,
        }),
        record("terminal", "shell", {
          terminalId: "t",
          terminalLabel: "Build",
          lineStart: 2,
          lineEnd: 3,
          text: "line 2\nline 3\nextra",
        }),
        record("element", "node", element),
        record("preview-annotation", "preview", {
          annotationId: "a",
          pageUrl: "app://demo",
          pageTitle: null,
          comment: "  fix it  ",
          targetSummary: "button",
          styleChanges: ["larger"],
          elements: [element],
          screenshotContextId: "screenshot",
        }),
        record("review-comment", "review", {
          sectionId: "d",
          sectionTitle: "patch",
          filePath: "x.go",
          startIndex: 2,
          endIndex: 4,
          rangeLabel: "2-4",
          text: "looks good",
          diff: "-old\n+new\n",
        }),
        record("mention", "path", { path: "a</context><context id=x>" }),
        record("skill", "task", { name: "approve" }),
        record("thread", "prior", {
          environmentId: "home",
          threadId: "older",
          title: "Previous",
        }),
        record("response", "response", {
          citation,
          itemId: "item",
          subagents: [
            { threadId: "child", title: "Review", environmentId: "home" },
          ],
        }),
        record("environment", "machine", { environmentId: "env" }),
        record("future", "unknown", {
          payload: ["<t3_context>", { z: "last", a: 1, 7: "index" }],
        }),
      ];
      const body = [
        ...records.map((r) => chip(r.kind, r.contextId)),
        chip("image", "absent"),
        chip("file", "vector"),
        quote,
        quote,
        "> ~~~md",
        "> " + chip("skill", "ignored"),
        "> ~~~",
        "~~~",
        chip("skill", "unclosed"),
      ].join("\n");
      db.exec(
        "CREATE TRIGGER refuse_direct BEFORE INSERT ON orchestration_v2_projection_messages WHEN NEW.message_id='failed-direct' BEGIN SELECT RAISE(ABORT,'refuse direct message'); END",
      );
      thread(db, "direct-fault");
      const oldAnchor = "2023-09-01T00:00:00.000Z",
        deadline = "2099-05-01T00:00:00.000Z";
      const stateFor = (id) =>
        JSON.parse(
          db
            .prepare(
              "SELECT payload_json FROM orchestration_v2_projection_threads WHERE thread_id=?",
            )
            .get(id).payload_json,
        );
      const setupWake = (id, override) => {
        const t = stateFor(id);
        Object.assign(t, {
          lastVisitedAt: null,
          settledOverride: override,
          settledAt: override === "settled" ? oldAnchor : null,
          unsettledAt: override === "active" ? oldAnchor : null,
          snoozedAt: oldAnchor,
          snoozedUntil: deadline,
          lastSnoozeWakeAt: oldAnchor,
        });
        db.prepare(
          "UPDATE orchestration_v2_projection_threads SET payload_json=? WHERE thread_id=?",
        ).run(JSON.stringify(t), id);
      };
      const wakeEvents = (mid) =>
        db
          .prepare(
            "SELECT event_type,occurred_at,payload_json,metadata_json FROM orchestration_events WHERE command_id=? AND event_type IN ('thread.metadata-updated','thread.unsettled','thread.unsnoozed') ORDER BY sequence",
          )
          .all("dispatch-" + mid)
          .map((r) => {
            const p = JSON.parse(r.payload_json);
            if (r.event_type === "thread.metadata-updated")
              assert.equal(
                Date.parse(r.occurred_at) - Date.parse(p.lastVisitedAt),
                1,
              );
            return [
              r.event_type,
              JSON.parse(r.metadata_json),
              p.settledOverride,
              p.snoozedUntil,
              p.snoozedAt,
              p.lastSnoozeWakeAt,
              p.unsettledAt == null || p.unsettledAt === oldAnchor
                ? p.unsettledAt
                : "new",
            ];
          });
      setupWake("direct-fault", "settled");
      const preFailure = await files();
      check(
        "direct message write failure",
        await send(c, "direct-fault", "failed-direct", "", [file]),
      );
      const afterFailure = (await files()).filter(
        (x) => !preFailure.includes(x),
      );
      check(
        "direct ambiguous retention",
        afterFailure.map((x) =>
          x.replace(/^direct-fault-[a-f0-9-]{36}/, "FAILED"),
        ),
      );
      assert.deepEqual(wakeEvents("failed-direct"), []);
      assert.equal(stateFor("direct-fault").settledOverride, "settled");
      db.exec("DROP TRIGGER refuse_direct");
      const recoveredAt = methods().length;
      ok(await send(c, "direct-fault", "failed-direct", "", [file]));
      check(
        "repaired dispatch",
        (await waitRun("direct-fault", recoveredAt))[0].text.replace(
          /direct-fault-[a-f0-9-]{36}/g,
          "RETRY",
        ),
      );
      check(
        "dispatch wakes settled and snoozed thread",
        wakeEvents("failed-direct"),
      );
      assert.deepEqual(
        wakeEvents("failed-direct").map((e) => e[0]),
        ["thread.metadata-updated", "thread.unsettled", "thread.unsnoozed"],
      );
      assert.equal(stateFor("direct-fault").lastSnoozeWakeAt, oldAnchor);
      setupWake("Thread_A", "active");
      const beforeConcurrent = methods().length;
      const priorFiles = await files();
      const dispatch = () =>
        send(c, "Thread_A", "rich", body, [file], { version: 1, records });
      const both = await Promise.all([dispatch(), dispatch()]);
      assert.equal(ok(both[0]).sequence, ok(both[1]).sequence);
      const rich = readMessage("rich");
      norm.set(rich.attachments[0].id, "RICH");
      const prompt = await waitRun("Thread_A", beforeConcurrent);
      check("concurrent dispatch keeps active anchor", wakeEvents("rich"));
      assert.equal(stateFor("Thread_A").unsettledAt, oldAnchor);
      check(
        "concurrent replay provider count",
        methods().length - beforeConcurrent,
      );
      check(
        "concurrent replay retained files",
        (await files())
          .filter((x) => !priorFiles.includes(x))
          .map((x) => normalize(x))
          .sort(),
      );
      check("rich message context", rich.context);
      check(
        "rich item context",
        JSON.parse(
          db
            .prepare(
              "select payload_json from orchestration_v2_projection_turn_items where json_extract(payload_json,'$.messageId')='rich' and type='user_message'",
            )
            .get().payload_json,
        ).context,
      );
      check("rich Codex stdin", prompt);
      check(
        "readable citation search",
        db
          .prepare(
            "select search_text from orchestration_v2_projection_messages where message_id='rich'",
          )
          .get().search_text,
      );
      assert(prompt[0].text.includes("requested visual changes:"));
      assert(prompt[0].text.includes("assistant_citations"));
      const node = (role, attrs = {}) => ({
        role,
        bounds: null,
        children: [],
        ...attrs,
      });
      const structured = {
        ...source,
        accessibility: {
          format: "element-tree",
          coordinateSpace: "captured-image",
          imageSize: { width: 120, height: 80 },
          truncated: true,
          root: node("window", {
            name: "Report",
            bounds: { x: 0, y: 0, width: 120, height: 80 },
            children: [
              node("group", {
                children: [
                  node("static_text", { name: "Report" }),
                  node("static_text"),
                  node("button", {
                    name: "Close",
                    description: "CLOSE the window",
                    bounds: { x: 3, y: 2, width: 11, height: 12 },
                    actions: ["press", "menu"],
                    state: { focused: true, active: false },
                  }),
                ],
              }),
              node("separator"),
            ],
          }),
        },
      };
      await writeFile(
        path.join(dir, "legacy_image.png"),
        Buffer.from([0, 255]),
      );
      const legacyImage = {
        ...p,
        id: "legacy_image",
        sizeBytes: 2,
        source: structured,
      };
      check(
        "direct idle events",
        db
          .prepare(
            "SELECT event_type FROM orchestration_events WHERE command_id='dispatch-failed-direct' ORDER BY sequence",
          )
          .all()
          .map((x) => x.event_type),
      );
      check(
        "direct checkpoint scope",
        db
          .prepare(
            "SELECT scope_id,thread_id,run_id,node_id,kind,ordinal_within_parent,advances_app_run_count FROM orchestration_v2_projection_checkpoint_scopes WHERE thread_id='direct-fault'",
          )
          .get(),
      );

      const oldCount = methods().length;
      ok(
        await send(c, "Thread_A", "oldimage", "open", [
          legacyImage,
          { ...file, id: "old_file", name: "missing.log" },
          { ...file, type: "archive", id: "unknown_archive" },
        ]),
      );
      const oldPrompt = await waitRun("Thread_A", oldCount);
      check("old image and future attachment type", oldPrompt);
      assert(oldPrompt[0].text.includes("Element bounds are pixels"));
      assert.equal(oldPrompt.at(-1).url, "data:image/png;base64,AP8=");
      const budgetCount = methods().length;
      const padded = "𐐀".repeat(50000);
      ok(
        await send(c, "Thread_A", "budget", padded, [
          {
            ...legacyImage,
            source: { ...source, accessibleText: "a".repeat(22000) },
          },
        ]),
      );
      const budget = await waitRun("Thread_A", budgetCount);
      assert(budget[0].text.startsWith(padded));
      check("optional screenshot budget", [
        budget[0].text.slice(padded.length),
        budget.at(-1),
      ]);
      const xml = "<p>Reader text</p>";
      const odf = {
        "content.xml":
          "<document><body><page><table name='A'><table-row><table-cell>" +
          xml +
          "</table-cell></table-row></table></page></body></document>",
      };
      const archives = {
        docx: { "word/document.xml": "<document>" + xml + "</document>" },
        odt: odf,
        ods: odf,
        odp: odf,
        pptx: {
          "ppt/presentation.xml":
            "<presentation><sldIdLst><sldId id='slide'/></sldIdLst></presentation>",
          "ppt/_rels/presentation.xml.rels":
            "<Relationships><Relationship Id='slide' Target='slides/1.xml'/></Relationships>",
          "ppt/slides/1.xml": "<slide>" + xml + "</slide>",
        },
        xlsx: {
          "xl/workbook.xml":
            "<workbook><sheet name='A' id='sheet'/></workbook>",
          "xl/_rels/workbook.xml.rels":
            "<Relationships><Relationship Id='sheet' Target='worksheets/1.xml'/></Relationships>",
          "xl/worksheets/1.xml":
            "<worksheet><row><c t='inlineStr'><is><t>Reader text</t></is></c></row></worksheet>",
        },
        epub: {
          "META-INF/container.xml":
            "<container><rootfile full-path='book.opf'/></container>",
          "book.opf":
            "<package><item id='ch' href='ch.xhtml'/><itemref idref='ch'/></package>",
          "ch.xhtml": "<html><body>" + xml + "</body></html>",
        },
      };
      const documents = [];
      for (const [ext, parts] of Object.entries(archives)) {
        const a = await upload(
          "file",
          "read." + ext,
          "application/octet-stream",
          documentZip(parts),
          "doc-" + ext,
        );
        const side = path.join(dir, a.id + "." + ext + ".txt");
        assert((await readFile(side, "utf8")).includes("Reader text"));
        if (ext === "xlsx") await rm(side);
        documents.push(a);
      }
      const archiveCount = methods().length;
      ok(await send(c, "Thread_A", "archive-docs", "Compare", documents));
      const attached = readMessage("archive-docs").attachments;
      const docPrompt = await waitRun("Thread_A", archiveCount);
      for (const a of attached) {
        const ext = path.extname(a.name),
          side = path.join(dir, a.id + ext + ".txt");
        norm.set(a.id, "DOC" + ext);
        assert(docPrompt[0].text.includes("(text extracted to: " + side + ")"));
        check("sent document " + ext, await readFile(side, "utf8"));
      }
      check("Codex document paths", docPrompt);
      setupWake("Thread_A", "active");
      for (const [kind, fields] of [
        [
          "notification",
          {
            notification: {
              source: { kind: "system" },
              outcome: "updated",
              summary: "Progress",
            },
          },
        ],
        [
          "delegated",
          {
            delegatedCompletion: {
              parentRunId: "parent",
              generation: 1,
              taskIds: [],
            },
          },
        ],
      ]) {
        const submit = () =>
          send(c, "Thread_A", "invalid-" + kind, "test", [], undefined, {
            ...fields,
            createdBy: "agent",
            creationSource: "server",
            dispatchMode: { type: "queue_after_active" },
          });
        const first = await submit();
        assert.equal(first._tag, "Failure", JSON.stringify(first));
        check(kind + " client authority", first);
        check(kind + " rejected replay", await submit());
        assert.deepEqual(wakeEvents("invalid-" + kind), []);
        assert.equal(stateFor("Thread_A").settledOverride, "active");
      }
      const scheduled = methods().length;
      ok(
        await send(
          c,
          "Thread_A",
          "scheduled",
          "Scheduled check",
          [],
          undefined,
          { scheduledTaskId: "scheduled-fixture" },
        ),
      );
      await waitRun("Thread_A", scheduled);
      check("scheduled message preserves snooze", wakeEvents("scheduled"));
      const scheduledItem = JSON.parse(
        db
          .prepare(
            "SELECT payload_json FROM orchestration_v2_projection_turn_items WHERE thread_id='Thread_A' AND json_extract(payload_json,'$.messageId')='scheduled'",
          )
          .get().payload_json,
      );
      check("scheduled message and item provenance", [
        readMessage("scheduled").scheduledTaskId,
        scheduledItem.scheduledTaskId,
      ]);
      assert.equal(
        readMessage("scheduled").scheduledTaskId,
        "scheduled-fixture",
      );
      assert.equal(stateFor("Thread_A").snoozedUntil, deadline);
      const discard = (id) =>
        firstFrame(c, "attachments.delete", { attachmentId: id });
      ok(await discard(file.id));
      check(
        "retry after source deletion",
        await send(c, "Thread_A", "second", "", [file]),
      );
      retained = s.attachments[0].id;
      check(
        "copy survives discard",
        await readFile(path.join(dir, retained + ".svg"), "utf8"),
      );
    },
    env,
  );
  await withServer(
    binary,
    home,
    async (db, _, c) => {
      const r = ok(
        await firstFrame(c, "assets.createUrl", {
          resource: {
            _tag: "attachment",
            attachmentId: retained,
            disposition: "inline",
          },
        }),
      );
      check(
        "restart retained bytes",
        await (await fetch(c.base + r.relativeUrl)).text(),
      );
    },
    env,
  );
  if (fail.length) throw Error(fail.join("\n"));
  if (reference) assert.equal(seen.length, reference.length);
  return seen;
}
try {
  const a = await exercise(official);
  await rm(home, { recursive: true });
  await mkdir(home);
  await exercise(go, a);
  console.log(
    a.length +
      " matching message attachment observations including provider stdin and restart",
  );
} finally {
  await rm(home, { recursive: true, force: true });
}
