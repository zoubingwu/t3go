package server

import (
	"context"
	"strconv"
	"strings"
)

type checkpointMove struct {
	oid, reason string
	time        int64
}
type checkpointMoves []checkpointMove

func checkpointHeadMoves(ctx context.Context, cwd string) checkpointMoves {
	out := gitRead(ctx, cwd, "-c", "log.showSignature=false", "log", "--walk-reflogs", "-n", "512", "--date=unix", "--format=%H %gd %gs", "HEAD", "--")
	var moves checkpointMoves
	for line := range strings.SplitSeq(out, "\n") {
		oid, tail, ok := strings.Cut(line, " HEAD@{")
		if !ok {
			continue
		}
		val, reason, ok := strings.Cut(tail, "} ")
		stamp, err := strconv.ParseInt(val, 10, 64)
		if ok && err == nil {
			moves = append(moves, checkpointMove{oid, reason, stamp})
		}
	}
	return moves
}

const checkpointMark = "T3-Head-Moved-At: "

func (moves checkpointMoves) mark(head string, at int64) string {
	var first int64
	count := 0
	for _, m := range moves {
		if at > 0 && m.time > at {
			continue
		}
		if count == 0 {
			if m.oid != head {
				return ""
			}
			first = m.time
		}
		if m.time == first {
			count++
		}
	}
	if count == 0 {
		return ""
	}
	return "\n\n" + checkpointMark + strconv.FormatInt(first, 10) + " " + strconv.Itoa(count)
}

// Replay only checkout movements on top of the previous turn's working tree.
// This keeps files imported by a switch out of the turn's patch.
func (i checkpointIndex) afterBranchSwitch(moves checkpointMoves, previous, ref string) string {
	out, err := i.git("", "-c", "log.showSignature=false", "log", "--no-walk", "--format=%H %T %ct %P%n%B", previous+"^{commit}")
	if err != nil {
		return ""
	}
	line, msg, _ := strings.Cut(out, "\n")
	record := strings.Fields(line)
	if len(record) < 4 {
		return ""
	}
	var stamp int64
	var count int
	for l := range strings.SplitSeq(msg, "\n") {
		if v, ok := strings.CutPrefix(l, checkpointMark); ok {
			parts := strings.Fields(v)
			if len(parts) != 2 {
				return ""
			}
			stamp, err = strconv.ParseInt(parts[0], 10, 64)
			if err != nil {
				return ""
			}
			count, err = strconv.Atoi(parts[1])
			if err != nil {
				return ""
			}
			break
		}
	}
	if count < 1 {
		return ""
	}
	oldest := -1
	for j, m := range moves {
		if m.time == stamp {
			oldest = j
		}
	}
	since := oldest - count + 1
	if oldest == 511 || since < 0 || since >= len(moves) || moves[since].oid != record[3] {
		return ""
	}
	landed := ""
	for j := since - 1; j >= 0; j-- {
		m, from := moves[j], moves[j+1].oid
		if from == m.oid || !strings.HasPrefix(m.reason, "checkout: moving from ") {
			continue
		}
		if landed == "" {
			if _, err = i.git("", "-c", "index.sparse=false", "read-tree", record[1]); err != nil {
				return ""
			}
		}
		landed = m.oid
		raw, err := i.git("", "diff-tree", "-r", "--no-renames", "--no-abbrev", "-z", from, m.oid)
		if err != nil {
			return ""
		}
		records := strings.Split(raw, "\x00")
		var info strings.Builder
		for k := 0; k+1 < len(records); k += 2 {
			f := strings.Fields(records[k])
			if len(f) != 5 {
				return ""
			}
			if f[0] == ":160000" || f[1] == "160000" {
				continue
			}
			info.WriteString(f[1] + " " + f[3] + "\t" + records[k+1])
			info.WriteByte(0)
		}
		if info.Len() > 0 {
			if _, err = i.git(info.String(), "-c", "index.sparse=false", "update-index", "-z", "--index-info"); err != nil {
				return ""
			}
		}
	}
	if landed == "" {
		return ""
	}
	tree, err := i.git("", "write-tree")
	if err != nil || tree == "" || tree == record[1] {
		return ""
	}
	i.opt.env = append(i.opt.env, "GIT_COMMITTER_DATE="+record[2]+" +0000")
	oid, err := i.git("", "commit-tree", tree, "-p", landed, "-p", record[0], "-m", "t3 checkpoint turn start ref="+ref)
	if err != nil {
		return ""
	}
	return oid
}
