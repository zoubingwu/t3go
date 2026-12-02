package server

import (
	"fmt"
	"strings"
)

func codexFileChangeDetails(native object) object {
	changes := arrayField(native, "changes")
	if len(changes) == 0 {
		return nil
	}
	paths := make([]object, 0, len(changes))
	var patch strings.Builder
	for _, value := range changes {
		change := asObject(value)
		path := rawString(change, "path")
		kind := asObject(change["kind"])
		entry := object{"operation": kind["type"], "path": path}
		if moved := rawString(kind, "move_path"); kind["type"] == "update" && moved != "" {
			entry["path"], entry["oldPath"] = moved, path
		}
		paths = append(paths, entry)
		diff := rawString(change, "diff")
		if len(changes) > 1 {
			diff = codexFilePatch(rawString(kind, "type"), path, rawString(entry, "path"), diff)
			if !strings.HasSuffix(diff, "\n") {
				diff += "\n"
			}
		}
		patch.WriteString(diff)
	}
	return object{"type": "file_change", "fileName": asObject(changes[0])["path"], "diffStr": patch.String(), "changes": paths}
}

func codexFilePatch(operation, oldPath, newPath, diff string) string {
	before, after := jsJSON("a/"+oldPath), jsJSON("b/"+newPath)
	header := "diff --git " + before + " " + after + "\n"
	if operation == "update" {
		if strings.HasPrefix(diff, "diff --git ") {
			return diff
		}
		if strings.HasPrefix(diff, "--- ") {
			return header + diff
		}
	} else {
		trailing := strings.HasSuffix(diff, "\n")
		lines := strings.Split(strings.TrimSuffix(diff, "\n"), "\n")
		count := fmt.Sprintf("1,%d", len(lines))
		minus, plus, marker := count, "0,0", "-"
		if operation == "add" {
			before, minus, plus, marker = "/dev/null", "0,0", count, "+"
		} else {
			after = "/dev/null"
		}
		diff = "@@ -" + minus + " +" + plus + " @@\n" + marker + strings.Join(lines, "\n"+marker) + "\n"
		if !trailing {
			diff += "\\ No newline at end of file\n"
		}
	}
	return header + "--- " + before + "\n+++ " + after + "\n" + diff
}
