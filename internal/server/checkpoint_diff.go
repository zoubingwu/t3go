package server

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const checkpointPatchLimit = 10_000_000
const checkpointPatchMarker = "\n\n[truncated]"

type diffCheckpoint struct {
	scope, ref, status  string
	ordinal, appOrdinal int
	completed           bool
}

type threadCheckpoints struct {
	scopes []captureScope
	points []diffCheckpoint
}

func (s *Server) diffCheckpoints(ctx context.Context, id string) (threadCheckpoints, error) {
	var d threadCheckpoints
	if err := s.ensureLegacyTranscript(id); err != nil {
		return d, err
	}
	tx, err := s.exportReaders.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return d, err
	}
	defer tx.Rollback()
	var exists int
	if err = tx.QueryRowContext(ctx, "SELECT 1 FROM orchestration_v2_projection_threads WHERE thread_id=?", id).Scan(&exists); err != nil {
		return d, err
	}
	read := func(shape, query string) ([]object, error) {
		rows, err := legacyRowsFrom(tx, query, id)
		if err != nil {
			return nil, err
		}
		for j, p := range rows {
			for k, v := range p {
				if n, ok := v.(int64); ok {
					p[k] = float64(n)
				}
			}
			v, ok := decodeStoredShape(storageContracts.Roots[shape], p, "")
			if !ok {
				return nil, fmt.Errorf("invalid %s metadata", shape)
			}
			rows[j] = asObject(v)
		}
		return rows, nil
	}
	runs, err := read("CheckpointQueryRun", `SELECT run_id id,ordinal,status FROM orchestration_v2_projection_runs WHERE thread_id=?`)
	if err != nil {
		return d, err
	}
	completed := map[string]bool{}
	for _, p := range runs {
		if p["status"] == "completed" {
			completed[rawString(p, "id")] = true
		}
	}
	scopes, err := read("CheckpointQueryScope", `SELECT scope_id id,run_id runId,kind,json_extract(payload_json,'$.cwd') cwd,json_extract(payload_json,'$.label') label,json_extract(payload_json,'$.repositoryPath') repositoryPath FROM orchestration_v2_projection_checkpoint_scopes WHERE thread_id=? ORDER BY ordinal_within_parent,scope_id`)
	if err != nil {
		return d, err
	}
	for _, p := range scopes {
		d.scopes = append(d.scopes, captureScope{record: p})
	}
	points, err := read("CheckpointQueryPoint", `SELECT scope_id scopeId,run_id runId,status,ordinal_within_scope ordinalWithinScope,app_run_ordinal appRunOrdinal,json_extract(payload_json,'$.ref') ref FROM orchestration_v2_projection_checkpoints WHERE thread_id=? ORDER BY scope_id,ordinal_within_scope`)
	if err != nil {
		return d, err
	}
	for _, p := range points {
		ordinal := -1
		if p["appRunOrdinal"] != nil {
			ordinal = findInteger(p, "appRunOrdinal")
		}
		d.points = append(d.points, diffCheckpoint{scope: rawString(p, "scopeId"), ref: rawString(p, "ref"), status: rawString(p, "status"), ordinal: findInteger(p, "ordinalWithinScope"), appOrdinal: ordinal, completed: completed[rawString(p, "runId")]})
	}
	return d, nil
}

func checkpointTurnStart(ctx context.Context, cwd, from, to string) string {
	o := gitRun(ctx, cwd, 5*time.Second, "-c", "log.showSignature=false", "log", "--no-walk=unsorted", "--format=%H %P", from+"^{commit}", to+"^2")
	if o.code == 0 {
		lines := strings.SplitN(strings.TrimSpace(o.stdout), "\n", 2)
		if len(lines) == 2 {
			first, start := strings.Fields(lines[0]), strings.Fields(lines[1])
			if len(first) > 0 && len(start) > 2 && first[0] == start[2] {
				return start[0]
			}
		}
	}
	return from
}

func checkpointPatch(ctx context.Context, scope captureScope, from, to string, space bool, limit int) (string, error) {
	cwd := rawString(scope.record, "cwd")
	from = checkpointTurnStart(ctx, cwd, from, to)
	args := []string{"-c", "diff.relative=false", "-c", "diff.suppressBlankEmpty=false", "diff", "--patch", "--no-color", "--no-ext-diff", "--no-textconv", "--submodule=short", "--src-prefix=a/", "--dst-prefix=b/"}
	if space {
		args = append(args, "--ignore-all-space")
	}
	args = append(args, from+"^{commit}", to+"^{commit}")
	var batches [][]string
	if paths := (gitHistory{ctx, cwd}).authored(from, to); paths != nil {
		rows, err := checkpointNumstat(ctx, cwd, from, to, scope.exclude, space)
		n := len(rows)
		if err == nil {
			rows = authoredStats(rows, paths)
			if len(rows) != n {
				if len(rows) == 0 {
					return "", nil
				}
				batch := []string{}
				length := 0
				for _, r := range rows {
					names := []string{r.Path}
					if r.Previous != nil {
						names = []string{*r.Previous, r.Path}
					}
					size := 0
					for _, name := range names {
						size += jsLength(name) + 16
					}
					if length > 0 && length+size > 24000 {
						batches = append(batches, batch)
						batch = nil
						length = 0
					}
					for _, name := range names {
						batch = append(batch, ":(top,literal)"+name)
					}
					length += size
				}
				batches = append(batches, batch)
			}
		}
	}
	if batches == nil {
		batches = [][]string{nil}
	}
	var diff strings.Builder
	for _, batch := range batches {
		cmd := slices.Clone(args)
		if len(batch) > 0 || len(scope.exclude) > 0 {
			cmd = append(cmd, "--")
			if len(batch) == 0 {
				cmd = append(cmd, ":(top)")
			} else {
				cmd = append(cmd, batch...)
			}
			for _, p := range scope.exclude {
				cmd = append(cmd, ":(exclude,literal)"+p)
			}
		}
		out := gitExec(ctx, cwd, 30*time.Second, gitOptions{limit: limit - diff.Len() + 1, worktreeProcess: true}, cmd...)
		if out.code != 0 {
			return "", fmt.Errorf("VCS process failed in GitVcsDriver.checkpoints.diffCheckpoints: git diff (%s) exited with %d - %s", cwd, out.code, strings.TrimSpace(out.stderr))
		}
		diff.WriteString(strings.ToValidUTF8(out.stdout, "\uFFFD"))
		if diff.Len() > limit || out.outputClipped {
			text := diff.String()
			n := min(len(text), max(0, limit-len(checkpointPatchMarker)))
			for n > 0 && n < len(text) && !utf8.RuneStart(text[n]) {
				n--
			}
			return text[:n] + checkpointPatchMarker, nil
		}
	}
	return diff.String(), nil
}

func (s *Server) getCheckpointDiff(ctx context.Context, tag string, p object) (object, error) {
	id := rawString(p, "threadId")
	from, to := findInteger(p, "fromTurnCount"), findInteger(p, "toTurnCount")
	space := p["ignoreWhitespace"] != false
	full := tag == "orchestration.getFullThreadDiff"
	if full {
		from = 0
	}
	out := object{"threadId": id, "fromTurnCount": from, "toTurnCount": to, "diff": ""}
	if from == to {
		return out, nil
	}
	fail := func(kind, msg string) (object, error) {
		name, message := "OrchestrationGetTurnDiffError", "Failed to load turn diff"
		if full {
			name, message = "OrchestrationGetFullThreadDiffError", "Failed to load full thread diff"
		}
		return nil, &rpcFailure{object{"_tag": name, "message": message, "cause": namedCause(kind, msg, nil)}}
	}
	d, err := s.diffCheckpoints(ctx, id)
	if err != nil {
		return fail("CheckpointThreadNotFoundError", "Checkpoint invariant violation in CheckpointDiffQuery.getTurnDiff: Thread '"+id+"' not found.")
	}
	peak := 0
	var dest diffCheckpoint
	fromRef := ""
	inRange := map[string]bool{}
	for _, point := range d.points {
		if point.ordinal <= to {
			inRange[point.scope] = true
		}
		if !point.completed || point.status != "ready" && point.status != "missing" {
			continue
		}
		peak = max(peak, point.appOrdinal)
		if point.appOrdinal == to && dest.ref == "" {
			dest = point
		}
		if point.appOrdinal == from && point.status == "ready" && fromRef == "" {
			fromRef = point.ref
		}
	}
	if to > peak {
		return fail("CheckpointTurnRangeUnavailableError", fmt.Sprintf("Checkpoint unavailable for thread %s turn %d: Turn diff range exceeds current turn count: requested %d, current %d.", id, to, to, peak))
	}
	missingRef := func(n int) (object, error) {
		return fail("CheckpointRefUnavailableError", fmt.Sprintf("Checkpoint unavailable for thread %s turn %d: Checkpoint ref is unavailable for turn %d.", id, n, n))
	}
	if dest.ref == "" {
		return missingRef(to)
	}
	var root captureScope
	var folders []captureScope
	var hasRepositories bool
	for _, sc := range d.scopes {
		sid := rawString(sc.record, "id")
		if sid == dest.scope {
			root = sc
		}
		if from == 0 && sc.record["kind"] == "root_run" && fromRef == "" {
			fromRef = checkpointRef(sid, 0)
		}
		if sc.record["repositoryPath"] != nil {
			hasRepositories = true
			if inRange[sid] {
				folders = append(folders, sc)
			}
		}
	}
	if root.record == nil {
		return fail("CheckpointWorkspacePathMissingError", "Checkpoint invariant violation in CheckpointDiffQuery.getTurnDiff: Workspace path missing for thread '"+id+"' when computing turn diff.")
	}
	scopes := append([]captureScope{root}, folders...)
	setCheckpointExclusions(scopes)
	remaining := checkpointPatchLimit
	if dest.status == "ready" {
		if from > 0 && from == to-1 {
			for _, point := range d.points {
				if point.scope == dest.scope && point.ordinal == dest.ordinal-1 && point.status == "ready" {
					fromRef = point.ref
					break
				}
			}
		}
		if fromRef == "" {
			return missingRef(from)
		}
		diff, err := checkpointPatch(ctx, scopes[0], fromRef, dest.ref, space, remaining)
		if err != nil {
			return fail("VcsProcessExitError", err.Error())
		}
		out["diff"] = diff
		remaining = max(0, remaining-len(diff))
	}
	if hasRepositories {
		folders := []object{}
		for _, sc := range scopes[1:] {
			begin, end := "", ""
			for _, point := range d.points {
				if point.scope != sc.record["id"] || point.status != "ready" || point.ordinal < from || point.ordinal > to {
					continue
				}
				if begin == "" {
					begin = point.ref
				}
				end = point.ref
			}
			if begin == end {
				continue
			}
			patch, err := checkpointPatch(ctx, sc, begin, end, space, remaining)
			if err != nil || patch == "" {
				continue
			}
			cwd := rawString(sc.record, "cwd")
			name, hasLabel := sc.record["label"].(string)
			if !hasLabel {
				name = filepath.Base(cwd)
			}
			rel, _ := filepath.Rel(rawString(root.record, "cwd"), cwd)
			if rel == "." {
				rel = ""
			}
			folders = append(folders, object{"name": name, "repositoryPath": sc.record["repositoryPath"], "relativePath": filepath.ToSlash(rel), "diff": patch})
			remaining = max(0, remaining-len(patch))
		}
		out["repositories"] = folders
	}
	return out, nil
}
