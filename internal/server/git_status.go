package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

func emptyGitLocal() object {
	return object{"isRepo": false, "hasPrimaryRemote": false, "isDefaultRef": false, "refName": nil, "hasWorkingTreeChanges": false, "workingTree": object{"files": []object{}, "insertions": 0, "deletions": 0}}
}
func emptyGitRemote() object {
	return object{"hasUpstream": false, "aheadCount": 0, "behindCount": 0, "aheadOfDefaultCount": 0, "pr": nil}
}
func gitStatusDigest(ctx context.Context, cwd, common string) string {
	if common == "" {
		return ""
	}
	refs := gitRun(ctx, cwd, 5*time.Second, "show-ref", "--head")
	if refs.code != 0 || refs.outputClipped {
		return ""
	}
	sym := gitRun(ctx, cwd, 5*time.Second, "symbolic-ref", "--quiet", "HEAD")
	if sym.code != 0 && sym.code != 1 {
		return ""
	}
	shallow, err := os.ReadFile(filepath.Join(common, "shallow"))
	if err != nil && !os.IsNotExist(err) {
		return ""
	}
	paths := gitWorktrees(ctx, cwd, common)
	lines := make([]string, 0, len(paths))
	for branch, path := range paths {
		raw, _ := json.Marshal([]string{branch, path})
		line, _ := legacyJSONStringify(raw)
		lines = append(lines, line)
	}
	slices.SortFunc(lines, func(a, b string) int { return slices.Compare(utf16.Encode([]rune(a)), utf16.Encode([]rune(b))) })
	hash := sha256.Sum256([]byte(refs.stdout + "\x00" + sym.stdout + "\x00" + string(shallow) + "\x00" + strings.Join(lines, "\n")))
	return hex.EncodeToString(hash[:16])
}

type statusFiles struct {
	name             string
	changed          bool
	paths, untracked []string
}

func parseStatusRecords(text string) statusFiles {
	files := statusFiles{}
	rows := strings.Split(text, "\x00")
	for i := 0; i < len(rows); i++ {
		line := rows[i]
		if branch, ok := strings.CutPrefix(line, "# branch.head "); ok {
			if branch != "(detached)" && branch != "(unknown)" {
				files.name = branch
			}
			continue
		}
		if line == "" || line[0] == '#' {
			continue
		}
		files.changed = true
		n := 0
		switch line[0] {
		case '1':
			n = 8
		case '2':
			n = 9
		case 'u':
			n = 10
		case '?', '!':
			n = 1
		default:
			continue
		}
		parts := strings.SplitN(line, " ", n+1)
		if len(parts) != n+1 {
			continue
		}
		path := parts[n]
		files.paths = append(files.paths, path)
		if line[0] == '?' {
			files.untracked = append(files.untracked, path)
		}
		if line[0] == '2' && i+1 < len(rows) {
			i++
			files.paths = append(files.paths, rows[i])
		}
	}
	return files
}
func statusNumstat(ctx context.Context, cwd, ref string, idx reviewIndex) ([]reviewStat, gitOutput) {
	args := []string{"diff-index", "-M", "--numstat", "-z", ref, "--"}
	o := gitExec(ctx, cwd, 30*time.Second, idx.options(reviewMetaLimit), args...)
	if o.code != 0 && ref == "HEAD" && strings.Contains(strings.ToLower(o.stderr), "bad revision 'head'") {
		args[4] = gitRead(ctx, cwd, "hash-object", "-t", "tree", "--stdin")
		o = gitExec(ctx, cwd, 30*time.Second, idx.options(reviewMetaLimit), args...)
	}
	return parseReviewStats(reviewGitText(o.stdout, o.outputClipped)), o
}
func branchChangeTotals(ctx context.Context, root, branch string, roots []string) object {
	b, e := mergeReviewBase(ctx, root, branch, "")
	if e != nil {
		return nil
	}
	if branch != "" && gitRun(ctx, root, 5*time.Second, "show-ref", "--verify", "--quiet", "refs/heads/"+branch).code != 0 {
		b = reviewBase{ref: "HEAD"}
	}
	idx := reviewIndex{}
	if len(roots) > 0 {
		specs := []string{}
		size := 0
		for _, r := range roots {
			size += jsLength(r) + 16
			specs = append(specs, ":(top,literal)"+r)
		}
		if len(roots) > 128 || size >= 8000 {
			specs = nil
		}
		idx, e = prepareReviewIndex(ctx, root, specs, "")
		if e != nil {
			return nil
		}
		defer idx.close()
		if idx.omitted {
			return nil
		}
	}
	stats, o := statusNumstat(ctx, root, b.ref, idx)
	if o.code != 0 || o.outputClipped {
		return nil
	}
	add, del := 0, 0
	for _, v := range stats {
		add += v.Add
		del += v.Del
	}
	return object{"baseRef": reviewNull(b.name), "insertions": add, "deletions": del}
}
func statusProcessError(o gitOutput, operation, cwd, detail string, n int) error {
	e := o.failure("GitVcsDriver.statusDetails."+operation, cwd, detail, n)
	delete(e.value, "reason")
	return e
}
func readGitLocal(ctx context.Context, cwd string, totals bool) (object, error) {
	local := emptyGitLocal()
	root := gitRead(ctx, cwd, "rev-parse", "--show-toplevel")
	if root == "" {
		return local, nil
	}
	index := gitRead(ctx, cwd, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if _, e := os.Stat(index + ".lock"); index != "" && e == nil {
		return nil, reviewError("statusDetails.indexPath", cwd, "git", "Git index is locked. Status will resume when the index lock is removed.")
	}
	args := []string{"status", "--porcelain=2", "--branch", "-z"}
	show := strings.ToLower(gitRead(ctx, cwd, "config", "--get", "status.showUntrackedFiles"))
	if show != "" && !slices.Contains([]string{"normal", "all", "true", "yes", "on", "1"}, show) {
		args = append(args, "--untracked-files=normal")
	}
	args = append(args, "--no-ahead-behind")
	o := gitRun(ctx, cwd, 30*time.Second, args...)
	if o.code != 0 {
		return nil, statusProcessError(o, "status", cwd, "Git status failed.", len(args))
	}
	files := parseStatusRecords(reviewGitText(o.stdout, false))
	stats, o := statusNumstat(ctx, cwd, "HEAD", reviewIndex{})
	if o.code != 0 {
		return nil, statusProcessError(o, "numstat", cwd, "git diff-index HEAD --numstat failed.", 6)
	}
	rows := []object{}
	byPath := map[string]object{}
	add, del := 0, 0
	for _, v := range stats {
		row := byPath[v.Path]
		if row == nil {
			row = object{"path": v.Path, "insertions": 0, "deletions": 0}
			byPath[v.Path] = row
			rows = append(rows, row)
		}
		row["insertions"] = row["insertions"].(int) + v.Add
		row["deletions"] = row["deletions"].(int) + v.Del
		add += v.Add
		del += v.Del
	}
	for _, path := range files.paths {
		if byPath[path] == nil {
			row := object{"path": path, "insertions": 0, "deletions": 0}
			rows = append(rows, row)
			byPath[path] = row
		}
	}
	sortedEntries(rows, "path")
	local["isRepo"] = true
	local["refName"] = reviewNull(files.name)
	local["hasWorkingTreeChanges"] = files.changed
	local["workingTree"] = object{"rootPath": root, "insertions": add, "deletions": del, "files": rows}
	primary := primaryWorktreeRemote(ctx, cwd)
	def := ""
	if primary != "" {
		local["hasPrimaryRemote"] = true
		def = statusDefaultBranch(ctx, cwd, primary)
		if info := gitHostingProvider(ctx, cwd, files.name); info != nil {
			local["sourceControlProvider"] = info
		}
	}
	local["isDefaultRef"] = files.name != "" && (files.name == def || (def == "" && (files.name == "main" || files.name == "master")))
	if totals {
		if b := branchChangeTotals(ctx, root, files.name, files.untracked); b != nil {
			local["branchChanges"] = b
		}
	}
	return local, nil
}
func statusDefaultBranch(ctx context.Context, cwd, remote string) string {
	prefix := "refs/remotes/" + remote + "/"
	ref := gitRead(ctx, cwd, "rev-parse", "--verify", "--quiet", "--symbolic-full-name", prefix+"HEAD")
	return strings.TrimPrefix(ref, prefix)
}

func readGitRemote(ctx context.Context, cwd string, local object) object {
	if local["isRepo"] != true {
		return nil
	}
	v := emptyGitRemote()
	branch := rawString(local, "refName")
	if branch == "" {
		return v
	}
	upstream := gitRead(ctx, cwd, "rev-parse", "--symbolic-full-name", "@{upstream}")
	has := upstream != ""
	v["hasUpstream"] = has
	if has {
		counts := strings.Fields(gitRead(ctx, cwd, "rev-list", "--left-right", "--count", "HEAD...@{upstream}"))
		if len(counts) == 2 {
			v["aheadCount"], _ = strconv.Atoi(counts[0])
			v["behindCount"], _ = strconv.Atoi(counts[1])
		}
	}
	if !has || local["isDefaultRef"] != true {
		b := existingReviewBase(ctx, cwd, branch, false)
		ahead := 0
		if b.ref != "" {
			ahead, _ = strconv.Atoi(gitRead(ctx, cwd, "rev-list", "--count", "--end-of-options", b.ref+"..HEAD"))
		}
		if !has {
			v["aheadCount"] = ahead
		}
		if local["isDefaultRef"] != true {
			v["aheadOfDefaultCount"] = ahead
		}
	}
	return v
}
