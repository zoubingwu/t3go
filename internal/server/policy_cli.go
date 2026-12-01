package server

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"time"
)

//go:embed policy_help.json
var policyHelpJSON []byte

//go:embed policy_settings.txt
var policySettings string

var policyHelp = cliHelpText(policyHelpJSON)

func PolicyCLI(args []string, version string) error {
	cmd, err := parseCLIGroup(args, version, "t3go policy", policyHelp, map[string]cliSubcommand{
		"show":      {flags: []string{"--base-dir"}},
		"check":     {argument: "file"},
		"templates": {argument: "directory", flags: []string{"--policy"}},
	})
	if err != nil || cmd == nil {
		return err
	}
	switch cmd.sub {
	case "show":
		return showInstalledPolicy(cmd)
	case "settings":
		_, err = fmt.Fprint(os.Stdout, policySettings)
		return err
	case "templates", "check":
		file, provided := cmd.target, cmd.sub == "check"
		if args := cmd.values["--policy"]; len(args) > 0 {
			file, provided = args[0], true
		}
		var doc *policyDocument
		if provided {
			doc, err = loadPolicyDocument(expandHome(file))
			if errors.Is(err, os.ErrNotExist) {
				return policyUserError("No policy file at " + file + ".")
			}
			if err != nil {
				return err
			}
		}
		if cmd.sub == "check" {
			_, err = fmt.Fprintln(os.Stdout, doc.describe())
			return err
		}
		return writePolicyTemplates(cmd.target, doc)
	}
	return fmt.Errorf("t3go policy %s is not implemented", cmd.sub)
}

func policyUserError(msg string) error {
	fmt.Fprint(os.Stderr, "\nERROR\n  "+msg+"\n")
	return ErrCLIReported
}

func ReportClientPolicyError(err error) bool {
	var refused *clientPolicyError
	if !errors.As(err, &refused) {
		return false
	}
	fmt.Printf("[%s] ERROR (#2): ManagedPolicyRefusedError: %s\n", time.Now().Format("15:04:05.000"), refused)
	return true
}

func ReportPolicyError(err error) bool {
	var policyErr *policyFileError
	if !errors.As(err, &policyErr) {
		return false
	}
	fmt.Printf("[%s] ERROR (#2): ManagedPolicyFileError: %s\n", time.Now().Format("15:04:05.000"), policyErr)
	return true
}

func showInstalledPolicy(cmd *cliArgs) error {
	doc, err := installedPolicyDocument()
	if err != nil {
		return err
	}
	fmt.Println(doc.describe())
	base, explicit := "", false
	if dirs := cmd.values["--base-dir"]; len(dirs) > 0 {
		base, explicit = dirs[0], true
	}
	var warn func(string, object)
	if cmd.level != "error" && cmd.level != "fatal" && cmd.level != "none" {
		warn = themeWarning
	}
	state := liveRuntimeRecord(cliStateDir(base, explicit, warn), warn)
	if state == nil {
		fmt.Println("No T3 Code server is running from this T3 home. The installed policy applies when one starts.")
		return nil
	}
	fmt.Printf("The running server (pid %.0f, started %s) ", state["pid"], state["startedAt"])
	loaded, present := state["managedPolicy"]
	if !present {
		fmt.Println("does not report which policy it loaded. Restart it to apply the installed policy.")
		return nil
	}
	if loaded == nil && doc == nil {
		fmt.Println("runs without a policy, as installed.")
		return nil
	}
	info := asObject(loaded)
	if doc != nil && info["fingerprint"] == doc.fingerprint() {
		fmt.Println("loaded this policy.")
		return nil
	}
	what := "no policy"
	if loaded != nil {
		what = fmt.Sprintf("%s's policy from %s (fingerprint %s)", info["organization"], info["source"], info["fingerprint"])
	}
	fmt.Printf("loaded %s. Restart T3 Code to apply the installed policy.\n", what)
	return nil
}
