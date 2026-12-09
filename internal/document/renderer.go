package document

import (
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/fastschema/qjs"
)

//go:embed renderer.js
var archiveScript string

func renderArchive(data []byte, extension string) (string, error) {
	archive, err := unpack(data, extension)
	if errors.Is(err, errArchiveLimit) {
		return truncated, nil
	}
	if err != nil {
		return "", err
	}
	// The renderer needs no host files. Use a non-directory as its WASI root.
	rt, err := qjs.New(qjs.Option{
		CWD: os.DevNull, DisableBuildCache: true, MemoryLimit: 160 << 20,
		Stdout: io.Discard, Stderr: io.Discard,
	})
	if err != nil {
		return "", err
	}
	defer rt.Close()
	ctx := rt.Context()
	ctx.SetFunc("readEpubPart", func(call *qjs.This) (*qjs.Value, error) {
		name := call.Args()[0].String()
		part := archive.epub[name]
		if part == nil {
			return ctx.NewUndefined(), nil
		}
		delete(archive.epub, name)
		value, err := archive.readPart(part)
		if errors.Is(err, errArchiveLimit) {
			return ctx.NewNull(), nil
		}
		if err != nil {
			return nil, err
		}
		encoded, err := marshalParts(value)
		if err != nil {
			return nil, err
		}
		return ctx.NewString(encoded), nil
	})
	script, err := ctx.Eval("renderer.js", qjs.Code(archiveScript))
	if err != nil {
		return "", err
	}
	script.Free()
	entries, err := marshalParts(archive.parts)
	if err != nil {
		return "", err
	}
	result, err := ctx.Global().Invoke("renderArchive", entries, extension)
	if err != nil {
		return "", ErrRejected
	}
	defer result.Free()
	return result.String(), nil
}

// The bridge takes C strings. JSON escapes embedded NULs and needs no HTML escaping.
func marshalParts(value any) (string, error) {
	var buf strings.Builder
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(value)
	return buf.String(), err
}
