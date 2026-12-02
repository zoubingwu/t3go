package server

import (
	"context"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"
	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
)

// A subscriber holds its own cursor. Closing ready publishes an immutable event
// and its successor together; the last subscriber to advance releases the event.
type previewCursor struct {
	ready chan struct{}
	event object
	next  *previewCursor
}

type previewSessions struct {
	current            map[string]string
	pages              map[string]*chromePage
	mu                 sync.Mutex
	epoch              string
	sequence, revision int64
	tabs               []object
	tail               *previewCursor
}

func (m *previewSessions) cursorLocked() *previewCursor {
	if m.tail == nil {
		m.tail = &previewCursor{ready: make(chan struct{})}
	}
	return m.tail
}

func (m *previewSessions) publish(tab object, kind, at string, details object) {
	m.revision++
	ev := object{"type": kind, "createdAt": at, "threadId": tab["threadId"], "tabId": tab["tabId"], "revision": m.revision, "serverEpoch": m.epoch}
	maps.Copy(ev, details)
	cursor := m.cursorLocked()
	m.tail = &previewCursor{ready: make(chan struct{})}
	cursor.event, cursor.next = ev, m.tail
	close(cursor.ready)
}

func (c *socket) streamPreviewEvents(ctx context.Context, f rpcFrame, acks <-chan struct{}) {
	if !c.allowed(f.ID, "orchestration:read") {
		return
	}
	m := &c.previews
	m.mu.Lock()
	cursor := m.cursorLocked()
	m.mu.Unlock()
	for {
		select {
		case <-ctx.Done():
			return
		case <-cursor.ready:
		}
		if c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": []object{cursor.event}}) != nil {
			return
		}
		cursor = cursor.next
		select {
		case <-ctx.Done():
			return
		case <-acks:
		}
	}
}

var previewScheme = regexp.MustCompile("(?i)^[a-z][a-z0-9+.-]*:")
var previewLoopback = regexp.MustCompile("(?i)^(?:localhost|127[.]0[.]0[.]1|0[.]0[.]0[.]0|\\[::1?\\])(?::|/|$)")

func normalizePreviewURL(input string) (string, error) {
	value := strings.Trim(input, jsWhitespace)
	protocol := strings.ToLower(previewScheme.FindString(value))
	invalid := func(reason, scheme string) (string, error) {
		length := jsLength(input)
		detail := reason
		if scheme != "" {
			detail += ": " + scheme
		}
		msg := "Invalid preview URL (" + detail + "; input length " + strconv.Itoa(length) + "). Use an http(s) URL or a schemeless host such as localhost:5173. With preview_open, omit url when creating a new tab to open a blank tab."
		fail := object{"_tag": "PreviewInvalidUrlError", "inputLength": length, "reason": reason, "cause": object{"name": "PreviewUrlNormalizationError", "message": msg}}
		if scheme != "" {
			fail["protocol"] = scheme
		}
		return "", &rpcFailure{fail}
	}
	switch protocol {
	case "about:", "blob:", "chrome:", "data:", "file:", "ftp:", "javascript:", "mailto:", "sms:", "ssh:", "tel:", "view-source:", "ws:", "wss:":
		return invalid("unsupported-protocol", protocol)
	}
	if value == "" {
		return invalid("empty", "")
	}
	explicit := protocol != "" && strings.HasPrefix(value[len(protocol):], "//")
	candidate := value
	if !explicit {
		protocol = "https:"
		if previewLoopback.MatchString(value) {
			protocol = "http:"
		}
		candidate = protocol + "//" + value
	}
	u, err := weburl.Parse(candidate)
	if err != nil {
		return invalid("parse", protocol)
	}
	if u.Scheme() != "https" && u.Scheme() != "http" {
		return invalid("unsupported-protocol", protocol)
	}
	if !explicit && u.Scheme() == "https" {
		host := strings.TrimSuffix(strings.Trim(u.Hostname(), "[]"), ".")
		ip, _ := netip.ParseAddr(host)
		if host == "localhost" || ip.IsLoopback() {
			u, err = weburl.Parse("http://" + value)
			if err != nil {
				return invalid("parse", "http:")
			}
		}
	}
	return u.Href(false), nil
}

func copyPreviewFields(dst, src object, keys ...string) {
	for _, key := range keys {
		if v, ok := src[key]; ok && v != nil {
			dst[key] = v
		}
	}
}

func (s *Server) previewRequest(tag string, input object) (any, error) {
	m := &s.previews
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.epoch == "" {
		m.epoch = uuid.NewString()
	}
	thread, tabID := str(input, "threadId"), str(input, "tabId")
	at := now()
	switch tag {
	case "preview.open", "preview.openAgent":
		m.sequence++
		id := "tab_" + strconv.FormatInt(m.sequence, 36)
		if input["runtime"] == "server" {
			id += "_" + m.epoch
		}
		nav := object{"_tag": "Idle"}
		if raw := str(input, "url"); raw != "" {
			url, err := normalizePreviewURL(raw)
			if err != nil {
				return nil, err
			}
			nav = object{"_tag": "Loading", "url": url, "title": ""}
		}
		tab := object{"threadId": thread, "tabId": id, "navStatus": nav, "updatedAt": at, "canGoBack": false, "canGoForward": false, "viewport": object{"_tag": "fill"}}
		copyPreviewFields(tab, input, "viewport", "profileId", "runtime", "colorScheme", "zoomFactor", "reveal")
		if tag == "preview.openAgent" {
			tab["automationOwner"] = input["automationOwner"]
		}
		m.tabs = append(m.tabs, tab)
		m.publish(tab, "opened", at, object{"snapshot": tab})
		if tab["runtime"] == "server" {
			s.startChromePageLocked(tab)
		}
		return tab, nil
	case "preview.list":
		tabs := []object{}
		for _, tab := range m.tabs {
			if tab["threadId"] == thread {
				tabs = append(tabs, tab)
			}
		}
		slices.SortStableFunc(tabs, func(a, b object) int { return strings.Compare(str(a, "updatedAt"), str(b, "updatedAt")) })
		return object{"sessions": tabs, "serverEpoch": m.epoch, "revision": m.revision}, nil
	case "preview.close":
		m.tabs = slices.DeleteFunc(m.tabs, func(tab object) bool {
			if tab["threadId"] != thread || (tabID != "" && tab["tabId"] != tabID) {
				return false
			}
			if p := m.pages[str(tab, "tabId")]; p != nil {
				delete(m.pages, p.id)
				for key, v := range m.current {
					if v == p.id {
						delete(m.current, key)
					}
				}
				p.stop()
			}
			m.publish(tab, "closed", at, nil)
			return true
		})
		return nil, nil
	}
	for i, current := range m.tabs {
		if current["threadId"] != thread || current["tabId"] != tabID {
			continue
		}
		tab := maps.Clone(current)
		tab["updatedAt"] = at
		event := object{"snapshot": tab}
		kind := "resized"
		switch tag {
		case "preview.resize":
			tab["viewport"] = input["viewport"]
		case "preview.adjust":
			copyPreviewFields(tab, input, "colorScheme", "zoomFactor")
			request := object{}
			if input["hardReload"] == true {
				request["hardReload"] = true
			}
			copyPreviewFields(request, input, "clear")
			if len(request) > 0 {
				event["request"] = request
			}
		case "preview.reportStatus":
			if tab["runtime"] == "server" {
				return nil, &rpcFailure{object{"_tag": "PreviewControlRequiredError", "tabId": tabID}}
			}
			copyPreviewFields(tab, input, "canGoBack", "canGoForward", "navStatus")
			kind = "navigated"
			if nav := asObject(tab["navStatus"]); nav["_tag"] == "LoadFailed" {
				kind = "failed"
				event = object{}
				copyPreviewFields(event, nav, "url", "title", "description", "code", "download")
			}
		}
		m.tabs[i] = tab
		m.publish(tab, kind, at, event)
		if p := m.pages[tabID]; p != nil && kind == "resized" {
			p.changeSettings(tab, asObject(event["request"]))
		}
		if tag == "preview.reportStatus" {
			return nil, nil
		}
		return tab, nil
	}
	return nil, &rpcFailure{object{"_tag": "PreviewSessionLookupError", "threadId": thread, "tabId": tabID}}
}
