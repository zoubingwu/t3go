//go:build !windows

package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/mod/semver"
)

func setupServiceAccess(ctx context.Context, cmd *cliArgs, version, home, data, unit string) error {
	s := userBootService{home: home, base: filepath.Dir(data), unit: unit, log: filepath.Join(data, "logs", "boot-service.log"), version: version}
	apply := func() error { return s.setupAccess(ctx, cmd, data) }
	if unit == "" {
		return apply()
	}
	return s.withLock(ctx, apply)
}

func (s userBootService) setupAccess(ctx context.Context, cmd *cliArgs, data string) error {
	before, err := readMachineSetup(s.base, data, s.unit)
	if err != nil {
		return err
	}
	if other := before.Service.OtherBaseDir; other != nil {
		return otherServiceHomeError(s.base, *other)
	}
	routes, proceed, err := chooseAccess(cmd, before, s.version)
	if err != nil {
		return err
	}
	if !proceed {
		fmt.Println("Nothing changed.")
		return nil
	}
	config := Config{}
	if err := config.LoadManagedPolicy(); err != nil {
		return err
	}
	if routes.connect && !before.Connect.Enabled && !config.policy.allowsConnect() {
		return config.policy.refuse("T3 Connect", "")
	}
	if routes.lan && !before.LAN.Enabled && !config.policy.allowsClient("remote") {
		return config.policy.refuse("remote clients", "")
	}
	if routes.connect != before.Connect.Enabled || !routes.connect && before.Connect.Revoked {
		return errors.New("T3 Connect account linking and unlinking are not implemented yet.")
	}
	if !before.Service.Installed && !routes.lan && !routes.connect {
		if before.LAN.Enabled {
			if err := setServiceLAN(s.base, false); err != nil {
				return err
			}
		}
		routes.printNext(cmd, false)
		return nil
	}
	var problems []string
	if before.Service.Installed {
		problems = serviceProblems(ctx, s.base)
	}
	stopped := slices.Contains(problems, "service-stopped")
	current := before.Service.Installed && len(problems) == 0 && !s.restartPending() && before.Service.current(s.home, s.base, s.log, s.version)
	v := before.Service.InstalledVersion
	newer := v != nil && semver.Compare("v"+*v, "v"+s.version) > 0
	repair := before.Service.Installed && !current && !newer && !stopped
	restart := before.Service.Installed && (current || newer) && (routes.lan != before.LAN.Enabled || stopped)
	interactive := accessTerminal(cmd)
	if interactive && !stopped && (repair || restart) && !confirmAccessChange(repair) {
		fmt.Println("Nothing changed.")
		return nil
	}
	_, env, err := readServiceEnvironment(s.base)
	if err != nil {
		return err
	}
	if err := setServiceLAN(s.base, routes.lan); err != nil {
		return err
	}
	if host := before.LAN.HostOverride; host != nil {
		fmt.Fprintf(os.Stderr, "T3CODE_HOST=%s in service.env overrides the network choice. Remove it to apply it.\n", *host)
	}
	if newer {
		fmt.Printf("Keeping installed service version t3@%s.\n", *v)
	}
	if repair && !interactive {
		fmt.Println("Updating T3 Code. Running agent turns will stop.")
	}
	switch {
	case !before.Service.Supported:
		printForegroundAccess(cmd, routes.lan, "Background service unavailable.")
	case !newer && !current:
		err = s.install(ctx, cmd, before.Service)
	case restart:
		if !interactive && !stopped {
			fmt.Println("Restarting T3 Code. Running agent turns will stop.")
		}
		err = s.restart(ctx)
	}
	if err != nil {
		var prerequisite *bootPrerequisiteError
		if before.Service.Installed {
			var previous *string
			if lan, ok := env["T3CODE_LAN"]; ok {
				previous = &lan
			}
			if restore := writeServiceLAN(s.base, previous); restore != nil {
				return errors.Join(err, restore)
			}
			if !errors.As(err, &prerequisite) {
				_ = s.restart(ctx)
				return err
			}
			fmt.Printf("Service setup failed: %s Fix that, then run `%s` again.\n", prerequisite.reason, statusHint("up", cmd))
		} else if errors.As(err, &prerequisite) {
			printForegroundAccess(cmd, routes.lan, "Service setup failed: "+prerequisite.reason)
		} else {
			return err
		}
	}
	after, err := readMachineSetup(s.base, data, s.unit)
	if err != nil {
		return err
	}
	fmt.Println("\nThis machine")
	after.printRows(cmd, s.version)
	fmt.Println()
	accessRoutes{after.Connect.Enabled, after.LAN.Enabled}.printNext(cmd, after.Service.Installed)
	return nil
}

func otherServiceHomeError(base, other string) error {
	return authCLIError("BootServiceOtherBaseDirError", fmt.Sprintf("The T3 Code service on this machine serves %s, not %s. Pass --base-dir %s to manage it, or run `t3go service uninstall --base-dir %s` first to move it; both data directories are kept.", other, base, quoteServiceHome(other), quoteServiceHome(other)))
}

func printForegroundAccess(cmd *cliArgs, lan bool, reason string) {
	option := "--no-lan"
	if lan {
		option = "--lan"
	}
	fmt.Printf("%s Keep this command running:\n  %s\n", reason, statusHint("serve", cmd, option))
	if host, ok := os.LookupEnv("T3CODE_HOST"); ok {
		fmt.Fprintf(os.Stderr, "T3CODE_HOST=%s in this shell overrides that choice. Unset it before you run the command.\n", host)
	}
}
