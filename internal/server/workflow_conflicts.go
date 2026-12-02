package server

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"t3go/internal/workflows"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

type workflowConflict struct {
	problem definitionProblem
	files   []string
	clash   bool
}

func workflowConflicts(next, previous definitionSet, runs []string) []workflowConflict {
	names := slices.Collect(maps.Keys(next))
	collate.New(language.English).SortStrings(names)
	owners := map[string][]string{}
	var tags []string
	for _, name := range names {
		for _, def := range next[name] {
			tag := def.Tag
			if _, ok := owners[tag]; !ok {
				tags = append(tags, tag)
			}
			owners[tag] = append(owners[tag], name)
		}
	}
	var conflicts []workflowConflict
	for _, tag := range tags {
		files := owners[tag]
		if len(files) < 2 {
			continue
		}
		files = slices.Compact(slices.Clone(files))
		message := fmt.Sprintf("%s is defined twice, in %s. A workflow's name and version name one body.", tag, strings.Join(files, " and "))
		conflicts = append(conflicts, workflowConflict{definitionProblem{Message: message}, files, true})
	}
	counts := map[string]int{}
	var waiting []string
	for _, tag := range runs {
		if len(owners[tag]) != 0 {
			continue
		}
		if counts[tag] == 0 {
			waiting = append(waiting, tag)
		}
		counts[tag]++
	}
	for _, tag := range waiting {
		n := counts[tag]
		verb := "have"
		if n == 1 {
			verb = "has"
		}
		message := fmt.Sprintf("%s is no longer defined, and %d of its runs %s not ended. Keep that version until they end, or cancel them first.", tag, n, verb)
		var files []string
		for _, name := range slices.Sorted(maps.Keys(previous)) {
			if slices.ContainsFunc(previous[name], func(d workflows.Definition) bool { return d.Tag == tag }) {
				files = append(files, name)
			}
		}
		conflicts = append(conflicts, workflowConflict{definitionProblem{Message: message}, files, false})
	}
	return conflicts
}

func (f *workflowFiles) reconcile(runs []string) {
	clear(f.held)
	for {
		next := maps.Clone(f.good)
		for name, tags := range f.pending {
			if len(f.held[name]) > 0 {
				continue
			}
			if tags == nil {
				delete(next, name)
			} else {
				next[name] = tags
			}
		}
		conflicts := workflowConflicts(next, f.good, runs)
		blocked := false
		for _, c := range conflicts {
			var changed []string
			for _, name := range c.files {
				if _, ok := f.pending[name]; ok && len(f.held[name]) == 0 {
					changed = append(changed, name)
				}
			}
			if c.clash && len(changed) == len(c.files) {
				changed = changed[1:]
			}
			for _, name := range changed {
				p := c.problem
				p.File = name
				f.held[name] = append(f.held[name], p)
				blocked = true
			}
		}
		if blocked {
			continue
		}
		f.standing = nil
		for _, c := range conflicts {
			f.standing = append(f.standing, c.problem)
		}
		f.good = next
		for name := range f.pending {
			if len(f.held[name]) == 0 {
				delete(f.pending, name)
			}
		}
		return
	}
}
