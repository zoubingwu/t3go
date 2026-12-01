package server

import (
	"context"
	_ "embed"
	"fmt"
	"net/http"
	"strings"
	"time"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

//go:embed auth_device_help.json
var deviceHelpJSON []byte
var deviceHelp = cliHelpText(deviceHelpJSON)

const approveDevicePath = "/api/auth/connect-devices/approve"
const revokeDevicePath = "/api/auth/connect-devices/revoke"

func normalizedDeviceCode(code string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, cases.Upper(language.Und).String(code))
}

func (r deviceRequest) description() string {
	if r.Client == nil {
		return "unlabeled client"
	}
	return r.Client.description()
}

func (s *Server) deviceCLI(ctx context.Context, c *cliArgs, asJSON bool) error {
	failed := func() error {
		return authCLIError("ServerAuthConnectDevicesError", "Failed to update T3 Connect devices.")
	}
	code := normalizedDeviceCode(c.target)
	if c.sub == "revoke" {
		trusted, err := s.trustedDevices(ctx)
		if err != nil {
			return failed()
		}
		var keys []string
		for _, d := range trusted {
			if normalizedDeviceCode(d.Code) == code {
				keys = append(keys, d.Key)
			}
		}
		switch len(keys) {
		case 0:
			fmt.Printf("No trusted device shows %s.\n\n", c.target)
		case 1:
			key := keys[0]
			_, err = s.changeCLIAccess(ctx, revokeDevicePath, "revoked", object{"proofKeyThumbprint": key}, func() (bool, error) { return s.revokeDevice(ctx, key) })
			if err != nil {
				return err
			}
			fmt.Printf("Revoked %s. If approval for new devices is off, it can connect again on its own.\n\n", c.target)
		default:
			fmt.Printf("More than one trusted device shows %s; revoke it from a client.\n\n", c.target)
		}
		return nil
	}
	links, err := s.activePairings(ctx, c.sub == "approve")
	if err != nil {
		return authCLIError("ServerAuthPairingLinksListError", "Failed to list pairing links.")
	}
	var matches []string
	waiting := []deviceRequest{}
	for _, link := range links {
		if link.request == nil {
			continue
		}
		waiting = append(waiting, *link.request)
		if normalizedDeviceCode(link.request.Code) == code {
			matches = append(matches, link.ID)
		}
	}
	if c.sub == "approve" {
		ok := false
		if len(matches) == 1 {
			id := matches[0]
			ok, err = s.changeCLIAccess(ctx, approveDevicePath, "approved", object{"pairingLinkId": id}, func() (bool, error) { return s.approveDevice(ctx, id) })
			if err != nil {
				return err
			}
		}
		if ok {
			fmt.Printf("Approved %s. The device connects on its next try.\n\n", c.target)
		} else {
			fmt.Printf("No device waiting for approval shows %s.\n\n", c.target)
		}
		return nil
	}
	trusted, err := s.trustedDevices(ctx)
	if err != nil {
		return failed()
	}
	if asJSON {
		return printAuthJSON(struct {
			Waiting []deviceRequest `json:"waiting"`
			Trusted []trustedDevice `json:"trusted"`
		}{waiting, trusted})
	}
	if len(waiting) == 0 {
		fmt.Println("No devices are waiting for approval.")
	} else {
		fmt.Println("Waiting for approval:")
		for _, d := range waiting {
			fmt.Printf("  %s  %s\n", d.Code, d.description())
		}
	}
	fmt.Println()
	if len(trusted) == 0 {
		fmt.Println("No trusted T3 Connect devices.")
	} else {
		fmt.Println("Trusted:")
		for _, d := range trusted {
			fmt.Printf("  %s  %s  since %s\n", d.Code, d.description(), d.Approved)
		}
	}
	fmt.Println()
	return nil
}

func (s *Server) deviceAccess(w http.ResponseWriter, r *http.Request) {
	_, body, ok := s.accessRequest(w, r)
	if !ok {
		return
	}
	revoke := r.URL.Path == revokeDevicePath
	field, result, reason, span := "pairingLinkId", "approved", "connect_device_approve_failed", "http.environment.auth.approveConnectDevice"
	if revoke {
		field, result, reason, span = "proofKeyThumbprint", "revoked", "connect_device_revoke_failed", "http.environment.auth.revokeConnectDevice"
	}
	value := rawString(body, field)
	started := time.Now()
	var changed bool
	var err error
	if revoke {
		changed, err = s.revokeDevice(r.Context(), value)
	} else {
		changed, err = s.approveDevice(r.Context(), value)
	}
	if err != nil {
		response(w, 500, object{"_tag": "EnvironmentInternalError", "code": "internal_error", "reason": reason, "traceId": s.trace.span(span, started, true, s.traceRPC, object{})})
		return
	}
	response(w, 200, object{result: changed})
}
