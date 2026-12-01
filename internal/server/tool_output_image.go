package server

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
)

type toolImageClaims struct {
	Version int    `json:"version"`
	Kind    string `json:"kind"`
	Thread  string `json:"threadId"`
	Item    string `json:"itemId"`
	Index   int    `json:"index"`
	Expires int64  `json:"expiresAt"`
}

type assetImage struct {
	mime string
	data []byte
}

func findToolImage(output any, index int) *assetImage {
	blocks, ok := output.([]any)
	if !ok {
		blocks, ok = asObject(output)["content"].([]any)
	}
	if !ok {
		blocks = []any{output}
	}
	for _, v := range blocks {
		marker, data := toolImage(v)
		if marker == nil {
			continue
		}
		if index > 0 {
			index--
			continue
		}
		if data == nil || jsLength(*data) > ((10<<20)+2)/3*4 {
			return nil
		}
		return &assetImage{rawString(marker, "mimeType"), nodeBase64(*data)}
	}
	return nil
}

func nodeBase64(s string) []byte {
	s, _, _ = strings.Cut(s, "=")
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '-':
			return '+'
		case r == '_':
			return '/'
		case r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '+' || r == '/':
			return r
		}
		return -1
	}, s)
	if len(s)%4 == 1 {
		s = s[:len(s)-1]
	}
	b, _ := base64.RawStdEncoding.DecodeString(s)
	return b
}

func (s *Server) toolImage(thread, item string, index int) (*assetImage, error) {
	t, err := s.storedTurnItem(thread, item)
	if err != nil {
		return nil, err
	}
	if index < 0 || index >= 8 || t["type"] != "dynamic_tool" {
		return nil, nil
	}
	return findToolImage(t["output"], index), nil
}

func (s *Server) issueToolImage(res object) (object, error) {
	thread, item := rawString(res, "threadId"), rawString(res, "itemId")
	i, _ := res["index"].(float64)
	image, err := s.toolImage(thread, item, int(i))
	if err != nil {
		var readErr *turnItemReadError
		var inner object
		if errors.As(err, &readErr) {
			inner = namedCause(readErr.name, readErr.message, nil)
		} else {
			inner = sqliteFailure(err)
		}
		cause := namedCause("ProjectionStoreReadError", "Failed to read orchestration projection for thread "+thread+".", inner)
		return nil, assetFailure("AssetWorkspaceAssetInspectionError", res, namedCause("OrchestratorProjectionError", "Failed to load orchestration projection for thread "+thread+".", cause))
	}
	if image == nil {
		return nil, assetFailure("AssetWorkspaceAssetNotFoundError", res, nil)
	}
	expires := time.Now().Add(time.Hour).UnixMilli()
	claims := toolImageClaims{1, "tool-output-image", thread, item, int(i), expires}
	name := fmt.Sprintf("image-%d.%s", claims.Index+1, strings.TrimPrefix(image.mime, "image/"))
	result, err := s.signAsset(res, claims, name, expires)
	if err == nil {
		if w, h := imageDimensions(image.data); w > 0 && h > 0 {
			result["imageDimensions"] = object{"width": w, "height": h}
		}
	}
	return result, err
}
