package server

import (
	"strings"
	"sync"
)

type commandKey struct{ thread, item string }

type commandTail struct {
	mu       sync.Mutex
	screen   commandScreen
	cached   *commandTailView
	source   strings.Builder
	end      int64
	used     uint64
	finished bool
}

// Under Server.mu. Sequence offsets let slow readers recover without per-reader output buffers.
type commandTails struct {
	values map[commandKey]*commandTail
	clock  uint64
}

func (h *commandTails) trim(finished bool, limit int) {
	count := 0
	var oldest *commandTail
	var key commandKey
	for k, v := range h.values {
		if v.finished != finished {
			continue
		}
		count++
		if oldest == nil || v.used < oldest.used {
			oldest = v
			key = k
		}
	}
	if count > limit {
		delete(h.values, key)
	}
}

func (s *Server) appendCommandOutput(thread, id, chunk string) {
	if chunk == "" {
		return
	}
	key := commandKey{thread, id}
	s.mu.Lock()
	h := &s.commandTails
	if h.values == nil {
		h.values = make(map[commandKey]*commandTail)
	}
	v := h.values[key]
	if v == nil || v.finished {
		v = &commandTail{screen: commandScreen{lines: []commandRow{{}}}}
		h.values[key] = v
	}
	h.clock++
	v.used = h.clock
	h.trim(false, 64)
	s.mu.Unlock()
	v.mu.Lock()
	v.end += int64(len(chunk))
	v.screen.feed(chunk)
	v.source.WriteString(chunk)
	if v.source.Len() > 128<<10 {
		// A reader over 16K UTF-16 units behind gets a replacement, so it needs no older bytes.
		raw := v.source.String()
		start := len(raw) - (64 << 10)
		for start < len(raw) && raw[start]&0xc0 == 0x80 {
			start++
		}
		v.source.Reset()
		v.source.WriteString(raw[start:])
	}
	v.cached = nil
	v.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	for sub := range s.subs {
		if sub.commandKey == key {
			select {
			case sub.wake <- struct{}{}:
			default:
			}
		}
	}
}

func (s *Server) finishCommandOutput(thread, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := &s.commandTails
	if v := h.values[commandKey{thread, id}]; v != nil {
		h.clock++
		v.used = h.clock
		v.finished = true
		h.trim(true, 16)
	}
}

type commandTailView struct {
	source, text, resume string
	end                  int64
	cut                  bool
}

func (s *Server) commandTailView(key commandKey) commandTailView {
	s.mu.Lock()
	v := s.commandTails.values[key]
	s.mu.Unlock()
	if v == nil {
		return commandTailView{}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.cached == nil {
		text, resume, cut := v.screen.display()
		v.cached = &commandTailView{source: v.source.String(), end: v.end, text: text, resume: resume, cut: cut}
	}
	return *v.cached
}
