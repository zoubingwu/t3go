package server

import (
	"strings"
)

type commandKey struct{ thread, item string }

type commandTail struct {
	source   strings.Builder
	end      int64
	used     uint64
	cut      bool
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
	defer s.mu.Unlock()
	h := &s.commandTails
	if h.values == nil {
		h.values = make(map[commandKey]*commandTail)
	}
	v := h.values[key]
	if v == nil || v.finished {
		v = &commandTail{}
		h.values[key] = v
	}
	h.clock++
	v.used = h.clock
	v.end += int64(len(chunk))
	v.source.WriteString(chunk)
	if v.source.Len() > 512<<10 {
		source, cut := commandOutputTail(v.source.String(), 128<<10, false)
		v.source.Reset()
		v.source.WriteString(source)
		v.cut = v.cut || cut
	}
	h.trim(false, 64)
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
	source string
	end    int64
	cut    bool
}

func (s *Server) commandTailView(key commandKey) commandTailView {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v := s.commandTails.values[key]; v != nil {
		return commandTailView{v.source.String(), v.end, v.cut}
	}
	return commandTailView{}
}
