package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

func commandOutputText(item object) string {
	output := rawString(item, "output")
	start := rawString(item, "startedAt")
	if start == "" {
		start = rawString(item, "updatedAt")
	}
	if asObject(item["nativeItemRef"])["driver"] != "claudeAgent" || start >= "2026-10-08T00:00:00" || !strings.HasPrefix(strings.TrimLeft(output, jsWhitespace), `{"stdout"`) {
		return output
	}
	var envelope struct {
		Stdout, Stderr *string
		Interrupted    *bool
	}
	if json.Unmarshal([]byte(output), &envelope) != nil || envelope.Stdout == nil || envelope.Stderr == nil || envelope.Interrupted == nil {
		return output
	}
	a, b := *envelope.Stdout, *envelope.Stderr
	if strings.Trim(a, jsWhitespace) == "" {
		a = ""
	}
	if strings.Trim(b, jsWhitespace) == "" {
		return a
	}
	if a != "" && !strings.HasSuffix(a, "\n") {
		a += "\n"
	}
	return a + b
}

func commandOutputTail(text string, limit int, fullLine bool) (string, bool) {
	if len(text) <= limit {
		return text, false
	}
	// Scan from the end. A very large persisted output only costs one bounded tail to decode.
	start := len(text)
	remaining := limit
	for start > 0 && remaining > 0 {
		ch, n := utf8.DecodeLastRuneInString(text[:start])
		if size := utf16.RuneLen(ch); size > remaining {
			break
		} else {
			remaining -= size
		}
		start -= n
	}
	if start == 0 {
		return text, false
	}
	tail := text[start:]
	if newline := strings.IndexByte(tail, '\n'); newline >= 0 {
		if fullLine && newline+1 < len(tail) || !fullLine && jsLength(tail[:newline]) < limit/4 {
			return tail[newline+1:], true
		}
	}
	if fullLine {
		return tail, true
	}
	line := strings.LastIndexByte(text[:start], '\n') + 1
	before := text[line:start]
	if i := strings.LastIndex(before, "\x1b["); i >= 0 {
		pos := line + i
		if length := strings.IndexByte(text[pos:], 'm'); length >= 0 {
			end := pos + length + 1
			pen := text[pos:end]
			if end > start {
				return pen + text[end:], true
			}
			if pen != "\x1b[0m" {
				return pen + tail, true
			}
		}
	}
	return tail, true
}

func normalizedCommandFrame(item object, running bool) object {
	source := rawString(item, "output")
	if !running {
		source = commandOutputText(item)
	}
	source, cut := commandOutputTail(source, 4*commandScreenLimit, true)
	screen := commandScreen{lines: []commandRow{{}}}
	screen.feed(source)
	text, truncated := commandOutputTail(screen.output(false), commandScreenLimit, false)
	return object{"kind": "replace", "text": text, "truncated": cut || screen.cut || truncated, "running": running}
}

func commandReadError(thread, message string) error {
	return &rpcFailure{object{"_tag": "OrchestrationV2CommandOutputError", "threadId": thread, "message": message}}
}

// Subscribe before the initial read so a concurrent settlement wakes this reader.
func (s *Server) commandOutputFrames(ctx context.Context, thread, id string, send func(object) bool, keepAlive func() bool, recheck func() bool) error {
	key := commandKey{thread, id}
	sub := &streamSubscription{commandKey: key, topic: "thread/" + thread, wake: make(chan struct{}, 1)}
	s.mu.Lock()
	s.subs[sub] = struct{}{}
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.subs, sub); s.mu.Unlock() }()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	auth := time.NewTicker(30 * time.Second)
	defer auth.Stop()
	var previous any
	first := true
	var cursor int64
	var nextFrame time.Time
	for {
		item, err := s.storedTurnItem(thread, id)
		if err != nil {
			return commandReadError(thread, "Failed to read command output.")
		}
		if item["type"] != "command_execution" {
			return commandReadError(thread, "No such command.")
		}
		running := item["status"] == "running" || item["status"] == "waiting" || item["status"] == "pending"
		tail := s.commandTailView(key)
		if first || previous != item["output"] || !running || cursor != tail.end {
			if delay := time.Until(nextFrame); delay > 0 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-s.ctx.Done():
					return s.ctx.Err()
				case <-time.After(delay):
				}
				nextFrame = time.Time{}
				continue
			}
			var frame object
			interval := 100 * time.Millisecond
			if tail.end > 0 && (running || item["output"] == nil) {
				text := tail.text
				if running {
					text = tail.resume
				}
				frame = object{"kind": "replace", "text": text, "truncated": tail.cut, "running": running}
				start := cursor - tail.end + int64(len(tail.source))
				if running && !first && previous == item["output"] && cursor < tail.end {
					if start >= 0 && jsLength(tail.source[start:]) <= 16<<10 {
						frame["kind"] = "append"
						frame["text"] = tail.source[start:]
					} else {
						interval = 500 * time.Millisecond
					}
				}
			}
			if frame == nil {
				frame = normalizedCommandFrame(item, running)
			}
			nextFrame = time.Now().Add(interval)
			cursor = tail.end
			if !send(frame) || !running {
				return nil
			}
			first = false
			previous = item["output"]
		}
	wait:
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-s.ctx.Done():
				return s.ctx.Err()
			case <-auth.C:
				if recheck != nil && !recheck() {
					return nil
				}
			case <-ping.C:
				if keepAlive != nil && !keepAlive() {
					return nil
				}
			case <-sub.wake:
				break wait
			}
		}
	}
}

func (c *socket) streamCommandOutput(ctx context.Context, f rpcFrame, acks <-chan struct{}) {
	if !c.allowed(f.ID, "orchestration:read") {
		return
	}
	var window chunkWindow
	err := c.commandOutputFrames(ctx, rawString(f.Payload, "threadId"), rawString(f.Payload, "itemId"), func(frame object) bool {
		return window.acquire(ctx, acks) && c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": []object{frame}}) == nil
	}, nil, nil)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		c.failError(f.ID, err)
		return
	}
	c.writeExit(f.ID, object{"_tag": "Success", "value": nil})
}

func (s *Server) guestCommandOutput(w http.ResponseWriter, r *http.Request, claims guestClaims, id string) {
	item, err := s.guestThreadItem(claims.Thread, id)
	if err != nil || item["type"] != "command_execution" {
		guestError(w, "unavailable")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	if r.Method == "HEAD" {
		return
	}
	flush := http.NewResponseController(w).Flush
	if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil || flush() != nil {
		return
	}
	s.commandOutputFrames(r.Context(), rawString(item, "threadId"), id, func(frame object) bool {
		_, err := fmt.Fprintf(w, "data: %s\n\n", jsJSON(frame))
		return err == nil && flush() == nil
	}, func() bool { _, err := fmt.Fprint(w, ": ping\n\n"); return err == nil && flush() == nil }, func() bool {
		_, reason := s.authorizeGuest(r.Context(), s.guestSessionToken(r), false)
		return reason == ""
	})
}
