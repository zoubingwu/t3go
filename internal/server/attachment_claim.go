package server

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

type attachmentClaim struct {
	items     []any
	files     []string
	committed bool
}

func (c *attachmentClaim) release() {
	if c == nil || c.committed {
		return
	}
	for _, p := range c.files {
		os.Remove(p)
	}
}

// A dispatch or projection read can fail after the message was committed.
// Only discard its files when the release can establish that the send was rejected.
func (c *attachmentClaim) finishLaunch(err error) {
	var failure *threadLaunchFailure
	if errors.As(err, &failure) {
		switch failure.operation {
		case "resolve-project", "read-receipt":
		case "create-thread", "dispatch-message":
			name := rawString(asObject(failure.cause), "name")
			if !dispatchWasNotAccepted(name) || name == "OrchestratorProjectionError" && failure.operation == "create-thread" {
				return
			}
		default:
			return
		}
	}
	c.release()
}

func dispatchWasNotAccepted(name string) bool {
	switch name {
	case "OrchestratorCommandRejectedError", "OrchestratorThreadAlreadyExistsError", "OrchestratorProjectionError",
		"OrchestratorProviderAdapterError", "OrchestratorCommandPreviouslyRejectedError", "OrchestratorCommandIdConflictError",
		"OrchestratorSubagentThreadReadOnlyError", "OrchestratorThreadAboveModeLimitError", "OrchestratorProviderSelectionBusyError",
		"OrchestratorRuntimeModeAboveCeilingError", "ThreadManagementProviderInstanceDisabledError", "ThreadManagementWorktreeRestoreError":
		return true
	}
	return false
}

func nativeImageMIME(mime string) bool {
	switch strings.ToLower(mime) {
	case "image/png", "image/gif", "image/webp", "image/jpeg":
		return true
	}
	return false
}

func attachmentLimit(items []any) error {
	if len(items) > 100 {
		return errors.New("You can attach up to 100 files per message or question response.")
	}
	var total float64
	for _, v := range items {
		a := asObject(v)
		if a["type"] == "image" || nativeImageMIME(rawString(a, "mimeType")) {
			size, _ := a["sizeBytes"].(float64)
			total += size
		}
	}
	if total > 80<<20 {
		return errors.New("Images can total up to 80 MiB per message or question response. Use smaller images or send fewer at once.")
	}
	return nil
}

func pendingParts(id string) []string {
	m := attachmentID.FindStringSubmatch(normalizedAttachmentID(id))
	if m != nil && strings.EqualFold(m[1], "pending") {
		return m
	}
	return nil
}

func dispatchMessageFailure(cmd object, detail string, cause object) error {
	return &rpcFailure{object{"_tag": "OrchestrationV2DispatchCommandError", "commandId": cmd["commandId"], "commandType": cmd["type"], "detail": detail, "message": detail, "cause": cause}}
}
func attachmentClaimFailure(p object, launch bool, err error) error {
	msg := err.Error()
	cause := namedCause("AttachmentClaimError", msg, nil)
	var op *claimFileError
	if errors.As(err, &op) {
		cause["cause"] = op.cause
	}
	if !launch {
		return dispatchMessageFailure(p, msg, cause)
	}
	return &rpcFailure{object{"_tag": "OrchestrationV2ThreadLaunchError", "projectId": p["projectId"], "commandId": p["commandId"], "message": msg, "cause": cause}}
}

type claimFileError struct {
	msg   string
	cause object
}

func (e *claimFileError) Error() string { return e.msg }

func (s *Server) claimAttachments(p object, items []any, launch bool) (*attachmentClaim, error) {
	if e := attachmentLimit(items); e != nil {
		return nil, attachmentClaimFailure(p, launch, e)
	}
	hasPending := false
	for _, v := range items {
		if pendingParts(rawString(asObject(v), "id")) != nil {
			hasPending = true
			break
		}
	}
	if launch && !hasPending {
		return &attachmentClaim{items: items}, nil
	}
	if launch && rawString(p, "threadId") == "" {
		return nil, attachmentClaimFailure(p, true, errors.New("Uploaded attachments need a thread id at launch."))
	}
	seen := make(map[string]bool, len(items))
	for _, v := range items {
		id := rawString(asObject(v), "id")
		if seen[id] {
			return nil, attachmentClaimFailure(p, launch, errors.New("Duplicate attachment ids are not allowed."))
		}
		seen[id] = true
	}
	c := &attachmentClaim{items: make([]any, 0, len(items))}
	for _, v := range items {
		a := asObject(v)
		if m := pendingParts(rawString(a, "id")); m != nil {
			claimed, err := s.claimOne(c, rawString(p, "threadId"), a, m[3])
			if err != nil {
				c.release()
				return nil, attachmentClaimFailure(p, launch, err)
			}
			a = claimed
		}
		c.items = append(c.items, a)
	}
	return c, nil
}

func attachmentRelative(a object) string {
	var ext string
	switch a["type"] {
	case "file":
		ext = attachmentNameExt(rawString(a, "name"))
	case "image":
		ext = attachmentImageExt(rawString(a, "mimeType"), rawString(a, "name"))
	default:
		return ""
	}
	id := rawString(a, "id")
	if normalizedAttachmentID(id) != id || id == "" {
		return ""
	}
	return id + ext
}

// Keep a consistent pair of open descriptors while uploads and discards can publish a new file.
func (s *Server) openPendingFiles(id string) (string, *os.File, *os.File, error) {
	lock := s.assets.uploads.lockFor(id)
	lock.Lock()
	defer lock.Unlock()
	from, _ := storedAttachment(s.attachmentDir(), id)
	if from == "" {
		return "", nil, nil, os.ErrNotExist
	}
	src, err := s.openAttachmentFile(from)
	if err != nil {
		return from, nil, nil, err
	}
	side, _ := s.openAttachmentFile(from + ".txt")
	return from, src, side, nil
}

func (s *Server) claimOne(c *attachmentClaim, thread string, a object, extension string) (object, error) {
	name, id := rawString(a, "name"), rawString(a, "id")
	refuse := func(reason string) error { return fmt.Errorf("Attachment '%s' cannot be sent: %s.", name, reason) }
	seg := attachmentSegment(thread)
	if seg == "" {
		return nil, refuse("invalid thread id")
	}
	from, src, side, err := s.openPendingFiles(id)
	if from == "" {
		return nil, refuse("attachment not found (removed or expired)")
	}
	if err != nil {
		return nil, &claimFileError{refuse("attachment not found").Error(), reviewFileCause(err, "stat", from)}
	}
	defer src.Close()
	if side != nil {
		defer side.Close()
	}
	info, err := src.Stat()
	if err != nil {
		return nil, err
	}
	size := a["sizeBytes"]
	if a["type"] == "file" && a["fullSizeBytes"] != nil {
		size = a["fullSizeBytes"]
	}
	if size != float64(info.Size()) {
		return nil, refuse("stored size does not match")
	}
	dst := maps.Clone(a)
	if a["type"] == "file" {
		delete(dst, "fullSizeBytes")
		dst["sizeBytes"] = size
		if info.Size() > standardFileLimit {
			dst["sizeBytes"] = float64(standardFileLimit)
			dst["fullSizeBytes"] = size
		}
	}
	newID := seg + "-" + uuid.NewString()
	if extension != "" {
		newID += "-" + strings.ToLower(extension)
	}
	dst["id"] = newID
	mime := strings.ToLower(rawString(a, "mimeType"))
	dst["mimeType"] = mime
	if main, _, _ := strings.Cut(mime, ";"); a["type"] == "file" && strings.TrimSpace(main) == "image/svg+xml" && !strings.HasSuffix(strings.ToLower(name), ".svg") {
		dst["name"] = name + ".svg"
	}
	target := newID + filepath.Ext(from)
	if attachmentRelative(dst) != target {
		return nil, refuse("attachment type does not match the upload")
	}
	to := filepath.Join(s.attachmentDir(), target)
	if err := copyExclusive(src, to); err != nil {
		cause := reviewFileCause(err, "copyFile", from)
		nested := fileCause(err, "copyfile", from)
		nested["message"] = rawString(nested, "message") + " -> '" + to + "'"
		cause["cause"] = nested
		return nil, &claimFileError{"Failed to claim attachment '" + name + "' for this thread.", cause}
	}
	c.files = append(c.files, to)
	if side != nil {
		if err = copyExclusive(side, to+".txt"); err == nil {
			c.files = append(c.files, to+".txt")
		}
	}
	return dst, nil
}

func copyExclusive(src *os.File, to string) error {
	dst, e := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666)
	if e != nil {
		return e
	}
	_, e = io.Copy(dst, src)
	closed := dst.Close()
	if e == nil {
		e = closed
	}
	if e != nil {
		os.Remove(to)
	}
	return e
}
