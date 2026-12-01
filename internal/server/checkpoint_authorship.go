package server

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

var checkpointRefMove = regexp.MustCompile(`(?i)^(?:$|(?:checkout|reset|branch|clone|fetch)\b|[^:]*\((?:start|finish|abort|reset)\): |(?:merge|pull|rebase|cherry-pick)\b[^()]*: fast-forward$)`)

type gitHistory struct {
	ctx context.Context
	cwd string
}

func (h gitHistory) read(stdin string, args ...string) (string, error) {
	args = append([]string{"-c", "log.showSignature=false", "-c", "diff.relative=false"}, args...)
	return checkpointGit(h.ctx, h.cwd, gitOptions{stdin: stdin}, args...)
}

func (h gitHistory) paths(set map[string]bool, stdin string, args ...string) error {
	raw, err := h.read(stdin, append(args, "--name-only", "-z", "--no-renames", "--no-ext-diff")...)
	if err != nil {
		return err
	}
	for p := range strings.SplitSeq(raw, "\x00") {
		if p != "" {
			set[p] = true
		}
	}
	return nil
}

func (h gitHistory) containingRefs(commits []string, namespace string) ([]string, error) {
	if len(commits) == 0 {
		return nil, nil
	}
	set := map[string]bool{}
	for _, v := range commits {
		set[v] = true
	}
	lines, err := h.read(strings.Join(commits, "\n")+"\n", "rev-list", "--no-walk=unsorted", "--parents", "--stdin")
	if err != nil {
		return nil, err
	}
	var roots []string
	for l := range strings.SplitSeq(lines, "\n") {
		fields := strings.Fields(l)
		if len(fields) > 0 && !slices.ContainsFunc(fields[1:], func(s string) bool { return set[s] }) {
			roots = append(roots, fields[0])
		}
	}
	refs := map[string]bool{}
	for chunk := range slices.Chunk(roots, 256) {
		args := []string{"for-each-ref", "--format=%(refname)"}
		for _, oid := range chunk {
			args = append(args, "--contains", oid)
		}
		o, err := h.read("", append(args, namespace)...)
		if err != nil || !utf8.ValidString(o) {
			return nil, fmt.Errorf("cannot list checkpoint refs in %s", namespace)
		}
		for ref := range strings.SplitSeq(o, "\n") {
			if ref != "" {
				refs[ref] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(refs)), nil
}

func checkpointReflogEvidence(lines string, remote bool) map[string]bool {
	selected := map[string]bool{}
	for l := range strings.SplitSeq(lines, "\n") {
		oid, rest, ok := strings.Cut(l, " ")
		if !ok {
			continue
		}
		ref, subject, _ := strings.Cut(rest, " ")
		if strings.HasPrefix(ref, "refs/remotes/") != remote {
			continue
		}
		if remote && subject != "update by push" || !remote && !checkpointRefMove.MatchString(subject) {
			selected[oid] = true
		}
	}
	return selected
}

func (h gitHistory) importedCommits(candidates []string, start, stamp string) (map[string]bool, error) {
	refs, err := h.containingRefs(candidates, "refs/remotes")
	if err != nil || len(refs) == 0 {
		return nil, err
	}
	walk := func(refs []string, args ...string) (string, error) {
		args = append([]string{"log", "--walk-reflogs", "--max-age=" + stamp, "--format=%H %gD %gs", "--ignore-missing", "--stdin"}, args...)
		return h.read(strings.Join(refs, "\n")+"\n", args...)
	}
	remote, err := walk(refs)
	if err != nil {
		return nil, err
	}
	tips := slices.Collect(maps.Keys(checkpointReflogEvidence(remote, true)))
	if len(tips) == 0 {
		return nil, nil
	}
	o, err := h.read(strings.Join(append(tips, "^"+start), "\n")+"\n", "rev-list", "--max-age="+stamp, "--stdin")
	if err != nil {
		return nil, err
	}
	imported := map[string]bool{}
	for _, oid := range strings.Fields(o) {
		imported[oid] = true
	}
	var fetched []string
	for _, oid := range candidates {
		if imported[oid] {
			fetched = append(fetched, oid)
		}
	}
	if len(fetched) == 0 {
		return nil, nil
	}
	localRefs, err := h.containingRefs(fetched, "refs/heads")
	if err != nil {
		return nil, err
	}
	local, err := walk(localRefs, "--exclude=refs/*", "--all")
	if err != nil {
		return nil, err
	}
	for oid := range checkpointReflogEvidence(local, false) {
		delete(imported, oid)
	}
	return imported, nil
}

func (h gitHistory) commitPaths(set map[string]bool, remerge bool, stdin string, rev ...string) error {
	args := append([]string{"log", "--format="}, rev...)
	if remerge {
		return h.paths(set, stdin, append(args, "--diff-merges=remerge")...)
	}
	if err := h.paths(set, stdin, append(args, "--cc")...); err != nil {
		return err
	}
	lines, err := h.read(stdin, append([]string{"rev-list", "--merges", "--parents"}, rev...)...)
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(lines, "\n") {
		commit := strings.Fields(line)
		if len(commit) < 3 {
			continue
		}
		base, err := h.read("", append([]string{"merge-base", "--octopus"}, commit[1:]...)...)
		if err != nil || base == "" {
			continue
		}
		count := map[string]int{}
		for _, parent := range commit[1:] {
			changed := map[string]bool{}
			if err = h.paths(changed, "", "diff", base, parent); err != nil {
				return err
			}
			for p := range changed {
				count[p]++
				if count[p] > 1 {
					set[p] = true
				}
			}
		}
	}
	return nil
}

// Preserve unstaged edits at either endpoint and commits made by the turn.
// Remote-tracking reflogs identify the history a fetch brought in.
func (h gitHistory) authored(from, to string) map[string]bool {
	out, err := h.read("", "log", "--no-walk=unsorted", "--format=%ct %P", from+"^{commit}", to+"^{commit}")
	if err != nil {
		return nil
	}
	lines := strings.Split(out, "\n")
	if len(lines) != 2 {
		return nil
	}
	first, last := strings.Fields(lines[0]), strings.Fields(lines[1])
	if len(first) < 2 || len(last) < 2 || first[1] == last[1] {
		return nil
	}
	start, end, stamp := first[1], last[1], first[0]
	recent, err := h.read("", "rev-list", "--max-age="+stamp, start+".."+end)
	if err != nil {
		return nil
	}
	commits := strings.Fields(recent)
	unknown := commits
	if len(commits) > 0 && len(commits) <= 512 {
		out, err := h.read("", "log", "--walk-reflogs", "--max-count=512", "HEAD", "--since=@"+stamp, "--format=%H %gD %gs")
		if err == nil {
			local := checkpointReflogEvidence(out, false)
			unknown = slices.DeleteFunc(slices.Clone(commits), func(c string) bool { return local[c] })
		}
	}
	imported, _ := h.importedCommits(unknown, start, stamp)
	localEvidence := map[string]bool{}
	for _, v := range unknown {
		localEvidence[v] = true
	}
	own := slices.DeleteFunc(commits, func(oid string) bool { return localEvidence[oid] && imported[oid] })
	set := map[string]bool{}
	if h.paths(set, "", "diff", start, from) != nil || h.paths(set, "", "diff", end, to) != nil {
		return nil
	}
	ver, _ := h.read("", "version")
	version := strings.Split(strings.TrimPrefix(ver, "git version "), ".")
	var remerge bool
	if len(version) >= 2 {
		major, _ := strconv.Atoi(version[0])
		minor, _ := strconv.Atoi(version[1])
		remerge = major > 2 || major == 2 && minor >= 36
	}
	if h.commitPaths(set, remerge, "", end+".."+start) != nil {
		return nil
	}
	if len(own) > 0 && h.commitPaths(set, remerge, strings.Join(own, "\n")+"\n", "--no-walk=unsorted", "--stdin") != nil {
		return nil
	}
	return set
}
