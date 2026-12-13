// Package httpbody applies the content coding negotiated for an HTTP response.
package httpbody

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"io"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

var encodingMember = regexp.MustCompile("^([a-z0-9!#$%&'*+.^_`|~-]+)(?:[ \\t]*;[ \\t]*q=(0(?:\\.[0-9]{0,3})?|1(?:\\.0{0,3})?))?$")
var noTransform = regexp.MustCompile(`(?i)(?:^|[\s,])no-transform(?:$|[\s,;])`)

func negotiate(header string) string {
	accepted := map[string]bool{}
	for part := range strings.SplitSeq(strings.ToLower(header), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		match := encodingMember.FindStringSubmatch(part)
		if match == nil {
			return ""
		}
		q := match[2]
		accepted[match[1]] = q == "" || strings.Trim(q, "0.") != ""
	}
	for _, name := range []string{"zstd", "br", "gzip", "deflate"} {
		allowed, set := accepted[name]
		if allowed || (!set && accepted["*"]) {
			return name
		}
	}
	return ""
}

func compressible(value string) bool {
	media, _, _ := strings.Cut(value, ";")
	media = strings.ToLower(strings.TrimSpace(media))
	return strings.HasPrefix(media, "text/") || strings.HasSuffix(media, "+json") || strings.HasSuffix(media, "+xml") || media == "application/json" || media == "application/javascript" || media == "application/xml" || media == "application/wasm"
}

func vary(h http.Header) {
	for _, header := range h.Values("Vary") {
		for member := range strings.SplitSeq(header, ",") {
			m := strings.TrimSpace(member)
			if m == "*" || strings.EqualFold(m, "Accept-Encoding") {
				return
			}
		}
	}
	h.Add("Vary", "Accept-Encoding")
}

type encoder interface {
	io.WriteCloser
	Flush() error
}

func compressor(w io.Writer, coding string) encoder {
	switch coding {
	case "zstd":
		z, _ := zstd.NewWriter(w, zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(5)), zstd.WithEncoderConcurrency(1))
		return z
	case "br":
		return brotli.NewWriterLevel(w, 5)
	case "gzip":
		z, _ := gzip.NewWriterLevel(w, 6)
		return z
	default:
		z, _ := zlib.NewWriterLevel(w, 6)
		return z
	}
}

type writer struct {
	http.ResponseWriter
	request *http.Request
	pending bytes.Buffer
	status  int
	headers http.Header
	sent    bool
	stream  io.Writer
	encoder encoder
}

func Compress(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cw := &writer{ResponseWriter: w, request: r, headers: w.Header().Clone()}
		next.ServeHTTP(cw, r)
		if !cw.sent {
			cw.send(cw.pending.Bytes(), cw.pending.Len() > 0)
		}
		if cw.encoder != nil {
			if err := cw.encoder.Close(); err != nil {
				panic(http.ErrAbortHandler)
			}
		}
	})
}
func (w *writer) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *writer) Header() http.Header         { return w.headers }

func (w *writer) WriteHeader(code int) {
	if w.sent || w.status != 0 {
		return
	}
	// Snapshot header values when the handler commits, before negotiating the wire encoding.
	h := w.ResponseWriter.Header()
	clear(h)
	for k, v := range w.headers {
		h[k] = slices.Clone(v)
	}
	if code >= 100 && code < 200 {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.status = code
}
func (w *writer) Write(b []byte) (int, error) {
	if w.stream != nil {
		return w.stream.Write(b)
	}
	if w.status == 0 {
		w.WriteHeader(200)
	}
	// Finite JSON and file responses declare their body form explicitly. Bound
	// the prefix retained for any handler using the ordinary ResponseWriter.
	if w.pending.Len()+len(b) > 65536 {
		if err := w.beginStream(); err != nil {
			return 0, err
		}
		return w.stream.Write(b)
	}
	return w.pending.Write(b)
}
func (w *writer) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.sent = true
	}
	return conn, rw, err
}
func (w *writer) coding(size int64, hasBody bool) string {
	h := w.ResponseWriter.Header()
	if w.status < 200 || w.status == 204 || w.status == 206 || w.status == 304 {
		return ""
	}
	if h.Values("Content-Encoding") != nil {
		if strings.EqualFold(strings.TrimSpace(h.Get("Content-Encoding")), "identity") {
			h.Del("Content-Encoding")
		}
		return ""
	}
	if !hasBody || !compressible(h.Get("Content-Type")) || noTransform.MatchString(h.Get("Cache-Control")) {
		return ""
	}
	vary(h)
	if size >= 0 && size < 512 {
		return ""
	}
	name := negotiate(strings.Join(w.request.Header.Values("Accept-Encoding"), ","))
	if name != "" {
		h.Set("Content-Encoding", name)
		if tag := h.Get("ETag"); tag != "" && !strings.HasPrefix(tag, "W/") {
			h.Set("ETag", "W/"+tag)
		}
	}
	return name
}
func (w *writer) send(b []byte, hasBody bool) {
	if w.status == 0 {
		w.WriteHeader(200)
	}
	h := w.ResponseWriter.Header()
	if len(b) > 0 && h.Get("Content-Type") == "" {
		h.Set("Content-Type", http.DetectContentType(b))
	}
	if name := w.coding(int64(len(b)), hasBody); name != "" {
		var compressed bytes.Buffer
		z := compressor(&compressed, name)
		_, _ = z.Write(b)
		_ = z.Close()
		b = compressed.Bytes()
	}
	if hasBody && w.status != 204 && w.status != 304 {
		h.Set("Content-Length", strconv.Itoa(len(b)))
	}
	w.sent = true
	w.ResponseWriter.WriteHeader(w.status)
	if w.request.Method == "HEAD" {
		return
	}
	if len(b) > 0 {
		_, _ = w.ResponseWriter.Write(b)
		return
	}
	if !hasBody && h.Get("Content-Length") == "" && w.status >= 200 && w.status != 204 && w.status != 304 {
		// Empty Effect responses do not acquire an inferred Content-Length: 0.
		_ = http.NewResponseController(w.ResponseWriter).Flush()
	}
}

// Bytes writes an already encoded body without buffering a second copy.
func Bytes(w http.ResponseWriter, status int, b []byte) {
	w.WriteHeader(status)
	if cw, ok := w.(*writer); ok {
		cw.send(b, true)
		return
	}
	_, _ = w.Write(b)
}

func (w *writer) startStream(size int64) {
	if w.status == 0 {
		w.WriteHeader(200)
	}
	h := w.ResponseWriter.Header()
	name := w.coding(size, true)
	if name != "" {
		h.Del("Content-Length")
	}
	w.sent = true
	w.ResponseWriter.WriteHeader(w.status)
	w.stream = w.ResponseWriter
	if w.request.Method == "HEAD" {
		w.stream = io.Discard
		return
	}
	if name != "" {
		w.encoder = compressor(w.ResponseWriter, name)
		w.stream = w.encoder
	}
}
func (w *writer) beginStream() error {
	if w.status == 0 {
		w.WriteHeader(200)
	}
	size, err := strconv.ParseInt(w.ResponseWriter.Header().Get("Content-Length"), 10, 64)
	if err != nil {
		size = -1
	}
	w.startStream(size)
	_, err = w.pending.WriteTo(w.stream)
	return err
}

func (w *writer) FlushError() error {
	if !w.sent {
		if err := w.beginStream(); err != nil {
			return err
		}
	}
	if w.encoder != nil {
		if err := w.encoder.Flush(); err != nil {
			return err
		}
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}
func (w *writer) Flush() { _ = w.FlushError() }

type chunkEncoder struct{ w *writer }

func (e chunkEncoder) Write(b []byte) (int, error) {
	n, err := e.w.encoder.Write(b)
	if err == nil {
		err = e.w.FlushError()
	}
	return n, err
}

// Stream keeps file reads incremental. HEAD negotiates the same representation without reading src.
func Stream(w http.ResponseWriter, r *http.Request, status int, size int64, src io.Reader) {
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.WriteHeader(status)
	if cw, ok := w.(*writer); ok {
		cw.startStream(size)
		if r.Method == "HEAD" {
			return
		}
		var err error
		if cw.encoder == nil {
			_, err = io.Copy(cw.stream, src)
		} else {
			// Flush each input chunk, even when a large file compresses to a few bytes.
			buf := make([]byte, min(size, 65536))
			_, err = io.CopyBuffer(chunkEncoder{cw}, struct{ io.Reader }{src}, buf)
		}
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		return
	}
	if r.Method != "HEAD" {
		_, _ = io.Copy(w, src)
	}
}
