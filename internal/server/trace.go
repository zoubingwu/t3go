package server

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"time"
)

type traceLog struct {
	path     string
	maxBytes int64
	files    int
	mu       sync.Mutex
}

var secretParams = regexp.MustCompile(`(?i)([?&"\s]|^)(wsTicket|dpop|token)=[^&#"\\\s]*`)

func (l *traceLog) append(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(l.path), 0700); err != nil {
		return err
	}
	info, err := os.Stat(l.path)
	if err == nil && info.Size() > 0 && info.Size()+int64(len(data)) > l.maxBytes {
		for i := l.files; i >= 1; i-- {
			prev := l.path
			if i > 1 {
				prev = fmt.Sprintf("%s.%d", l.path, i-1)
			}
			if e := os.Rename(prev, fmt.Sprintf("%s.%d", l.path, i)); e != nil && !errors.Is(e, os.ErrNotExist) {
				return e
			}
		}
		if l.files == 0 {
			if err = os.Truncate(l.path, 0); err != nil {
				return err
			}
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

type kv struct {
	Key   string
	Value otlpValue
}
type otlpValue struct {
	String *string                       `json:"stringValue"`
	Bool   *bool                         `json:"boolValue"`
	Int    json.RawMessage               `json:"intValue"`
	Double *float64                      `json:"doubleValue"`
	Bytes  *string                       `json:"bytesValue"`
	Array  *struct{ Values []otlpValue } `json:"arrayValue"`
	List   *struct{ Values []kv }        `json:"kvlistValue"`
}

func (v otlpValue) value() any {
	switch {
	case v.String != nil:
		return *v.String
	case v.Bool != nil:
		return *v.Bool
	case v.Int != nil:
		return v.Int
	case v.Double != nil:
		return *v.Double
	case v.Bytes != nil:
		return *v.Bytes
	case v.List != nil:
		return attributes(v.List.Values)
	case v.Array != nil:
		a := make([]any, len(v.Array.Values))
		for i, el := range v.Array.Values {
			a[i] = el.value()
		}
		return a
	}
	return nil
}
func attributes(input []kv) object {
	v := object{}
	for _, p := range input {
		v[p.Key] = p.Value.value()
	}
	return v
}

type otlpSpan struct {
	Name, TraceId, SpanId, ParentSpanId, StartTimeUnixNano, EndTimeUnixNano string
	Kind                                                                    int
	Attributes                                                              []kv
	Events                                                                  []struct {
		Name, TimeUnixNano string
		Attributes         []kv
	}
	Links []struct {
		TraceId, SpanId string
		Attributes      []kv
	}
	Status struct {
		Code    int
		Message string
	}
}
type traceBatch struct {
	ResourceSpans []struct {
		Resource   struct{ Attributes []kv }
		ScopeSpans []struct {
			Scope struct {
				Name, Version string
				Attributes    []kv
			}
			Spans []otlpSpan
		}
	}
}

func (t otlpSpan) record(resource, scope object) object {
	kinds := [...]string{"internal", "internal", "server", "client", "producer", "consumer"}
	kind := "internal"
	if t.Kind >= 0 && t.Kind < len(kinds) {
		kind = kinds[t.Kind]
	}
	begin, _ := strconv.ParseInt(t.StartTimeUnixNano, 10, 64)
	end, _ := strconv.ParseInt(t.EndTimeUnixNano, 10, 64)
	events := make([]object, 0, len(t.Events))
	for _, ev := range t.Events {
		events = append(events, object{"name": ev.Name, "timeUnixNano": ev.TimeUnixNano, "attributes": attributes(ev.Attributes)})
	}
	links := make([]object, 0, len(t.Links))
	for _, ln := range t.Links {
		links = append(links, object{"traceId": ln.TraceId, "spanId": ln.SpanId, "attributes": attributes(ln.Attributes)})
	}
	status := object{"code": strconv.Itoa(t.Status.Code)}
	if t.Status.Message != "" {
		status["message"] = t.Status.Message
	}
	v := object{"type": "otlp-span", "name": t.Name, "traceId": t.TraceId, "spanId": t.SpanId, "sampled": true, "kind": kind, "startTimeUnixNano": t.StartTimeUnixNano, "endTimeUnixNano": t.EndTimeUnixNano, "durationMs": float64(end-begin) / 1e6, "attributes": attributes(t.Attributes), "resourceAttributes": resource, "scope": scope, "events": events, "links": links, "status": status}
	if t.ParentSpanId != "" {
		v["parentSpanId"] = t.ParentSpanId
	}
	return v
}
func (s *Server) traces(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.require(w, r, "orchestration:operate"); !ok {
		return
	}
	var batch traceBatch
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
	if e := dec.Decode(&batch); e != nil {
		http.Error(w, "invalid OTLP payload", 400)
		return
	}
	if dec.Decode(&struct{}{}) != io.EOF {
		http.Error(w, "invalid OTLP payload", 400)
		return
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for _, res := range batch.ResourceSpans {
		attrs := attributes(res.Resource.Attributes)
		for _, ss := range res.ScopeSpans {
			scope := object{"attributes": attributes(ss.Scope.Attributes)}
			if ss.Scope.Name != "" {
				scope["name"] = ss.Scope.Name
			}
			if ss.Scope.Version != "" {
				scope["version"] = ss.Scope.Version
			}
			for _, span := range ss.Spans {
				if err := enc.Encode(span.record(attrs, scope)); err != nil {
					http.Error(w, "invalid OTLP span", 400)
					return
				}
			}
		}
	}
	if e := s.trace.append(secretParams.ReplaceAll(buf.Bytes(), []byte("${1}${2}=<redacted>"))); e != nil {
		http.Error(w, "trace write failed", 500)
		return
	}
	w.WriteHeader(204)
}

func (l *traceLog) rpc(method string, start time.Time, failed bool) {
	aggregate := "server"
	switch method {
	case "projects.mutate", "orchestration.launchThread", "orchestration.getArchivedShellSnapshot":
		aggregate = "orchestration"
	case "orchestration.dispatchCommand", "orchestration.getThreadProjection":
		aggregate = "orchestrationV2"
	}
	l.span("ws.rpc."+method, start, failed, true, object{"rpc.transport": "websocket", "rpc.system": "effect-rpc", "rpc.method": method, "rpc.aggregate": aggregate})
}

func (l *traceLog) span(name string, start time.Time, failed, enabled bool, attributes object) string {
	end := time.Now()
	var traceID [16]byte
	var spanID [8]byte
	rand.Read(traceID[:])
	rand.Read(spanID[:])
	id := hex.EncodeToString(traceID[:])
	if !enabled {
		return id
	}
	result := "Success"
	if failed {
		result = "Failure"
	}
	rec := object{"type": "effect-span", "name": name, "traceId": id, "spanId": hex.EncodeToString(spanID[:]), "sampled": true, "kind": "internal", "startTimeUnixNano": strconv.FormatInt(start.UnixNano(), 10), "endTimeUnixNano": strconv.FormatInt(end.UnixNano(), 10), "durationMs": float64(end.Sub(start)) / float64(time.Millisecond), "attributes": attributes, "events": []any{}, "links": []any{}, "exit": object{"_tag": result}}
	data, err := json.Marshal(rec)
	if err == nil {
		err = l.append(append(data, '\n'))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "local trace:", err)
	}
	return id
}
