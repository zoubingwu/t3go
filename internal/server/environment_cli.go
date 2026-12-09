package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
)

func EnvironmentCLI(ctx context.Context, args []string, version string) error {
	help := cliGroupHelp("environment")
	accessModes := append([]string{"read-only"}, mcpRuntimeModes...)
	cmd, err := parseCLIGroup(args, version, "t3go environment", help, map[string]cliSubcommand{
		"name":   {flags: strings.Fields("--base-dir --reset"), boolean: []string{"--reset"}, argument: "name", optionalArgument: true},
		"list":   {flags: strings.Fields("--base-dir --dev-url --json"), boolean: []string{"--json"}},
		"link":   {flags: strings.Fields("--base-dir --dev-url --url --pairing-code --from --access"), repeated: []string{"--url"}, argument: "url", optionalArgument: true, expected: map[string]string{"--access": strings.Join(accessModes, " | ")}},
		"unlink": {flags: strings.Fields("--base-dir --dev-url"), argument: "environment-id"},
	})
	if err != nil || cmd == nil {
		return err
	}
	opts, err := authOptions(cmd, help, "")
	if err != nil {
		return err
	}
	if cmd.sub == "name" {
		return environmentNameCommand(opts.dir, cmd)
	}
	access := "approval-required"
	if v := cmd.values["--access"]; len(v) > 0 {
		access = v[0]
		if !slices.Contains(accessModes, access) {
			return reportCLIProblems(help[cmd.sub], []string{"Invalid value for flag --access: " + jsJSON(access) + ". Expected: " + "\"" + strings.Join(accessModes, "\" | \"") + "\""})
		}
	}
	batch := len(cmd.values["--from"]) > 0
	var text []byte
	if cmd.sub == "link" {
		single := cmd.hasTarget || len(cmd.values["--pairing-code"]) > 0 || len(cmd.values["--url"]) > 0
		switch {
		case batch && single:
			return authCLIError("EnvironmentLinkUsageError", "--from takes its addresses and pairing codes from the file.")
		case !batch && (!cmd.hasTarget || len(cmd.values["--pairing-code"]) == 0):
			return authCLIError("EnvironmentLinkUsageError", "Give an address and --pairing-code, or --from <file>.")
		case batch:
			file := expandHome(cmd.first("--from"))
			if file == "-" {
				text, err = io.ReadAll(os.Stdin)
			} else {
				text, err = os.ReadFile(file)
			}
			if err != nil {
				code := "Unknown"
				if errors.Is(err, os.ErrNotExist) {
					code = "NotFound"
				} else if errors.Is(err, os.ErrPermission) {
					code = "PermissionDenied"
				}
				return authCLIError("PlatformError", code+": FileSystem.readFile ("+file+")")
			}
		}
	}
	var cfg Config
	if err = cfg.LoadManagedPolicy(); err != nil {
		return err
	}
	dir := opts.dir
	if err = prepareCLIPaths(dir); err != nil {
		return err
	}
	quiet := opts.json || slices.Contains([]string{"warn", "warning", "error", "fatal", "none"}, cmd.level)
	if err = prepareCLIAuthDB(dir, cliMigrationLog(quiet, 27)); err != nil {
		return err
	}
	path := filepath.Join(dir, "statev2.sqlite")
	db, err := openDB(path)
	if err != nil {
		return err
	}
	s := &Server{ctx: ctx, dir: dir, Config: cfg, store: &store{db: db}}
	defer s.store.close()
	s.exportReaders, err = openTranscriptReaders(path)
	if err != nil {
		return err
	}
	if err = s.initEnvironmentID(dir); err != nil {
		return err
	}
	switch cmd.sub {
	case "list":
		err = s.printLinkedEnvironments(ctx, opts.json)
	case "unlink":
		if strings.Trim(cmd.target, jsWhitespace) == "" {
			return authCLIError("Error", "Schema validation failed")
		}
		var reply object
		reply, err = s.unlinkPeer(ctx, cmd.target)
		if err == nil {
			switch {
			case reply["removed"] != true:
				fmt.Printf("No linked environment %s.\n\n", cmd.target)
			case reply["endedThere"] == true:
				fmt.Printf("Forgot %s and ended its session there.\n\n", cmd.target)
			default:
				fmt.Printf("Forgot %s. It did not answer, so revoke it in that environment's Sharing & access to end its session there.\n\n", cmd.target)
			}
		}
	case "link":
		cwd, _ := os.Getwd()
		s.label = hostLabel(cwd)
		if batch {
			return s.linkEnvironmentBatch(ctx, string(text), access)
		}
		input := object{"url": cmd.target, "pairingCode": cmd.first("--pairing-code"), "access": access}
		for _, v := range cmd.values["--url"] {
			input["alternateUrls"] = append(arrayField(input, "alternateUrls"), v)
		}
		var link *peerLink
		link, err = s.linkPeer(ctx, input)
		if err == nil {
			fmt.Printf("Linked %s (%s) with %s access, until %s.\n\n", link.Label, link.EnvironmentID, link.Access, link.ExpiresAt)
		}
	}
	var fail *rpcFailure
	if errors.As(err, &fail) {
		return policyUserError(fail.Error())
	}
	if errors.Is(err, invalidPeerDate{}) {
		return authCLIError("IllegalArgumentError", err.Error())
	}
	return err
}

func (s *Server) printLinkedEnvironments(ctx context.Context, asJSON bool) error {
	result, err := s.listPeerLinks(ctx, false)
	if err != nil {
		return err
	}
	links := result["links"].([]peerLink)
	if asJSON {
		fmt.Printf("%s\n\n", jsJSON(links))
		return nil
	}
	if len(links) == 0 {
		fmt.Print("No linked environments.\n\n")
		return nil
	}
	for _, link := range links {
		fmt.Printf("%s (%s)\n  %s, access %s, expires %s\n  %s", link.Label, link.EnvironmentID, link.Status, link.Access, link.ExpiresAt, strings.Join(link.URLs, ", "))
		if link.LastError != nil {
			fmt.Printf("\n  last error: %s", *link.LastError)
		}
		fmt.Print("\n\n")
	}
	return nil
}

type environmentBatchEntry struct {
	line    int
	fields  []string
	message string
	linked  bool
}

func (s *Server) linkEnvironmentBatch(ctx context.Context, text, access string) error {
	var entries []environmentBatchEntry
	for i, line := range strings.Split(text, "\n") {
		line = strings.Trim(line, jsWhitespace)
		if line != "" && !strings.HasPrefix(line, "#") {
			entries = append(entries, environmentBatchEntry{line: i + 1, fields: strings.FieldsFunc(line, func(r rune) bool { return strings.ContainsRune(jsWhitespace, r) })})
		}
	}
	if len(entries) == 0 {
		return authCLIError("EnvironmentLinkUsageError", "Nothing to link: expected lines of `<url> <pairing-code>`.")
	}
	var workers sync.WaitGroup
	jobs := make(chan *environmentBatchEntry)
	for range min(4, len(entries)) {
		workers.Go(func() {
			for entry := range jobs {
				s.linkBatchEntry(ctx, entry, access)
			}
		})
	}
	for i := range entries {
		jobs <- &entries[i]
	}
	close(jobs)
	workers.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	success := 0
	for _, e := range entries {
		fmt.Println(e.message)
		if e.linked {
			success++
		}
	}
	fmt.Printf("\n%d of %d linked.\n\n", success, len(entries))
	if success < len(entries) {
		return authCLIError("EnvironmentLinkBatchError", fmt.Sprintf("%d of %d environments were not linked.", len(entries)-success, len(entries)))
	}
	return nil
}

func (s *Server) linkBatchEntry(ctx context.Context, e *environmentBatchEntry, access string) {
	name := fmt.Sprintf("line %d", e.line)
	if len(e.fields) != 2 {
		e.message = name + ": failed: expected `<url> <pairing-code>`"
		return
	}
	address := e.fields[0]
	if u, err := weburl.Parse(address); err == nil && (u.Scheme() == "http" || u.Scheme() == "https") {
		name = u.Protocol() + "//" + u.Host()
	}
	link, skipped, err := s.pairPeer(ctx, object{"url": address, "pairingCode": e.fields[1], "access": access}, true)
	if err != nil {
		kind := "failed"
		var f *rpcFailure
		if errors.As(err, &f) {
			switch {
			case f.value["answeredAs"] != nil:
				kind = "wrong environment answered"
			case f.value["reason"] == "unreachable" || f.value["reason"] == "not_a_t3_environment":
				kind = "unreachable"
			case f.value["reason"] == "pairing_rejected":
				kind = "code refused"
			}
		}
		e.message = name + ": " + kind + ": " + err.Error()
		return
	}
	e.linked = true
	if skipped {
		e.message = fmt.Sprintf("%s: already linked as %s (%s), left as it is", name, link.Label, link.EnvironmentID)
	} else {
		e.message = fmt.Sprintf("%s: linked %s (%s) with %s access", name, link.Label, link.EnvironmentID, link.Access)
	}
}

func environmentNameCommand(dir string, cmd *cliArgs) error {
	value := strings.Trim(cmd.target, jsWhitespace)
	reset := cmd.enabled("--reset")
	if reset && cmd.hasTarget {
		return authCLIError("EnvironmentNameUsageError", "Pass a name or --reset, not both.")
	}
	if cmd.hasTarget && (value == "" || jsLength(value) > 64) {
		return authCLIError("EnvironmentNameUsageError", "Use a name of 1 to 64 characters, or --reset for the machine name.")
	}
	s := Server{dir: dir}
	settings, err := readSettingsData(s.settingsPath())
	if err != nil {
		return err
	}
	var message string
	switch {
	case reset:
		delete(settings, "environmentName")
		message = "This environment uses its machine name again."
	case cmd.hasTarget:
		settings["environmentName"] = value
		message = "Renamed this environment to " + value + "."
	default:
		label := strings.Trim(rawString(settings, "environmentName"), jsWhitespace)
		if label == "" {
			label = hostLabel("") + " (the machine name)"
		}
		fmt.Print(label + "\n\n")
		return nil
	}
	if err := s.writeSettings(settings); err != nil {
		return err
	}
	fmt.Print(message + "\n\n")
	return nil
}
