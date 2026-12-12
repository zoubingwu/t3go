package server

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type assetState struct {
	key      cachedSigningSecret
	favicons faviconCache
	uploads  uploadState
}

// The order is part of the encoded payload, and therefore the issued URL.
type faviconClaims struct {
	Version  int             `json:"version"`
	Kind     string          `json:"kind"`
	Root     string          `json:"workspaceRoot,omitempty"`
	Relative json.RawMessage `json:"relativePath,omitempty"`
	File     string          `json:"filePath,omitempty"`
	Expires  int64           `json:"expiresAt"`
}

type cachedSigningSecret struct {
	mu  sync.Mutex
	key []byte
}

func (secret *cachedSigningSecret) load(path string) ([]byte, error) {
	secret.mu.Lock()
	defer secret.mu.Unlock()
	if secret.key != nil {
		return secret.key, nil
	}
	key, err := loadSigningSecret(path)
	if err == nil {
		secret.key = key
	}
	return key, err
}

func (s *Server) assetKey() ([]byte, error) {
	return s.assets.key.load(filepath.Join(s.dir, "secrets", "asset-access-signing-key.bin"))
}

func loadSigningSecret(path string) ([]byte, error) {

	b, err := os.ReadFile(path)
	if err == nil && len(b) == 0 {
		if err = os.Remove(path); err == nil {
			err = os.ErrNotExist
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		b = make([]byte, 32)
		rand.Read(b)
		err = installSecretFile(path, b)
		if errors.Is(err, os.ErrExist) {
			b, err = os.ReadFile(path)
		}
	}
	if err != nil || len(b) == 0 {
		if err == nil {
			err = errors.New("empty signing key")
		}
		return nil, err
	}
	return b, nil
}

func installSecretFile(path string, key []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".secret-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(key); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Link(f.Name(), path)
}

func assetMAC(key []byte, payload string) []byte {
	m := hmac.New(sha256.New, key)
	io.WriteString(m, payload)
	return m.Sum(nil)
}

func assetFailure(tag string, res, cause object) error {
	out := object{"_tag": tag, "resource": res}
	if cause != nil {
		out["cause"] = cause
	}
	return &rpcFailure{out}
}

func (s *Server) signedToken(claims any) (string, error) {
	data, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	encoded, err := legacyJSONStringify(data)
	if err != nil {
		return "", err
	}
	key, err := s.assetKey()
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString([]byte(encoded))
	return payload + "." + base64.RawURLEncoding.EncodeToString(assetMAC(key, payload)), nil
}
func (s *Server) assetKeyCause(err error) object {
	path := filepath.Join(s.dir, "secrets", "asset-access-signing-key.bin")
	return namedCause("SecretStoreReadError", "Failed to read secret asset-access-signing-key.", reviewFileCause(err, "readFile", path))
}
func (s *Server) signAsset(res object, claims any, name string, expires int64) (object, error) {
	token, err := s.signedToken(claims)
	if err != nil {
		return nil, assetFailure("AssetSigningKeyLoadError", res, s.assetKeyCause(err))
	}
	return object{"relativeUrl": "/api/assets/" + token + "/" + launchIDPart(name), "expiresAt": expires}, nil
}

func (s *Server) assetPayload(token string) []byte {
	payload, signature, ok := strings.Cut(token, ".")
	if !ok || payload == "" || signature == "" {
		return nil
	}
	sig, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil || len(sig) != sha256.Size {
		return nil
	}
	key, err := s.assetKey()
	if err != nil || !hmac.Equal(sig, assetMAC(key, payload)) {
		return nil
	}
	b, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil
	}
	return b
}

func (s *Server) issueAssetURL(res object) (object, error) {
	if res["_tag"] == "attachment" {
		return s.issueAttachment(res)
	}
	if res["_tag"] == "environment-theme-background" {
		return s.issueThemeBackground(res)
	}
	if res["_tag"] == "tool-output-image" {
		return s.issueToolImage(res)
	}
	switch res["_tag"] {
	case "media-file", "workspace-file", "draft-workspace-file":
		return s.issueMediaFile(res)
	}
	if res["_tag"] != "project-favicon" {
		return nil, fmt.Errorf("unsupported asset resource %q", res["_tag"])
	}
	cwd := rawString(res, "cwd")
	var override sql.NullString
	var project string
	err := s.db.QueryRow("SELECT project_id, favicon_path FROM projection_projects WHERE workspace_root=? AND deleted_at IS NULL ORDER BY created_at,project_id LIMIT 1", cwd).Scan(&project, &override)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, assetFailure("AssetWorkspaceContextNotFoundError", res, nil)
	}
	if err != nil {
		return nil, assetFailure("AssetWorkspaceContextResolutionError", res, sqliteFailure(err))
	}
	root, err := normalizeDirectory(cwd, false)
	if err != nil {
		return nil, assetFailure("AssetWorkspaceRootNormalizationError", res, workspaceRootCause(cwd, err))
	}
	phase := s.clones.checkoutPhase(project, cwd)
	var source string
	if phase == "" || phase == "done" {
		if phase == "done" {
			s.assets.favicons.invalidate(root)
		}
		source, err = s.faviconPath(root, override.String)
	}
	if err != nil {
		return nil, assetFailure("AssetProjectFaviconResolutionError", res, asFaviconCause(err))
	}
	const bucket = int64(30 * time.Minute / time.Millisecond)
	expires := (time.Now().UnixMilli()/bucket + 2) * bucket
	claims := faviconClaims{Version: 1, Kind: "project-favicon", Root: realOrClean(root), Relative: json.RawMessage("null"), Expires: expires}
	filename := "project-favicon-missing"
	if source != "" {
		external := filepath.IsAbs(override.String) && filepath.Clean(override.String) == source
		name, err := filepath.Rel(root, source)
		if err != nil && !external {
			return nil, err
		}
		if external {
			name = source
		}
		if !previewImage(name) {
			return nil, assetFailure("AssetPreviewTypeValidationError", res, nil)
		}
		f, canonical, err := s.openFavicon(claims.Root, source, external)
		if err != nil {
			return nil, assetFailure("AssetProjectFaviconNotFoundError", res, nil)
		}
		defer f.Close()
		if !previewImage(canonical) {
			return nil, assetFailure("AssetPreviewTypeValidationError", res, nil)
		}
		digest := sha256.New()
		if _, err = io.Copy(digest, f); err != nil {
			return nil, assetFailure("AssetProjectFaviconInspectionError", res, reviewFileCause(err, "readFile", canonical))
		}
		filename = fmt.Sprintf("v%x-%s", digest.Sum(nil), filepath.Base(name))
		if external {
			claims.Kind, claims.Root, claims.Relative, claims.File = "project-favicon-external", "", nil, canonical
		} else {
			claims.Relative, err = json.Marshal(name)
			if err != nil {
				return nil, err
			}
		}
		source = name
	}
	out, err := s.signAsset(res, claims, filename, expires)
	if err == nil && source != "" {
		out["sourcePath"] = source
	}
	return out, err
}

func (s *Server) openFavicon(root, path string, external bool) (*os.File, string, error) {
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, "", err
	}
	f, err := s.openResolvedAssetFile(root, canonical, external)
	return f, canonical, err
}

func (s *Server) openResolvedAssetFile(root, canonical string, external bool) (*os.File, error) {
	if !filepath.IsAbs(canonical) || s.internalFile(canonical) {
		return nil, os.ErrNotExist
	}
	var f *os.File
	before, err := os.Stat(canonical)
	if err != nil || !before.Mode().IsRegular() {
		return nil, os.ErrNotExist
	}
	if external {
		f, err = os.OpenFile(canonical, os.O_RDONLY|nofollowFlag|nonblockFlag, 0)
	} else {
		rel, e := filepath.Rel(root, canonical)
		if e != nil || !filepath.IsLocal(rel) {
			return nil, os.ErrNotExist
		}
		dir, e := os.OpenRoot(root)
		if e != nil {
			return nil, e
		}
		defer dir.Close()
		f, err = dir.OpenFile(rel, os.O_RDONLY|nofollowFlag|nonblockFlag, 0)
	}
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !os.SameFile(before, info) {
		f.Close()
		return nil, os.ErrNotExist
	}
	return f, nil
}
