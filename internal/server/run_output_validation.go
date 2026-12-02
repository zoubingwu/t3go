package server

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

func checkRunOutput(schema object, text string) (any, string) {
	var value any
	if json.Unmarshal([]byte(text), &value) != nil {
		return nil, "`json` is not valid JSON text."
	}
	const unusable = "The output schema is not a usable JSON Schema."
	if !usableOutputSchema(schema) {
		return nil, unusable
	}
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.UseLoader(jsonschema.SchemeURLLoader{})
	const location = "urn:t3:run-output"
	if err := compiler.AddResource(location, schema); err != nil {
		return nil, unusable
	}
	compiled, err := compiler.Compile(location)
	if err != nil {
		return nil, unusable
	}
	if err = compiled.Validate(value); err == nil {
		return value, ""
	}
	detail := err.Error()
	var validation *jsonschema.ValidationError
	if errors.As(err, &validation) {
		detail = strings.Join(runOutputIssues(validation, value), "\n")
	}
	return nil, "The result does not match the schema.\n" + utf16Prefix(detail, 2000)
}

func runOutputIssues(issue *jsonschema.ValidationError, root any) []string {
	if len(issue.Causes) > 0 {
		var messages []string
		for _, cause := range issue.Causes {
			messages = append(messages, runOutputIssues(cause, root)...)
		}
		return messages
	}
	path := ""
	current := root
	for _, step := range issue.InstanceLocation {
		if items, ok := current.([]any); ok {
			index, err := strconv.Atoi(step)
			path += "[" + step + "]"
			if err == nil && index >= 0 && index < len(items) {
				current = items[index]
			}
		} else {
			path = settingPath(path, step)
			current = asObject(current)[step]
		}
	}
	propertyIssues := func(message string, keys []string) []string {
		result := make([]string, len(keys))
		for i, key := range keys {
			result[i] = message + "\n  at " + settingPath(path, key)
		}
		return result
	}
	var message string
	switch k := issue.ErrorKind.(type) {
	case *kind.Required:
		return propertyIssues("Missing key", k.Missing)
	case *kind.AdditionalProperties:
		return propertyIssues("Expected no excess property", k.Properties)
	case *kind.Type:
		message = "Expected " + strings.Join(k.Want, " | ")
	case *kind.Const:
		message = "Expected " + jsJSON(k.Want)
	default:
		message = issue.Error()
	}
	if path != "" {
		message += "\n  at " + path
	}
	return []string{message}
}
