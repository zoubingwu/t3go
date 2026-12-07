package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type mediaClaims struct {
	Version   int    `json:"version"`
	Kind      string `json:"kind"`
	FilePath  string `json:"filePath"`
	Download  bool   `json:"download,omitempty"`
	Device    string `json:"device"`
	Inode     string `json:"inode"`
	ExpiresAt int64  `json:"expiresAt"`
}

func (s *Server) issueMediaFile(res object) (object, error) {
	path := expandHome(hostDrivePath(rawString(res, "path")))
	if !filepath.IsAbs(path) {
		var root string
		err := s.db.QueryRow(`SELECT coalesce(nullif(json_extract(t.payload_json,'$.worktreePath'),''),p.workspace_root)
			FROM orchestration_v2_projection_threads t JOIN projection_projects p ON p.project_id=t.project_id
			WHERE t.thread_id=? AND t.deleted_at IS NULL AND p.deleted_at IS NULL`, res["threadId"]).Scan(&root)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, assetFailure("AssetWorkspaceContextNotFoundError", res, nil)
		}
		if err != nil {
			return nil, assetFailure("AssetWorkspaceContextResolutionError", res, sqliteFailure(err))
		}
		path = filepath.Join(root, path)
	}
	f, canonical, err := s.openLocalMediaFile(path)
	if err != nil {
		return nil, mediaNotFound(res, path)
	}
	defer f.Close()
	if iconMIME[strings.ToLower(filepath.Ext(canonical))] == "" {
		return nil, assetFailure("AssetPreviewTypeValidationError", res, nil)
	}
	info, err := f.Stat()
	if err != nil {
		return nil, mediaNotFound(res, path)
	}
	device, inode, ok := assetFileIdentity(f, info)
	if !ok {
		return nil, mediaNotFound(res, path)
	}
	claims := mediaClaims{
		Version: 1, Kind: "media-file-exact", FilePath: canonical, Download: res["disposition"] == "attachment",
		Device: strconv.FormatUint(device, 10), Inode: strconv.FormatUint(inode, 10),
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	}
	out, err := s.signAsset(res, claims, filepath.Base(canonical), claims.ExpiresAt)
	if err != nil {
		return nil, err
	}
	out["fileRevision"] = fmt.Sprintf("%s:%s:%d:%d", claims.Device, claims.Inode, info.Size(), info.ModTime().UnixNano())
	header, _ := io.ReadAll(io.NewSectionReader(f, 0, 256<<10))
	if width, height := imageDimensions(header); width != 0 && height != 0 {
		out["imageDimensions"] = object{"width": width, "height": height}
	}
	return out, nil
}

func mediaNotFound(res object, path string) error {
	return &rpcFailure{object{"_tag": "AssetWorkspaceAssetNotFoundError", "resource": res, "checkedPath": path}}
}

func localMediaPath(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	if runtime.GOOS != "windows" {
		return true
	}
	volume := filepath.VolumeName(path)
	// A network or device path must not trigger remote authentication.
	return len(volume) == 2 && volume[1] == ':'
}

func (s *Server) openLocalMediaFile(path string) (*os.File, string, error) {
	if !localMediaPath(path) {
		return nil, "", os.ErrNotExist
	}
	canonical, err := filepath.EvalSymlinks(filepath.Clean(path))
	if err != nil || !localMediaPath(canonical) {
		return nil, "", os.ErrNotExist
	}
	f, err := s.openResolvedAssetFile("", canonical, true)
	return f, canonical, err
}

func (s *Server) serveMediaFile(w http.ResponseWriter, r *http.Request, payload []byte, filename string) {
	var claims mediaClaims
	name, err := url.PathUnescape(filename)
	if err != nil || json.Unmarshal(payload, &claims) != nil || name != filepath.Base(claims.FilePath) {
		assetMissing(w, r)
		return
	}
	mime := iconMIME[strings.ToLower(filepath.Ext(claims.FilePath))]
	if mime == "" {
		assetMissing(w, r)
		return
	}
	f, canonical, err := s.openLocalMediaFile(claims.FilePath)
	if err != nil {
		assetMissing(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || canonical != claims.FilePath {
		assetMissing(w, r)
		return
	}
	device, inode, ok := assetFileIdentity(f, info)
	if !ok || claims.Device != strconv.FormatUint(device, 10) || claims.Inode != strconv.FormatUint(inode, 10) {
		assetMissing(w, r)
		return
	}
	if claims.Download {
		mime = "application/octet-stream"
		w.Header().Set("Content-Disposition", downloadDisposition(name))
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	}
	serveAssetFile(w, r, f, mime, true)
}
