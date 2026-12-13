package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const standardFileLimit = 50 << 20
const directFileLimit = 2 << 30

var tailnetV4 = netip.MustParsePrefix("100.64.0.0/10")
var tailnetV6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")

func fileUploadCapabilities(r *http.Request) object {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || r.Header.Values("Cf-Ray") != nil {
		return nil
	}
	addr := peer.Addr().Unmap()
	forwarded := r.Header.Values("X-Forwarded-For")
	if addr.IsLoopback() && len(forwarded) > 0 {
		chain := strings.Split(forwarded[len(forwarded)-1], ",")
		ip, err := netip.ParseAddr(strings.TrimSpace(chain[len(chain)-1]))
		if err != nil {
			return nil
		}
		addr = ip.Unmap()
	}
	tailscale := tailnetV4.Contains(addr) || tailnetV6.Contains(addr)
	if !addr.IsLoopback() && !tailscale {
		return nil
	}
	caps := object{"maxUploadBytes": directFileLimit}
	if tailscale && len(forwarded) == 0 && r.Header.Values("Forwarded") == nil {
		caps["tailscalePeer"] = true
	}
	return caps
}

const uploadPrefix = "/api/attachments/upload/"

type uploadState struct {
	sweepMu   sync.Mutex
	lastSweep time.Time
	locks     [64]sync.Mutex
}

func (u *uploadState) lockFor(id string) *sync.Mutex {
	return &u.locks[sha256.Sum256([]byte(id))[0]%64]
}

type uploadClaims struct {
	Version int    `json:"version"`
	Kind    string `json:"kind"`
	Type    string `json:"type"`
	ID      string `json:"attachmentId"`
	Name    string `json:"name"`
	MIME    string `json:"mimeType"`
	Size    int64  `json:"sizeBytes"`
	Expires int64  `json:"expiresAt"`
}

func (s *Server) issueUpload(p object) (object, error) {
	now := time.Now()
	u := &s.assets.uploads
	u.sweepMu.Lock()
	if now.Sub(u.lastSweep) >= 15*time.Minute {
		u.lastSweep = now
		sweepPending(s.attachmentDir(), now)
	}
	u.sweepMu.Unlock()
	kind := rawString(p, "type")
	if kind == "" {
		kind = "image"
	}
	name, mime := rawString(p, "name"), rawString(p, "mimeType")
	id := "pending-" + uuid.NewString()
	if kind == "file" {
		main, _, _ := strings.Cut(mime, ";")
		if strings.EqualFold(strings.TrimSpace(main), "image/svg+xml") && !strings.HasSuffix(strings.ToLower(name), ".svg") {
			name += ".svg"
		}
		id += "-" + attachmentNameExt(name)[1:]
	}
	size, _ := p["sizeBytes"].(float64)
	claims := uploadClaims{1, "attachment-upload", kind, id, name, mime, int64(size), now.Add(10 * time.Minute).UnixMilli()}
	token, err := s.signedToken(claims)
	if err != nil {
		return nil, &rpcFailure{object{"_tag": "AttachmentUploadSigningKeyError", "cause": s.assetKeyCause(err)}}
	}
	return object{"attachmentId": id, "relativeUrl": uploadPrefix + token, "expiresAt": claims.Expires}, nil
}

func (s *Server) serveUpload(w http.ResponseWriter, r *http.Request) {
	payload := s.assetPayload(strings.TrimPrefix(r.URL.EscapedPath(), uploadPrefix))
	c := uploadClaims{Type: "image"}
	if json.Unmarshal(payload, &c) != nil || c.Version != 1 || c.Kind != "attachment-upload" || c.Expires <= time.Now().UnixMilli() || !attachmentID.MatchString(c.ID) || (c.Type != "image" && c.Type != "file") {
		assetMissing(w, r)
		return
	}
	if r.Header.Get("Content-Length") != "" && r.ContentLength != c.Size {
		uploadReply(w, 400, "Content-Length must match the upload size.")
		return
	}
	if c.Type == "file" && c.Size > standardFileLimit && fileUploadCapabilities(r) == nil {
		uploadReply(w, http.StatusRequestEntityTooLarge, "This connection accepts files up to 50 MB.")
		return
	}
	status, detail := s.storeUpload(c, r.Body)
	uploadReply(w, status, detail)
}

func uploadReply(w http.ResponseWriter, status int, detail string) {
	if detail != "" {
		w.Header().Set("Content-Type", "text/plain")
	}
	w.WriteHeader(status)
	if detail != "" {
		io.WriteString(w, detail)
	}
}

const uploadFailed = "Failed to persist upload."

func (s *Server) storeUpload(c uploadClaims, body io.Reader) (int, string) {
	ext := attachmentNameExt(c.Name)
	if c.Type == "image" {
		ext = attachmentImageExt(c.MIME, c.Name)
	}
	path := filepath.Join(s.attachmentDir(), c.ID+ext)
	if err := os.MkdirAll(s.attachmentDir(), 0700); err != nil {
		return 500, uploadFailed
	}
	temp := path + "." + uuid.NewString() + ".part"
	f, err := os.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0666)
	if err != nil {
		return 500, uploadFailed
	}
	defer os.Remove(temp)
	h := sha256.New()
	buf := make([]byte, 64<<10)
	var received int64
	for {
		n, e := body.Read(buf)
		received += int64(n)
		if received > c.Size {
			break
		}
		if n > 0 {
			_, err = f.Write(buf[:n])
			if err != nil {
				break
			}
			h.Write(buf[:n])
		}
		if e != nil {
			if e != io.EOF {
				err = e
			}
			break
		}
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return 500, uploadFailed
	}
	if received != c.Size {
		return 400, fmt.Sprintf("Body was %d bytes, expected %d.", received, c.Size)
	}
	return s.assets.uploads.publish(c.ID, temp, path, received, h.Sum(nil))
}

func (u *uploadState) publish(id, temp, path string, received int64, digest []byte) (int, string) {
	mu := u.lockFor(id)
	mu.Lock()
	defer mu.Unlock()
	err := os.Link(temp, path)
	if err != nil && !errors.Is(err, os.ErrExist) {
		err = copyUpload(temp, path)
	}
	if errors.Is(err, os.ErrExist) {
		existing, err := os.OpenFile(path, os.O_RDONLY|nonblockFlag|nofollowFlag, 0)
		if err != nil {
			return 500, uploadFailed
		}
		defer existing.Close()
		info, e := existing.Stat()
		if e != nil || !info.Mode().IsRegular() {
			return 500, uploadFailed
		}
		const conflict = "Attachment already uploaded."
		if info.Size() != received {
			return 409, conflict
		}
		old := sha256.New()
		if _, e = io.Copy(old, existing); e != nil {
			return 500, uploadFailed
		}
		if !bytes.Equal(old.Sum(nil), digest) {
			return 409, conflict
		}
	} else if err != nil {
		return 500, uploadFailed
	}
	return 204, ""
}

func copyUpload(from, to string) error {
	src, e := os.Open(from)
	if e != nil {
		return e
	}
	defer src.Close()
	return copyExclusive(src, to)
}
