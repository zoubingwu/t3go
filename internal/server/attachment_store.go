package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

var attachmentID = regexp.MustCompile("(?i)^([a-z0-9_]+(?:-[a-z0-9_]+)*)-([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})(?:-([a-z0-9]{1,10}))?$")
var unsafeSegment = regexp.MustCompile("[^a-z0-9_]+")
var attachmentExt = regexp.MustCompile("^[a-z0-9]{1,10}$")
var storedImageExts = strings.Fields(".avif .bmp .gif .heic .heif .ico .jpeg .jpg .png .svg .tiff .webp .bin")

func attachmentNameExt(name string) string {
	base := filepath.Base(name)
	ext := strings.ToLower(filepath.Ext(base))
	if len(ext) < 2 || len(ext) == len(base) || ext == ".part" || !attachmentExt.MatchString(ext[1:]) {
		return ".bin"
	}
	return ext
}

func attachmentImageExt(mime, name string) string {
	switch strings.ToLower(mime) {
	case "image/apng":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/x-icon", "image/vnd.microsoft.icon":
		return ".ico"
	case "image/tiff":
		return ".tiff"
	}
	for _, ext := range storedImageExts {
		if iconMIME[ext] == strings.ToLower(mime) {
			return ext
		}
	}
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(name)))
	for _, v := range storedImageExts {
		if ext == v {
			return ext
		}
	}
	return ".bin"
}

func normalizedAttachmentID(raw string) string {
	id := strings.TrimLeft(filepath.Clean(raw), "/\\")
	if !filepath.IsLocal(id) || strings.ContainsAny(id, "./\\\x00") {
		return ""
	}
	return id
}

func storedAttachment(dir, raw string) (string, string) {
	id := normalizedAttachmentID(raw)
	if id == "" {
		return "", ""
	}
	exts := storedImageExts
	generic := ""
	if m := attachmentID.FindStringSubmatch(id); m != nil && m[3] != "" {
		generic = strings.ToLower(m[3])
		exts = []string{"." + generic}
	}
	for _, ext := range exts {
		name := filepath.Join(dir, id+ext)
		if _, err := os.Stat(name); err == nil {
			return name, generic
		}
	}
	return "", generic
}

func sweepPending(dir string, now time.Time) {
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		name := entry.Name()
		age := time.Hour
		if !strings.HasSuffix(name, ".part") {
			base := strings.TrimSuffix(name, filepath.Ext(name))
			if strings.HasSuffix(name, ".txt") && strings.Contains(base, ".") {
				base = strings.TrimSuffix(base, filepath.Ext(base))
			}
			m := attachmentID.FindStringSubmatch(base)
			if m == nil || !strings.EqualFold(m[1], "pending") {
				continue
			}
			age = 24 * time.Hour
		}
		if info, e := entry.Info(); e == nil && !info.IsDir() && now.Sub(info.ModTime()) > age {
			os.Remove(filepath.Join(dir, name))
		}
	}
}

func (s *Server) attachmentDir() string { return filepath.Join(s.dir, "attachments") }
func (s *Server) deletePendingAttachment(raw string) {
	id := normalizedAttachmentID(raw)
	m := attachmentID.FindStringSubmatch(id)
	if m == nil || !strings.EqualFold(m[1], "pending") {
		return
	}
	lock := s.assets.uploads.lockFor(id)
	lock.Lock()
	defer lock.Unlock()
	if path, _ := storedAttachment(s.attachmentDir(), id); path != "" {
		os.Remove(path)
		os.Remove(path + ".txt")
	}
}

func parseImageURL(raw, mime string) ([]byte, bool) {
	header, body, ok := strings.Cut(strings.Trim(raw, jsWhitespace), ",")
	if !ok || len(header) < 5 || !strings.EqualFold(header[:5], "data:") {
		return nil, false
	}
	var tokens []string
	for part := range strings.SplitSeq(header[5:], ";") {
		if t := strings.Trim(part, jsWhitespace); t != "" {
			tokens = append(tokens, t)
		}
	}
	if len(tokens) < 2 || !strings.EqualFold(tokens[0], mime) || !strings.EqualFold(tokens[len(tokens)-1], "base64") {
		return nil, false
	}
	body = strings.Map(func(r rune) rune {
		switch r {
		case '\t', '\n', '\f', '\r', ' ':
			return -1
		}
		return r
	}, body)
	if body == "" {
		return nil, false
	}
	b, e := base64.StdEncoding.DecodeString(body)
	return b, e == nil
}

// Match ordinary attachment permissions while publishing complete files to concurrent readers.
func writeAttachment(path string, b []byte) error {
	temp := path + "." + uuid.NewString() + ".part"
	f, err := os.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0666)
	if err != nil {
		return err
	}
	defer os.Remove(temp)
	if st, e := os.Lstat(path); e == nil && st.Mode().IsRegular() {
		err = f.Chmod(st.Mode().Perm())
	}
	if err == nil {
		_, err = f.Write(b)
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(temp, path)
}

func attachmentSegment(thread string) string {
	seg := strings.Trim(unsafeSegment.ReplaceAllString(strings.ToLower(thread), "-"), "-_")
	seg = strings.TrimRight(seg[:min(len(seg), 80)], "-_")
	if seg == "pending" {
		return "_pending"
	}
	return seg
}

func (s *Server) persistChatImage(thread, message string, idx int, a object) (object, error) {
	name, mime := rawString(a, "name"), rawString(a, "mimeType")
	fail := func(msg string, cause object) (object, error) {
		v := object{"_tag": "PersistChatAttachmentsError", "message": msg}
		if cause != nil {
			v["cause"] = cause
		}
		return nil, &rpcFailure{v}
	}
	b, ok := parseImageURL(rawString(a, "dataUrl"), mime)
	if !ok {
		return fail("Attachment "+name+" has an invalid image payload.", nil)
	}
	if a["sizeBytes"] != float64(len(b)) {
		return fail("Attachment "+name+" size does not match its payload.", nil)
	}
	seg := attachmentSegment(thread)
	if seg == "" {
		return fail("Could not allocate an attachment identifier.", nil)
	}
	key := fmt.Sprintf("%s:%d:%x", message, idx, sha256.Sum256(b))
	js, err := legacyJSONStringify([]byte(jsonValue([]string{thread, key})))
	if err != nil {
		return nil, err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(js)))[:32]
	id := fmt.Sprintf("%s-%s-%s-%s-%s-%s", seg, digest[:8], digest[8:12], digest[12:16], digest[16:20], digest[20:])
	path := filepath.Join(s.attachmentDir(), id+attachmentImageExt(mime, name))
	if err := writeAttachment(path, b); err != nil {
		return fail("Could not persist attachment "+name+".", reviewFileCause(err, "writeFile", path))
	}
	return object{"type": "image", "id": id, "name": name, "mimeType": mime, "sizeBytes": len(b)}, nil
}

func (s *Server) persistChatAttachments(ctx context.Context, p object) (object, error) {
	inputs := arrayField(p, "attachments")
	results := make([]object, len(inputs))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var group sync.WaitGroup
	var first error
	var once sync.Once
	jobs := make(chan int)
	for range min(2, len(inputs)) {
		group.Go(func() {
			for idx := range jobs {
				if ctx.Err() != nil {
					return
				}
				result, err := s.persistChatImage(rawString(p, "threadId"), rawString(p, "messageId"), idx, asObject(inputs[idx]))
				if err != nil {
					once.Do(func() { first = err; cancel() })
					return
				}
				results[idx] = result
			}
		})
	}
send:
	for idx := range inputs {
		select {
		case jobs <- idx:
		case <-ctx.Done():
			break send
		}
	}
	close(jobs)
	group.Wait()
	if first != nil {
		return nil, first
	}
	return object{"attachments": results}, ctx.Err()
}
