package server

import (
	"reflect"
	"regexp"
	"strings"
)

var encodedImageBody = regexp.MustCompile(`^[A-Za-z0-9+/_-]+={0,2}$`)
var previewImageSuffix = regexp.MustCompile(`(?i)\.(avif|bmp|gif|ico|heic|heif|jpeg|jpg|png|svg|tif|tiff|webp)$`)
var previewURLScheme = regexp.MustCompile(`(?i)^[a-z][a-z0-9+.-]+://`)

func stripToolImageBytes(item object) bool {
	if item["type"] != "dynamic_tool" {
		return false
	}
	output := item["output"]
	served := map[uintptr]bool{}
	path := strings.TrimSpace(rawString(item, "viewedImagePath"))
	previewsFile := jsLength(path) <= 4096 && !strings.ContainsAny(path, "\r\n") && (!previewURLScheme.MatchString(path) || strings.HasPrefix(strings.ToLower(path), "file:")) && previewImageSuffix.MatchString(path)
	if !previewsFile {
		blocks, ok := output.([]any)
		if !ok {
			blocks, ok = asObject(output)["content"].([]any)
		}
		if !ok {
			blocks = []any{output}
		}
		count := 0
		for _, block := range blocks {
			marker, data := toolImage(block)
			if marker == nil {
				continue
			}
			if data == nil || jsLength(*data) <= ((10<<20)+2)/3*4 {
				served[reflect.ValueOf(block).Pointer()] = true
			}
			count++
			if count == 8 {
				break
			}
		}
	}
	return stripImageValue(output, "", served, 0)
}

func stripImageValue(value any, key string, served map[uintptr]bool, depth int) bool {
	if depth > 32 {
		return false
	}
	changed := false
	switch v := value.(type) {
	case []any:
		for _, child := range v {
			if stripImageValue(child, "", served, depth+1) {
				changed = true
			}
		}
	case object:
		if served[reflect.ValueOf(v).Pointer()] {
			return false
		}
		kind := rawString(v, "type")
		body := kind == "image" || key == "image"
		if _, hasType := v["type"]; !hasType || kind == "base64" || strings.HasPrefix(strings.ToLower(kind), "image/") {
			for _, mimeKey := range []string{"mimeType", "mime_type", "media_type", "type"} {
				body = body || strings.HasPrefix(strings.ToLower(rawString(v, mimeKey)), "image/")
			}
		}
		for childKey, child := range v {
			if body && (childKey == "data" || childKey == "blob" || childKey == "base64") {
				if s, ok := child.(string); ok && len(s) >= 64 && encodedImageBody.MatchString(s) {
					delete(v, childKey)
					v["sizeBytes"] = len(strings.TrimRight(s, "=")) * 3 / 4
					changed = true
					continue
				}
			}
			if stripImageValue(child, childKey, served, depth+1) {
				changed = true
			}
		}
	}
	return changed
}
