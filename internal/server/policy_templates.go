package server

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
)

//go:embed policy_templates/*
var groupPolicyTemplates embed.FS

const samplePolicy = `{"schemaVersion":1,"organization":"Example Corp","limits":{"maxRuntimeMode":"auto-accept-edits","clients":["desktop"],"telemetry":false}}`

var plistEscapes = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;")

func plistValue(b *strings.Builder, raw json.RawMessage, indent string, path []string) error {
	inner := indent + "  "
	switch raw[0] {
	case '{':
		b.WriteString(indent + "<dict>\n")
		for i, f := range policyFields(raw) {
			if i > 0 {
				b.WriteByte('\n')
			}
			fmt.Fprintf(b, "%s<key>%s</key>\n", inner, plistEscapes.Replace(f.name))
			if err := plistValue(b, f.raw, inner, append(path, f.name)); err != nil {
				return err
			}
		}
		b.WriteString("\n" + indent + "</dict>")
	case '[':
		var children []json.RawMessage
		if err := json.Unmarshal(raw, &children); err != nil {
			return err
		}
		b.WriteString(indent + "<array>\n")
		for i, v := range children {
			if i > 0 {
				b.WriteByte('\n')
			}
			if err := plistValue(b, v, inner, append(path, strconv.Itoa(i))); err != nil {
				return err
			}
		}
		b.WriteString("\n" + indent + "</array>")
	case '"':
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return err
		}
		fmt.Fprintf(b, "%s<string>%s</string>", indent, plistEscapes.Replace(value))
	case 't', 'f':
		fmt.Fprintf(b, "%s<%s />", indent, raw)
	case 'n':
		if len(path) > 3 && path[2] == "settings" && path[len(path)-1] == "value" {
			path = path[:len(path)-1]
		}
		return errors.New(strings.Join(path, ".") + " is null, which a configuration profile cannot hold; deploy this policy as a file.")
	default:
		n, err := strconv.ParseFloat(string(raw), 64)
		if err != nil {
			return err
		}
		tag := "real"
		if math.Trunc(n) == n {
			tag = "integer"
		}
		fmt.Fprintf(b, "%s<%s>%s</%s>", indent, tag, raw, tag)
	}
	return nil
}

func macPolicyProfile(doc json.RawMessage, org string) (string, error) {
	payloadID, profileID := uuid.NewString(), uuid.NewString()
	str := func(v string) json.RawMessage { return json.RawMessage(jsJSON(v)) }
	payload := policyObject(append([]policyField{
		{"PayloadDisplayName", str("T3 Code policy")},
		{"PayloadIdentifier", str("com.t3tools.t3code.policy." + payloadID)},
		{"PayloadType", str("com.t3tools.t3code")},
		{"PayloadUUID", str(payloadID)},
		{"PayloadVersion", json.RawMessage("1")},
	}, policyFields(doc)...))
	profile := policyObject([]policyField{
		{"PayloadContent", json.RawMessage("[" + string(payload) + "]")},
		{"PayloadDescription", str("Configures T3 Code for every user on this Mac.")},
		{"PayloadDisplayName", str("T3 Code policy for " + org)},
		{"PayloadIdentifier", str("com.t3tools.t3code.policy")},
		{"PayloadOrganization", str(org)},
		{"PayloadScope", str("System")},
		{"PayloadType", str("Configuration")},
		{"PayloadUUID", str(profileID)},
		{"PayloadVersion", json.RawMessage("1")},
	})
	var b strings.Builder
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n<plist version=\"1.0\">\n")
	if err := plistValue(&b, profile, "", nil); err != nil {
		return "", errors.New(strings.TrimPrefix(err.Error(), "PayloadContent.0."))
	}
	b.WriteString("\n</plist>\n")
	return b.String(), nil
}

func writePolicyTemplates(directory string, doc *policyDocument) error {
	raw := json.RawMessage(samplePolicy)
	org := "Example Corp"
	if doc != nil {
		raw = doc.raw
		org = rawString(doc.data, "organization")
	}
	profile, err := macPolicyProfile(raw, org)
	if err != nil {
		return policyUserError(err.Error())
	}
	for _, name := range []string{"windows/t3code.admx", "windows/en-US/t3code.adml", "macos/t3code.mobileconfig"} {
		contents := []byte(profile)
		if strings.HasPrefix(name, "windows/") {
			contents, err = groupPolicyTemplates.ReadFile("policy_templates/" + filepath.Base(name))
			if err != nil {
				return err
			}
		}
		out := filepath.Join(expandHome(directory), name)
		if err = os.MkdirAll(filepath.Dir(out), 0777); err != nil {
			dir := filepath.Dir(out)
			if errors.Is(err, syscall.ENOTDIR) {
				if _, exists := os.Lstat(dir); exists == nil {
					err = os.ErrExist
				}
			}
			return templateFileError(mkdirCause(dir, err))
		}
		if err = os.WriteFile(out, contents, 0666); err != nil {
			return templateFileError(reviewFileCause(err, "writeFile", out))
		}
		fmt.Println(out)
	}
	return nil
}

func templateFileError(cause object) error {
	fmt.Printf("[%s] ERROR (#2): PlatformError: %s\n", time.Now().Format("15:04:05.000"), cause["message"])
	return ErrCLIReported
}
