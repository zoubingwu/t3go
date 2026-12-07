package server

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/chromedp/cdproto/page"
	"github.com/coder/websocket"
)

type mediaSession struct{ stop context.CancelFunc }

// Subscribe to invalidation before checking the session row, so revocation cannot
// slip between authorization and opening a long-lived stream.
func (s *Server) mediaContext(r *http.Request, id string) (context.Context, func(), bool) {
	ctx, cancel := context.WithCancel(r.Context())
	m := &mediaSession{cancel}
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		cancel()
		return nil, nil, false
	}
	s.jobs.Add(1)
	if s.mediaConnections == nil {
		s.mediaConnections = map[string]map[*mediaSession]bool{}
	}
	if s.mediaConnections[id] == nil {
		s.mediaConnections[id] = map[*mediaSession]bool{}
	}
	s.mediaConnections[id][m] = true
	s.mu.Unlock()
	stop := context.AfterFunc(s.ctx, cancel)
	unregister := func() {
		stop()
		cancel()
		s.mu.Lock()
		delete(s.mediaConnections[id], m)
		if len(s.mediaConnections[id]) == 0 {
			delete(s.mediaConnections, id)
		}
		s.mu.Unlock()
		s.jobs.Done()
	}
	var expires string
	if s.db.QueryRowContext(ctx, "SELECT expires_at FROM auth_sessions WHERE session_id=? AND revoked_at IS NULL", id).Scan(&expires) != nil {
		unregister()
		return nil, nil, false
	}
	when, err := time.Parse(time.RFC3339Nano, expires)
	if err != nil || !when.After(time.Now()) {
		unregister()
		return nil, nil, false
	}
	timer := time.AfterFunc(time.Until(when), cancel)
	return ctx, func() { timer.Stop(); unregister() }, true
}

func (s *Server) previewStream(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/preview-stream/ws" || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "Not Found", 404)
		return
	}
	session, ok := s.authenticateFor(r, "media")
	if !ok {
		reason := "invalid_credential"
		if !r.URL.Query().Has("wsTicket") && r.Header.Get("Cookie") == "" && r.Header.Get("Authorization") == "" {
			reason = "missing_credential"
		}
		s.authErr(w, reason)
		return
	}
	if !s.requireScope(w, session, "orchestration:read") {
		return
	}
	q := r.URL.Query()
	thread, id := q.Get("threadId"), q.Get("tabId")
	if thread == "" || id == "" {
		http.Error(w, "Not Found", 404)
		return
	}
	ctx, release, ok := s.mediaContext(r, session.ID)
	if !ok {
		s.authErr(w, "invalid_credential")
		return
	}
	defer release()
	p := s.pageForViewer(thread, id)
	if p != nil {
		select {
		case <-ctx.Done():
			return
		case <-p.ready:
		case <-p.ctx.Done():
		}
		select {
		case <-p.ready:
			if p.err != nil && s.ctx.Err() == nil {
				http.Error(w, "Service Unavailable", 503)
				return
			}
		default:
		}
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer ws.CloseNow()
	if p == nil || p.ctx.Err() != nil {
		_ = ws.Close(4404, "tab closed")
		return
	}
	ws.SetReadLimit(1 << 20)
	canOperate := slices.Contains(session.Scopes, "preview:operate") && q.Get("interactive") != "false"
	dimension := func(key string, fallback, limit int) int {
		n, e := strconv.ParseFloat(q.Get(key), 64)
		if e != nil || math.IsNaN(n) || math.IsInf(n, 0) || n <= 0 {
			return fallback
		}
		return max(1, int(math.Round(min(n, float64(limit)))))
	}
	v := p.addViewer(canOperate, previewCapture{dimension("maxWidth", 1280, 7680), dimension("maxHeight", 800, 4320), dimension("quality", 70, 100)})
	defer p.removeViewer(v)
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); defer cancel(); v.read(ctx, ws) }()
	defer func() { cancel(); ws.CloseNow(); <-done }()
	v.write(ctx, ws)
}

type chromeViewer struct {
	capture previewCapture
	page    *chromePage
	operate bool
	wake    chan struct{}
	acks    chan struct{}
}

func (v *chromeViewer) signal() {
	select {
	case v.wake <- struct{}{}:
	default:
	}
}
func (p *chromePage) setControllerLocked(v *chromeViewer) {
	if p.controller == v {
		return
	}
	if p.cancelAgent != nil {
		p.cancelAgent()
	}
	p.controller = v
	p.generation++
	for viewer := range p.viewers {
		viewer.signal()
	}
}
func (p *chromePage) addViewer(operate bool, capture previewCapture) *chromeViewer {
	v := &chromeViewer{page: p, capture: capture, operate: operate, wake: make(chan struct{}, 1), acks: make(chan struct{}, 1)}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.viewers[v] = true
	p.notifyCapture()
	if p.controller == nil && p.owner == "" && operate {
		p.setControllerLocked(v)
	}
	v.signal()
	return v
}
func (p *chromePage) removeViewer(v *chromeViewer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.viewers, v)
	p.notifyCapture()
	if p.controller == v {
		p.setControllerLocked(nil)
	}
}

func (v *chromeViewer) read(ctx context.Context, ws *websocket.Conn) {
	p := v.page
	for {
		_, data, err := ws.Read(ctx)
		if err != nil {
			return
		}
		var msg object
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		if msg["type"] == "ack" {
			select {
			case v.acks <- struct{}{}:
			default:
			}
			continue
		}
		if !v.operate {
			continue
		}
		p.mu.Lock()
		switch msg["type"] {
		case "takeControl":
			p.setControllerLocked(v)
		case "releaseControl":
			if p.controller == v {
				p.setControllerLocked(nil)
			}
		}
		owned, generation := p.controller == v, p.generation
		p.mu.Unlock()
		if owned {
			select {
			case p.commands <- chromeViewerInput{v, generation, msg}:
			case <-p.ctx.Done():
				return
			case <-ctx.Done():
				return
			}
		}
	}
}

func (v *chromeViewer) write(ctx context.Context, ws *websocket.Conn) {
	p := v.page
	lastGen, w, h := -1, 0, 0
	var lastDialog *page.EventJavascriptDialogOpening
	var lastFrame uint64
	waiting := false
	write := func(t websocket.MessageType, b []byte) bool {
		deadline, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		return ws.Write(deadline, t, b) == nil
	}
	send := func(m object) bool { b, _ := json.Marshal(m); return write(websocket.MessageText, b) }
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.ctx.Done():
			_ = ws.Close(4404, "tab closed")
			return
		case <-v.wake:
		case <-v.acks:
			waiting = false
		}
		p.mu.Lock()
		controller := "unclaimed"
		if p.owner != "" {
			controller = "agent"
		}
		if p.controller == v {
			controller = "you"
		} else if p.controller != nil {
			controller = "another-viewer"
		}
		gen, width, height, seq, frame := p.generation, p.width, p.height, p.frameSeq, p.frame
		dialog := p.dialog
		p.mu.Unlock()
		if lastGen != gen || lastDialog != dialog {
			if !send(object{"type": "control", "controller": controller, "generation": gen, "canOperate": v.operate, "dialog": previewDialogState(dialog)}) {
				return
			}
			lastGen, lastDialog = gen, dialog
		}
		if w != width || h != height {
			if !send(object{"type": "viewport", "width": width, "height": height}) {
				return
			}
			w, h = width, height
		}
		if !waiting && seq != lastFrame && len(frame) > 0 {
			if !write(websocket.MessageBinary, frame) {
				return
			}
			waiting = true
			lastFrame = seq
		}
	}
}
