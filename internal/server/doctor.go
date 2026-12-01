package server

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/term"
)

//go:embed doctor_help.txt
var doctorHelp string

type doctorOptions struct {
	base     string
	fix, dry bool
}

const doctorBoolValues = `"true" | "yes" | "on" | "1" | "y" | "false" | "no" | "off" | "0" | "n"`

func doctorBool(value string) (bool, bool) {
	switch value {
	case "true", "yes", "on", "1", "y":
		return true, true
	case "false", "no", "off", "0", "n":
		return false, true
	}
	return false, false
}

func DoctorCLI(ctx context.Context, args []string, version string) error {
	var opts doctorOptions
	opts.base = os.Getenv("T3CODE_HOME")
	var positional, problems []string
	seen := map[string]int{}
	flags, help, versionOnly := true, false, false
	for i := 0; i < len(args); i++ {
		word := args[i]
		if flags && word == "--" {
			flags = false
			continue
		}
		if !flags || !strings.HasPrefix(word, "-") {
			positional = append(positional, jsJSON(word))
			continue
		}
		name, v, has := strings.Cut(word, "=")
		switch name {
		case "--help", "-h":
			help = true
			continue
		case "--version", "-v":
			versionOnly = true
			continue
		case "--base-dir", "--log-level":
			if !has {
				if i+1 == len(args) || strings.HasPrefix(args[i+1], "-") {
					expected := "string"
					if name == "--log-level" {
						expected = "all | trace | debug | info | warn | warning | error | fatal | none"
					}
					problems = append(problems, "Missing value for flag "+name+". Expected: "+expected)
					continue
				}
				i++
				v = args[i]
			}
			if name == "--base-dir" {
				opts.base = v
			} else if !slices.Contains(strings.Fields("all trace debug info warn warning error fatal none"), v) {
				problems = append(problems, "Invalid value for flag "+name+": "+jsJSON(v)+`. Expected: "all" | "trace" | "debug" | "info" | "warn" | "warning" | "error" | "fatal" | "none"`)
			}
		case "--fix", "--dry-run", "--no-fix", "--no-dry-run":
			positive := !strings.HasPrefix(name, "--no-")
			name = strings.Replace(name, "--no-", "--", 1)
			if !has && i+1 < len(args) {
				if _, ok := doctorBool(args[i+1]); ok {
					i++
					v = args[i]
					has = true
				}
			}
			val := positive
			if has {
				var ok bool
				val, ok = doctorBool(v)
				switch {
				case !positive:
					problems = append(problems, "Invalid value for flag "+name+": "+jsJSON(v)+". Expected: omit the value and use "+word+" by itself to set "+name+" to false")
				case v == "":
					problems = append(problems, "Missing value for flag "+name+". Expected "+doctorBoolValues)
				case !ok:
					problems = append(problems, "Invalid value for flag "+name+": "+jsJSON(v)+". Expected "+doctorBoolValues)
				}
			}
			if name == "--fix" {
				opts.fix = val
			} else {
				opts.dry = val
			}
		default:
			problems = append(problems, "Unrecognized flag: "+name+" in command t3go doctor")
			continue
		}
		seen[name]++
	}
	if help {
		fmt.Print(doctorHelp)
		return nil
	}
	if versionOnly {
		fmt.Println("t3go v" + version)
		return nil
	}
	for _, name := range []string{"--base-dir", "--fix", "--dry-run", "--log-level"} {
		if n := seen[name]; n > 1 {
			problems = append(problems, fmt.Sprintf("Invalid value for flag %s: \"%d occurrences\". Expected: at most 1 value", name, n))
		}
	}
	if len(positional) > 0 {
		noun := "argument"
		if len(positional) > 1 {
			noun += "s"
		}
		problems = append(problems, "Unexpected positional "+noun+": "+strings.Join(positional, ", "))
	}
	if len(problems) > 0 {
		header := "ERROR"
		if len(problems) > 1 {
			header += "S"
		}
		fmt.Print(doctorHelp)
		fmt.Fprintf(os.Stderr, "\n%s\n  %s\n", header, strings.Join(problems, "\n  "))
		return ErrCLIReported
	}
	if err := runDoctor(ctx, opts); err != nil {
		fmt.Printf("[%s] ERROR (#2): %s\n", time.Now().Format("15:04:05.000"), err)
		return ErrCLIReported
	}
	return nil
}
func doctorSize(n int64) string {
	k := (n + 1023) / 1024
	// All divisors are powers of two. Round positive ties as JavaScript's toFixed does.
	m := math.Floor(float64(n)/1048576*10+0.5) / 10
	if m >= 1024 {
		return fmt.Sprintf("%.2f GiB", math.Floor(float64(n)/(1<<30)*100+0.5)/100)
	}
	if k >= 1024 {
		return fmt.Sprintf("%.1f MiB", m)
	}
	return fmt.Sprintf("%d KiB", k)
}

type doctorRepair struct {
	title, description  string
	recommended, legacy bool
}

func doctorRepairs(s doctorInspection) []doctorRepair {
	var actions []doctorRepair
	if !s.incremental || s.free != 0 {
		desc := "Returns unused space to disk."
		if !s.incremental {
			desc = "Returns unused space to disk and turns on automatic shrinking."
		}
		actions = append(actions, doctorRepair{"Reclaim database space", fmt.Sprintf("%s\n  Rewrites the whole %s database, which can take more than an hour on a large database or slow disk.\n  Pauses the background service, if installed, while it runs and may need temporary disk space.", desc, doctorSize(s.bytes)), !s.incremental || s.free >= 1<<30, false})
	}
	if s.legacySize != nil && s.legacy != nil && !s.legacy.missing() {
		actions = append(actions, doctorRepair{"Delete the database from before 0.1.0", "Frees " + doctorSize(*s.legacySize) + ".\n  Warning: after this, a T3 Code version before 0.1.0 starts with no threads or settings, so you can no longer roll back.", false, true})
	}
	return actions
}
func (r doctorRepair) label() string {
	if r.recommended {
		return r.title + " (recommended)"
	}
	return r.title
}
func chooseRepairs(actions []doctorRepair) ([]doctorRepair, error) {
	fd := int(os.Stdin.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return nil, err
	}
	defer term.Restore(fd, old)
	selected := make([]bool, len(actions))
	for i, r := range actions {
		selected[i] = r.recommended
	}
	cursor := 0
	count := len(actions) + 2
	draw := func() {
		all := !slices.Contains(selected, false)
		first := "Select All"
		if all {
			first = "Select None"
		}
		labels := []string{first, "Inverse Selection"}
		for i, r := range actions {
			box := "☐"
			if selected[i] {
				box = "☒"
			}
			labels = append(labels, box+" "+r.label())
		}
		fmt.Print("\x1b[?25l? Choose repairs to run ›\r\n")
		for i, label := range labels {
			if i == cursor {
				fmt.Print("\x1b[4m")
			}
			fmt.Print(label)
			if i == cursor {
				fmt.Print("\x1b[0m")
			}
			fmt.Print("\r\n")
		}
	}
	defer fmt.Print("\x1b[?25h")
	in := bufio.NewReader(os.Stdin)
	for {
		draw()
		key, e := in.ReadByte()
		if e != nil {
			return nil, e
		}
		switch key {
		case 3, 4:
			return nil, nil
		case '\r', '\n':
			var out []doctorRepair
			for i, r := range actions {
				if selected[i] {
					out = append(out, r)
				}
			}
			names := make([]string, len(out))
			for i, r := range out {
				names[i] = r.label()
			}
			fmt.Printf("\x1b[%dA\r\x1b[J✔ Choose repairs to run … %s\r\n", count+1, strings.Join(names, ", "))
			return out, nil
		case ' ':
			switch cursor {
			case 0:
				next := slices.Contains(selected, false)
				for i := range selected {
					selected[i] = next
				}
			case 1:
				for i := range selected {
					selected[i] = !selected[i]
				}
			default:
				selected[cursor-2] = !selected[cursor-2]
			}
		case 27:
			// Read only the rest of a terminal arrow-key sequence already in the buffer.
			if in.Buffered() >= 2 {
				b, _ := in.ReadByte()
				end, _ := in.ReadByte()
				if b == '[' {
					switch end {
					case 'A':
						cursor = (cursor + count - 1) % count
					case 'B':
						cursor = (cursor + 1) % count
					}
				}
			}
		case 'j', '\t':
			cursor = (cursor + 1) % count
		case 'k':
			cursor = (cursor + count - 1) % count
		}
		fmt.Printf("\x1b[%dA\r\x1b[J", count+1)
	}
}
func prepareCLIPaths(dir string) error {
	base := filepath.Dir(dir)
	for _, d := range []string{filepath.Join(base, "caches"), filepath.Join(base, "worktrees"), filepath.Join(dir, "attachments"), filepath.Join(dir, "logs", "provider"), filepath.Join(dir, "logs", "terminals")} {
		if err := os.MkdirAll(d, 0777); err != nil {
			return err
		}
	}
	sweepPending(filepath.Join(dir, "attachments"), time.Now())
	return nil
}

func runDoctor(ctx context.Context, opts doctorOptions) error {
	base := strings.TrimSpace(opts.base)
	variant := "userdata"
	if base == "" {
		base = "~/.t3"
		if os.Getenv("VITE_DEV_SERVER_URL") != "" {
			variant = "dev"
		}
	}
	base = absDir(expandHome(base))
	dir := filepath.Join(base, variant)
	path := filepath.Join(dir, "statev2.sqlite")
	if err := prepareCLIPaths(dir); err != nil {
		return err
	}
	s, err := inspectDatabase(ctx, path)
	if err != nil {
		return err
	}
	fmt.Printf("Database: %s, %s reclaimable.\n", doctorSize(s.bytes), doctorSize(s.free))
	if s.legacySize != nil {
		fmt.Printf("Database from before 0.1.0: %s, kept for rolling back.\n", doctorSize(*s.legacySize))
		if s.legacy == nil {
			fmt.Println("  Could not check for missing projects or threads. Keep the old database.")
		} else if s.legacy.missing() {
			fmt.Println("  " + s.legacy.message())
		}
	}
	actions := doctorRepairs(s)
	if len(actions) == 0 {
		fmt.Println("Nothing to repair.")
		return nil
	}
	for _, r := range actions {
		fmt.Printf("\n%s\n  %s\n", r.label(), r.description)
	}
	if opts.dry {
		fmt.Println("\nDry run: nothing changed.")
		return nil
	}
	if opts.fix {
		actions = slices.DeleteFunc(actions, func(r doctorRepair) bool { return !r.recommended })
	} else {
		if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
			fmt.Println("\nRun in a terminal to choose repairs, or pass --fix for the recommended ones.")
			return nil
		}
		actions, err = chooseRepairs(actions)
		if err != nil {
			return err
		}
	}
	if len(actions) == 0 {
		if opts.fix {
			fmt.Println("No recommended repairs; nothing changed.")
		} else {
			fmt.Println("No repairs selected; nothing changed.")
		}
		return nil
	}
	for _, r := range actions {
		if r.legacy {
			if err := removeLegacyDatabase(ctx, path); err != nil {
				return err
			}
			fmt.Println("\nDeleted the database from before 0.1.0.")
			continue
		}
		fmt.Println("\nReclaiming database space. Each step is shown as it starts.")
		start := time.Now()
		if err := withDoctorServiceStopped(ctx, base, func() error { return doctorCompact(ctx, path, start) }); err != nil {
			return err
		}
	}
	return nil
}
func doctorCompact(ctx context.Context, path string, start time.Time) error {
	dir := filepath.Dir(path)
	var lock store
	defer lock.close()
	if err := lock.holdOwnershipLock(dir); err != nil {
		if !errors.Is(err, ErrOwned) {
			return err
		}
		var state object
		raw, _ := os.ReadFile(filepath.Join(dir, "server-runtime.json"))
		if json.Unmarshal(raw, &state) == nil && validRuntimeRecord(state) && processAlive(int(state["pid"].(float64))) {
			suffix := ", which the background service did not start,"
			if state["serviceManaged"] == true {
				suffix = ""
			}
			return &doctorError{"DatabaseInUseError", fmt.Sprintf("Stop T3 Code server process %.0f%s before repairing the database.", state["pid"], suffix)}
		}
		return busyDatabase
	}
	elapsed := func() string { s := int(time.Since(start).Seconds()); return fmt.Sprintf("%d:%02d", s/60, s%60) }
	b, a, n, err := compactDatabase(ctx, path, func(label string) { fmt.Printf("  [%s] %s\n", elapsed(), label) })
	if err != nil {
		return err
	}
	fmt.Printf("Done in %s: %s -> %s, %d superseded events removed.\n", elapsed(), doctorSize(b), doctorSize(a), n)
	return nil
}
