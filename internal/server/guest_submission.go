package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/google/uuid"
)

const guestFileLimit = 10 << 20

var guestFilenameBreak = regexp.MustCompile(`[\p{Cc}\\/\x{061C}\x{200E}\x{200F}\x{202A}-\x{202E}\x{2066}-\x{2069}]`)

func guestImageSignature(mime string, header []byte) bool {
	switch mime {
	case "image/png":
		return bytes.HasPrefix(header, []byte("\x89PNG\r\n\x1a\n"))
	case "image/jpeg":
		return bytes.HasPrefix(header, []byte{0xff, 0xd8, 0xff})
	case "image/gif":
		return bytes.HasPrefix(header, []byte("GIF8"))
	case "image/webp":
		return len(header) >= 12 && string(header[:4]) == "RIFF" && string(header[8:12]) == "WEBP"
	}
	return false
}

func readGuestForm(w http.ResponseWriter, r *http.Request) (*multipart.Form, string) {
	r.Body = http.MaxBytesReader(w, r.Body, guestFileLimit+(64<<10))
	reader, err := r.MultipartReader()
	if err != nil {
		return nil, "rejected"
	}
	form, err := reader.ReadForm(64 << 10)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) || errors.Is(err, multipart.ErrMessageTooLarge) {
			return nil, "too_large"
		}
		return nil, "rejected"
	}
	parts := 0
	for _, values := range form.Value {
		parts += len(values)
	}
	for _, files := range form.File {
		parts += len(files)
	}
	if parts > 8 {
		form.RemoveAll()
		return nil, "too_many_files"
	}
	for _, values := range form.Value {
		for _, v := range values {
			if len(v) > guestFileLimit {
				form.RemoveAll()
				return nil, "too_large"
			}
		}
	}
	for _, files := range form.File {
		for _, f := range files {
			if f.Size > guestFileLimit {
				form.RemoveAll()
				return nil, "too_large"
			}
		}
	}
	return form, ""
}

func guestUploadDraft(file *multipart.FileHeader, header []byte) (object, string) {
	if file.Size == 0 {
		return nil, "unsupported_file"
	}
	kind := "file"
	mime, _, _ := strings.Cut(file.Header.Get("Content-Type"), ";")
	mime = strings.ToLower(strings.TrimSpace(mime))
	if strings.HasPrefix(mime, "image/") {
		if !guestImageSignature(mime, header) {
			return nil, "unsupported_file"
		}
		kind = "image"
	} else if mime == "" || jsLength(mime) > 100 {
		mime = "application/octet-stream"
	}
	name := utf16Prefix(strings.Trim(guestFilenameBreak.ReplaceAllString(file.Filename, "_"), jsWhitespace), 255)
	if name == "" {
		name = kind
	}
	return object{"type": kind, "mimeType": mime, "name": name, "sizeBytes": float64(file.Size)}, ""
}

func (s *Server) storeGuestUpload(ctx context.Context, thread string, file *multipart.FileHeader) (object, string) {
	src, err := file.Open()
	if err != nil {
		return nil, "rejected"
	}
	defer src.Close()
	var header [12]byte
	n, err := io.ReadFull(src, header[:])
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, "rejected"
	}
	draft, reason := guestUploadDraft(file, header[:n])
	if reason != "" {
		return nil, reason
	}
	segment := attachmentSegment(thread)
	if segment == "" {
		return nil, "rejected"
	}
	id := segment + "-" + uuid.NewString()
	if draft["type"] == "file" {
		id += "-" + attachmentNameExt(rawString(draft, "name"))[1:]
	}
	draft["id"] = id
	path := filepath.Join(s.attachmentDir(), attachmentRelative(draft))
	if err = os.MkdirAll(s.attachmentDir(), 0755); err != nil {
		return nil, "rejected"
	}
	dst, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666)
	if err != nil {
		return nil, "rejected"
	}
	_, err = io.Copy(dst, io.MultiReader(bytes.NewReader(header[:n]), src))
	closeErr := dst.Close()
	if err != nil || closeErr != nil {
		os.Remove(path)
		return nil, "rejected"
	}
	s.extractAttachmentText(ctx, path)
	return draft, ""
}

func (s *Server) guestSubmit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	token := s.guestSessionToken(r)
	if _, reason := s.authorizeGuest(r.Context(), token, false); reason != "" {
		guestError(w, reason)
		return
	}
	var fields object
	var files []*multipart.FileHeader
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		form, reason := readGuestForm(w, r)
		if reason != "" {
			guestError(w, reason)
			return
		}
		defer form.RemoveAll()
		fields = object{"text": ""}
		for _, key := range []string{"shareId", "text"} {
			if v := form.Value[key]; len(v) == 1 {
				fields[key] = strings.ReplaceAll(v[0], "\r\n", "\n")
			} else if len(v) > 1 {
				fields[key] = nil
			}
		}
		files = form.File["file"]
	} else {
		fields = readGuestJSON(w, r)
	}
	share := strings.Trim(rawString(fields, "shareId"), jsWhitespace)
	text, ok := fields["text"].(string)
	text = strings.Trim(text, jsWhitespace)
	if !ok || share == "" || share != r.URL.Query().Get("share") || jsLength(text) > 4000 {
		guestBadRequest(w)
		return
	}
	claims, reason := s.authorizeGuest(r.Context(), token, false)
	if reason != "" {
		guestError(w, reason)
		return
	}
	if claims.Share != share {
		guestError(w, "stale_page")
		return
	}
	if text == "" && len(files) == 0 {
		guestError(w, "empty")
		return
	}
	if len(files) > 4 {
		guestError(w, "too_many_files")
		return
	}
	var size int64
	for _, f := range files {
		size += f.Size
	}
	if size > guestFileLimit {
		guestError(w, "too_large")
		return
	}
	var stored []any
	cleanup := true
	defer func() {
		if cleanup {
			for _, v := range stored {
				path := filepath.Join(s.attachmentDir(), attachmentRelative(asObject(v)))
				os.Remove(path)
				os.Remove(path + ".txt")
			}
		}
	}()
	for _, f := range files {
		a, reason := s.storeGuestUpload(r.Context(), claims.Thread, f)
		if reason != "" {
			guestError(w, reason)
			return
		}
		stored = append(stored, a)
	}
	cmd := guestCommand("submit", claims.Thread, share)
	cmd["type"], cmd["text"], cmd["guestMessageId"] = "thread.guest-message.submit", text, uuid.NewString()
	if len(stored) > 0 {
		cmd["attachments"] = stored
	}
	if reason := s.dispatchGuest(cmd); reason != "" {
		guestError(w, reason)
		return
	}
	cleanup = false
	w.WriteHeader(204)
}
