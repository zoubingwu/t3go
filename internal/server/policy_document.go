package server

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

//go:embed policy_contract.json
var policyContractJSON []byte

var policyContract = func() (c struct {
	Drivers map[string]struct {
		Label               string
		Pins, CeilingFields []string
	}
	Secrets struct {
		Providers, Hosts                                                                              map[string][]string
		CloudSpeechCredentials, UsageLimitSources, TextGenerators, EasDeviceHosts, SimlockDeviceHosts []string
	}
	RecordKeys map[string]int
	Defaults   object
}) {
	if err := json.Unmarshal(policyContractJSON, &c); err != nil {
		panic(err)
	}
	return
}()

type policyField struct {
	name string
	raw  json.RawMessage
}

// The document fingerprint and the profile use the schema's field order. Record keys
// and free-form values keep the insertion order from JSON.parse / JSON.stringify.
func policyFields(raw json.RawMessage) []policyField {
	d := json.NewDecoder(bytes.NewReader(raw))
	t, _ := d.Token()
	if t != json.Delim('{') {
		return nil
	}
	var fields []policyField
	for d.More() {
		k, _ := d.Token()
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			break
		}
		fields = append(fields, policyField{k.(string), value})
	}
	return fields
}

func policyObject(fields []policyField) json.RawMessage {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, f := range fields {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(jsJSON(f.name))
		b.WriteByte(':')
		b.Write(f.raw)
	}
	b.WriteByte('}')
	return b.Bytes()
}

func policyPathError(reason, path string) error {
	if path != "" {
		reason += " at " + path
	}
	return errors.New(reason)
}

func validPolicyFeedURL(url string) bool {
	const scheme = "https://"
	if len(url) <= len(scheme) || !strings.EqualFold(url[:len(scheme)], scheme) {
		return false
	}
	c, _ := utf8.DecodeRuneInString(url[len(scheme):])
	return c != '/' && !strings.ContainsRune(jsWhitespace, c)
}

func decodePolicyField(id int, raw json.RawMessage, path string) (json.RawMessage, error) {
	n := storageContracts.Nodes[id]
	switch n.Type {
	case "Unknown":
		return raw, nil
	case "Objects":
		if raw[0] != '{' {
			return nil, policyPathError("Expected object", path)
		}
		fields := policyFields(raw)
		if n.Index != nil {
			for i, f := range fields {
				if path == `["limits"]["providers"]["instances"]` {
					key, err := decodePolicyField(storageContracts.Roots["ProviderDriverKind"], json.RawMessage(jsJSON(f.name)), settingPath(path, f.name))
					if err != nil {
						return nil, err
					}
					if err = json.Unmarshal(key, &fields[i].name); err != nil {
						return nil, err
					}
				}
				value, err := decodePolicyField(*n.Index, f.raw, settingPath(path, f.name))
				if err != nil {
					return nil, err
				}
				fields[i].raw = value
			}
			return policyObject(fields), nil
		}
		values := make(map[string]json.RawMessage, len(fields))
		for _, f := range fields {
			if _, ok := n.Fields[f.name]; !ok {
				return nil, policyPathError("Expected no excess property", settingPath(path, f.name))
			}
			values[f.name] = f.raw
		}
		fields = fields[:0]
		for _, name := range n.Order {
			value, ok := values[name]
			p := settingPath(path, name)
			if !ok {
				if slices.Contains(n.Required, name) {
					return nil, policyPathError("Missing key", p)
				}
				continue
			}
			value, err := decodePolicyField(n.Fields[name], value, p)
			if err != nil {
				return nil, err
			}
			fields = append(fields, policyField{name, value})
		}
		return policyObject(fields), nil
	case "Arrays":
		if raw[0] != '[' {
			return nil, policyPathError("Expected array", path)
		}
		var list []json.RawMessage
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, err
		}
		if len(list) == 0 && (path == `["limits"]["clients"]` || path == `["limits"]["providers"]["allowedDrivers"]`) {
			return nil, policyPathError("Missing key", path+"[0]")
		}
		var b bytes.Buffer
		b.WriteByte('[')
		for i, v := range list {
			value, err := decodePolicyField(n.Item, v, path+"["+strconv.Itoa(i)+"]")
			if err != nil {
				return nil, err
			}
			if i > 0 {
				b.WriteByte(',')
			}
			b.Write(value)
		}
		b.WriteByte(']')
		return b.Bytes(), nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	out, ok := decodeStoredShape(id, v, "")
	if !ok {
		err := settingShapeError(id, v, path)
		return nil, errors.New(strings.ReplaceAll(err.Error(), "\n  at ", " at "))
	}
	if path == `["limits"]["updates"]["feedUrl"]` && !validPolicyFeedURL(out.(string)) {
		return nil, policyPathError("Expected an https URL", path)
	}
	if n.Type == "String" && n.Trim {
		return json.RawMessage(jsJSON(out)), nil
	}
	return raw, nil
}

type policyDocument struct {
	path     string
	raw      json.RawMessage
	data     object
	settings []policyField
	limits   json.RawMessage
}

type policyFileError struct{ path, reason string }

func (e *policyFileError) Error() string {
	return fmt.Sprintf("T3 Code cannot use the managed policy at %s: %s. It will not start until an administrator fixes this.", e.path, e.reason)
}

func loadPolicyDocument(path string) (*policyDocument, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return nil, &policyFileError{path, "the file cannot be read"}
	}
	return parsePolicyDocument(path, raw)
}

func parsePolicyDocument(path string, raw []byte) (*policyDocument, error) {
	compact, err := legacyJSONStringify(bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf}))
	var encoded json.RawMessage
	if err != nil {
		err = errors.New("Expected a valid JSON string")
	} else {
		encoded, err = decodePolicyField(storageContracts.Roots["ManagedPolicyDocument"], json.RawMessage(compact), "")
	}
	if err != nil {
		return nil, &policyFileError{path, "it is not valid JSON or does not match the policy schema (" + err.Error() + ")"}
	}
	doc := &policyDocument{path: path, raw: encoded}
	if err = json.Unmarshal(encoded, &doc.data); err != nil {
		return nil, err
	}
	for _, f := range policyFields(encoded) {
		switch f.name {
		case "settings":
			doc.settings = policyFields(f.raw)
		case "limits":
			doc.limits = f.raw
		}
	}
	if err = doc.validateSettings(); err == nil {
		err = doc.validateProviders()
	}
	if err != nil {
		return nil, &policyFileError{path, err.Error()}
	}
	return doc, nil
}

func (d *policyDocument) fingerprint() string {
	sum := sha256.Sum256(d.raw)
	return fmt.Sprintf("%x", sum[:6])
}

func (d *policyDocument) loaded() any {
	if d == nil {
		return nil
	}
	return object{"source": d.path, "organization": d.data["organization"], "fingerprint": d.fingerprint()}
}

func (d *policyDocument) describe() string {
	if d == nil {
		return "No managed policy on this machine. Every setting belongs to the user.\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Managed by %s (%s, fingerprint %s).\n", d.data["organization"], d.path, d.fingerprint())
	if url, ok := d.data["supportUrl"]; ok {
		fmt.Fprintf(&b, "Support: %s\n", url)
	}
	b.WriteByte('\n')
	if len(d.settings) == 0 {
		b.WriteString("No managed settings.\n")
	} else {
		b.WriteString("Settings:\n")
		for _, f := range d.settings {
			var setting struct {
				Value  json.RawMessage
				Locked bool
			}
			_ = json.Unmarshal(f.raw, &setting)
			mode := "default"
			if setting.Locked {
				mode = "locked"
			}
			fmt.Fprintf(&b, "  %s = %s (%s)\n", f.name, setting.Value, mode)
		}
	}
	if d.limits != nil {
		var pretty bytes.Buffer
		_ = json.Indent(&pretty, d.limits, "", "  ")
		fmt.Fprintf(&b, "\nLimits:\n%s\n", pretty.String())
	}
	return b.String()
}
