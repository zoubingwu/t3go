package server

import (
	"net/http"
	"os"
	"path/filepath"
	"time"
)

type themeBackgroundClaims struct {
	Version int    `json:"version"`
	Kind    string `json:"kind"`
	Theme   string `json:"themeId"`
	Expires int64  `json:"expiresAt"`
}

func (s *Server) issueThemeBackground(res object) (object, error) {
	id := rawString(res, "themeId")
	claims := themeBackgroundClaims{1, "environment-theme-background", id, time.Now().Add(time.Hour).UnixMilli()}
	return s.signAsset(res, claims, id+"-background", claims.Expires)
}

func (s *Server) serveThemeBackground(w http.ResponseWriter, r *http.Request, id string) {
	dir, err := filepath.EvalSymlinks(filepath.Join(s.dir, "themes"))
	if err != nil || !filepath.IsLocal(id) || filepath.Base(id) != id {
		assetMissing(w, r)
		return
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		assetMissing(w, r)
		return
	}
	defer root.Close()
	for _, ext := range backgroundExts {
		name := id + ext
		before, err := root.Lstat(name)
		if err != nil || !before.Mode().IsRegular() || before.Size() > backgroundMaxBytes {
			continue
		}
		f, err := root.OpenFile(name, os.O_RDONLY|nonblockFlag|nofollowFlag, 0)
		if err == nil {
			defer f.Close()
			current, err := f.Stat()
			if err == nil && os.SameFile(current, before) && current.Size() <= backgroundMaxBytes {
				serveAssetFile(w, r, f, iconMIME[ext], assetMedia)
				return
			}
		}
		break
	}
	assetMissing(w, r)
}
