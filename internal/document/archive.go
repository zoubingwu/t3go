package document

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/unicode"
)

const maxExpanded = 32 << 20

var drivePrefix = regexp.MustCompile(`^[a-zA-Z]:`)

func Supported(ext string) bool {
	switch ext {
	case ".docx", ".xlsx", ".pptx", ".odt", ".ods", ".odp", ".epub", ".ipynb", ".rtf":
		return true
	}
	return false
}

type documentArchive struct {
	parts    [][2]string
	epub     map[string]*zip.File
	expanded uint64
}

var errArchiveLimit = errors.New("document archive limit")

func xmlEncoding(b []byte) string {
	encoding := unicode.UTF8
	switch {
	case bytes.HasPrefix(b, []byte{0xff, 0xfe}) || bytes.HasPrefix(b, []byte{'<', 0}):
		encoding = unicode.UTF16(unicode.LittleEndian, unicode.UseBOM)
	case bytes.HasPrefix(b, []byte{0xfe, 0xff}) || bytes.HasPrefix(b, []byte{0, '<'}):
		encoding = unicode.UTF16(unicode.BigEndian, unicode.UseBOM)
	default:
		b = bytes.TrimPrefix(b, []byte{0xef, 0xbb, 0xbf})
	}
	out, _ := encoding.NewDecoder().Bytes(b)
	return string(out)
}
func foldPart(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 32
		}
		return r
	}, s)
}
func archiveName(f *zip.File) (string, error) {
	for extra := f.Extra; len(extra) >= 4; {
		field, n := binary.LittleEndian.Uint16(extra), int(binary.LittleEndian.Uint16(extra[2:]))
		extra = extra[4:]
		if n > len(extra) {
			return "", ErrRejected
		}
		v := extra[:n]
		extra = extra[n:]
		if field == 0x7075 && len(v) >= 6 && v[0] == 1 && binary.LittleEndian.Uint32(v[1:]) == crc32.ChecksumIEEE([]byte(f.Name)) {
			name, _ := unicode.UTF8.NewDecoder().Bytes(v[5:])
			return string(name), nil
		}
	}
	if f.Flags&0x800 == 0 {
		return charmap.CodePage437.NewDecoder().String(f.Name)
	}
	return unicode.UTF8.NewDecoder().String(f.Name)
}

func unpack(data []byte, ext string) (*documentArchive, error) {
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, ErrRejected
	}
	if len(z.File) > 2048 {
		return nil, errArchiveLimit
	}
	a := &documentArchive{epub: make(map[string]*zip.File)}
	for _, f := range z.File {
		name, err := archiveName(f)
		if err != nil {
			return nil, err
		}
		if f.Flags&1 != 0 || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") || drivePrefix.MatchString(name) || slices.Contains(strings.Split(name, "/"), "..") {
			return nil, ErrRejected
		}
		switch foldPart(path.Ext(name)) {
		case ".xml", ".rels", ".xhtml", ".html", ".htm", ".xht", ".opf", ".svg":
		default:
			if ext == ".epub" {
				a.epub[name] = f
			}
			continue
		}
		value, err := a.readPart(f)
		if err != nil {
			return nil, err
		}
		a.parts = append(a.parts, [2]string{name, value})
	}
	return a, nil
}

func (a *documentArchive) readPart(f *zip.File) (string, error) {
	size := f.UncompressedSize64
	if size > maxExpanded || size > max(1024, f.CompressedSize64*200) || a.expanded+size > maxExpanded {
		return "", errArchiveLimit
	}
	a.expanded += size
	raw, err := f.OpenRaw()
	if err != nil {
		return "", ErrRejected
	}
	var reader io.Reader = raw
	var zipped io.ReadCloser
	switch f.Method {
	case zip.Store:
		if f.CompressedSize64 != size {
			return "", ErrRejected
		}
	case zip.Deflate:
		zipped = flate.NewReader(raw)
		reader = zipped
	default:
		return "", ErrRejected
	}
	b, err := io.ReadAll(io.LimitReader(reader, int64(size)+1))
	if zipped != nil {
		zipped.Close()
	}
	if uint64(len(b)) > size {
		return "", errArchiveLimit
	}
	if err != nil || uint64(len(b)) != size {
		return "", ErrRejected
	}
	return xmlEncoding(b), nil
}
