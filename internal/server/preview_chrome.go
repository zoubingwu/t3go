package server

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
	"github.com/google/uuid"
)

type previewChrome struct {
	mu       sync.Mutex
	profiles map[string]*chromeProfile
}
type chromeProfile struct {
	ctx  context.Context
	stop func()
	refs int
}

func (s *Server) openChromeProfile(profile, tab string) (context.Context, func(), error) {
	h := &s.chrome
	h.mu.Lock()
	defer h.mu.Unlock()
	key := profile
	if profile == "incognito" {
		key = "\x00" + tab
	}
	p := h.profiles[key]
	if p == nil {
		exe, err := previewExecutable(s.ctx, s.Base)
		if err != nil {
			return nil, nil, err
		}
		opts := append([]chromedp.ExecAllocatorOption{}, chromedp.DefaultExecAllocatorOptions[:]...)
		opts = append(opts, chromedp.ExecPath(exe), chromedp.Flag("no-sandbox", os.Getenv("T3CODE_SERVER_BROWSER_SANDBOX") == "0"), chromedp.Flag("force-device-scale-factor", "2"), chromedp.Flag("disable-gpu", true), chromedp.Flag("disable-breakpad", true), chromedp.Flag("disable-domain-reliability", true), chromedp.Flag("disable-component-update", true))
		if profile != "incognito" {
			folder := launchIDPart(profile)
			if folder == "." || folder == ".." {
				folder = strings.ReplaceAll(folder, ".", "%2E")
			}
			dir := filepath.Join(s.dir, "server-browser", "profiles", folder)
			if err = os.MkdirAll(dir, 0700); err != nil {
				return nil, nil, err
			}
			opts = append(opts, chromedp.UserDataDir(dir))
		}
		alloc, end := chromedp.NewExecAllocator(s.ctx, opts...)
		root, closeBrowser := chromedp.NewContext(alloc)
		if err = chromedp.Do(root); err != nil {
			closeBrowser()
			end()
			return nil, nil, err
		}
		p = &chromeProfile{ctx: root, stop: func() {
			deadline, cancel := context.WithTimeout(root, 5*time.Second)
			defer cancel()
			_ = chromedp.Cancel(deadline)
			closeBrowser()
			end()
		}}
		if h.profiles == nil {
			h.profiles = map[string]*chromeProfile{}
		}
		h.profiles[key] = p
	}
	p.refs++
	ctx, closeTab := chromedp.NewContext(p.ctx)
	return ctx, func() {
		closeTab()
		h.mu.Lock()
		defer h.mu.Unlock()
		p.refs--
		if p.refs == 0 {
			p.stop()
			delete(h.profiles, key)
		}
	}, nil
}

type chromePage struct {
	server                          *Server
	thread, id, owner               string
	browserCtx                      context.Context // Published with ready and cancelled when the tab closes.
	automation                      chan struct{}
	cancelAgent                     context.CancelFunc
	requests                        map[network.RequestID]object
	snapshotSeq, snapshotControl    int
	refPrefix                       string
	networkLog, consoleLog, actions []object
	ctx                             context.Context
	stop                            context.CancelFunc
	ready                           chan struct{}
	err                             error // Published by closing ready.
	mu                              sync.Mutex
	settingMu                       sync.Mutex
	viewers                         map[*chromeViewer]bool
	controller                      *chromeViewer
	dialog                          *page.EventJavascriptDialogOpening
	generation                      int
	width, height                   int
	fillWidth, fillHeight           int
	captureChanged                  chan struct{}
	frame                           []byte
	frameSeq                        uint64
	setting                         object
	commands                        chan chromeViewerInput
	changed                         chan struct{}
	hardReload                      bool
	clear                           string
}
type chromeViewerInput struct {
	from       *chromeViewer
	generation int
	data       object
}

func (s *Server) startChromePageLocked(tab object) {
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return
	}
	s.jobs.Add(1)
	s.mu.Unlock()
	ctx, stop := context.WithCancel(s.ctx)
	p := &chromePage{server: s, thread: str(tab, "threadId"), owner: str(tab, "automationOwner"), refPrefix: uuid.NewString()[:8], id: str(tab, "tabId"), ctx: ctx, stop: stop, ready: make(chan struct{}), automation: make(chan struct{}, 1), commands: make(chan chromeViewerInput, 32), changed: make(chan struct{}, 1), viewers: map[*chromeViewer]bool{}, setting: tab, width: 1280, height: 800, fillWidth: 1280, fillHeight: 800, captureChanged: make(chan struct{}, 1)}
	m := &s.previews
	if m.pages == nil {
		m.pages = map[string]*chromePage{}
	}
	m.pages[p.id] = p
	go func() { defer s.jobs.Done(); defer stop(); p.run(tab) }()
}

// A failed launch leaves the tab in the sidebar. A later viewer can retry once
// the browser download or the host's browser dependencies are available.
func (s *Server) pageForViewer(thread, id string) *chromePage {
	m := &s.previews
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.pages[id]
	if p == nil || p.thread != thread {
		return nil
	}
	if p.ctx.Err() == nil {
		return p
	}
	for _, tab := range m.tabs {
		if tab["tabId"] == id && tab["runtime"] == "server" {
			s.startChromePageLocked(tab)
			return m.pages[id]
		}
	}
	return nil
}

func (p *chromePage) update(fields object, kind string) {
	m := &p.server.previews
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pages[p.id] != p {
		return
	}
	for i, tab := range m.tabs {
		if tab["tabId"] != p.id {
			continue
		}
		if kind == "navigated" && fields["navStatus"] != nil && reflect.DeepEqual(tab["navStatus"], fields["navStatus"]) && tab["canGoBack"] == fields["canGoBack"] && tab["canGoForward"] == fields["canGoForward"] {
			return
		}
		next := maps.Clone(tab)
		maps.Copy(next, fields)
		at := now()
		next["updatedAt"] = at
		m.tabs[i] = next
		m.publish(next, kind, at, object{"snapshot": next})
		return
	}
}

func (p *chromePage) run(initial object) {
	p.update(object{"headless": true}, "resized")
	profile := str(initial, "profileId")
	if profile == "" && p.owner != "" {
		profile = "incognito"
	}
	ctx, release, err := p.server.openChromeProfile(cmp.Or(profile, "default"), p.id)
	if err != nil {
		p.err = err
		close(p.ready)
		return
	}
	defer release()
	tab, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(p.ctx, cancel)
	defer stop()
	defer cancel()
	frames := make(chan *page.EventScreencastFrame, 8)
	state := make(chan struct{}, 1)
	err = chromedp.Listen(tab, func(event any) {
		p.recordBrowserEvent(event)
		switch v := event.(type) {
		case *page.EventJavascriptDialogOpening:
			p.updateDialog(v)
		case *page.EventJavascriptDialogClosed:
			p.updateDialog(nil)
		case *page.EventScreencastFrame:
			// Chromium limits outstanding unacknowledged frames to two.
			select {
			case frames <- v:
			case <-tab.Done():
			}
		case *page.EventLoadEventFired, *page.EventNavigatedWithinDocument, *page.EventFrameNavigated:
			select {
			case state <- struct{}{}:
			default:
			}
		}
	})
	if err == nil {
		err = p.applySettings(tab)
	}
	target := chromedp.FromContext(tab).Target
	var capture previewCapture
	var retry <-chan time.Time
	startCapture := func(next previewCapture) {
		retry = nil
		if !p.startCapture(tab, capture, next) {
			retry = time.After(500 * time.Millisecond)
		}
		capture = next
	}
	if raw := str(asObject(initial["navStatus"]), "url"); err == nil && raw != "" {
		if p.owner != "" {
			err = chromedp.Do(tab, chromedp.Navigate(raw))
		} else {
			err = target.Call(tab, "Page.navigate", object{"url": raw}, nil)
		}
	}
	p.browserCtx = tab
	p.err = err
	close(p.ready)
	if err != nil {
		return
	}
	for {
		select {
		case <-tab.Done():
			return
		case <-p.ctx.Done():
			return
		case <-p.captureChanged:
			next := p.captureOptions()
			if next != capture {
				startCapture(next)
			}
		case <-p.changed:
			_ = p.applySettings(tab)
		case <-retry:
			startCapture(p.captureOptions())
		case ev := <-frames:
			p.setFrame(ev.Data)
			_ = target.Call(tab, "Page.screencastFrameAck", object{"sessionId": ev.SessionID}, nil)
		case <-state:
			p.refreshNavigation(tab)
			if retry != nil {
				startCapture(p.captureOptions())
			}
		case cmd := <-p.commands:
			p.handleInput(tab, cmd)
		}
	}
}

func (p *chromePage) refreshNavigation(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	h, err := chromedp.Run(ctx, chromedp.NavigationEntries())
	if err != nil || h.CurrentIndex < 0 || h.CurrentIndex >= int64(len(h.Entries)) {
		return
	}
	entry := h.Entries[h.CurrentIndex]
	if entry.URL == "about:blank" {
		return
	}
	title, err := chromedp.Run(ctx, chromedp.Title())
	if err != nil {
		return
	}
	// The fresh target's initial about:blank entry is not a user navigation.
	back := h.CurrentIndex > 0 && (p.owner != "" || h.CurrentIndex > 1 || h.Entries[0].URL != "about:blank")
	p.update(object{"navStatus": object{"_tag": "Success", "url": entry.URL, "title": utf16Prefix(title, 512)}, "canGoBack": back, "canGoForward": h.CurrentIndex+1 < int64(len(h.Entries))}, "navigated")
}

func (p *chromePage) setFrame(b []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.frame = b
	p.frameSeq++
	for v := range p.viewers {
		v.signal()
	}
}

func (p *chromePage) changeSettings(tab, request object) {
	p.mu.Lock()
	p.setting = tab
	p.hardReload = p.hardReload || request["hardReload"] == true
	if clear := str(request, "clear"); clear != "" {
		p.clear = clear
	}
	p.mu.Unlock()
	select {
	case p.changed <- struct{}{}:
	default:
	}
}

func (p *chromePage) applySettings(ctx context.Context) error {
	p.settingMu.Lock()
	defer p.settingMu.Unlock()
	p.mu.Lock()
	tab := p.setting
	width, height := p.fillWidth, p.fillHeight
	reload, clear := p.hardReload, p.clear
	p.hardReload, p.clear = false, ""
	p.mu.Unlock()
	if dims := asObject(tab["viewport"]); dims["_tag"] != "fill" {
		width, height = int(queueNumber(dims, "width")), int(queueNumber(dims, "height"))
	}
	if width <= 0 || height <= 0 {
		return errors.New("invalid viewport")
	}
	t := chromedp.FromContext(ctx).Target
	zoom := cmp.Or(queueNumber(tab, "zoomFactor"), 1)
	width = max(1, int(math.Round(float64(width)/zoom)))
	height = max(1, int(math.Round(float64(height)/zoom)))
	if err := t.Call(ctx, "Emulation.setDeviceMetricsOverride", object{"width": width, "height": height, "deviceScaleFactor": 2 * zoom, "mobile": false}, nil); err != nil {
		return err
	}
	p.mu.Lock()
	p.width, p.height = width, height
	for v := range p.viewers {
		v.signal()
	}
	p.mu.Unlock()
	var features = []object{}
	if color := str(tab, "colorScheme"); color == "light" || color == "dark" {
		features = append(features, object{"name": "prefers-color-scheme", "value": color})
	}
	if err := t.Call(ctx, "Emulation.setEmulatedMedia", object{"features": features}, nil); err != nil {
		return err
	}

	switch clear {
	case "cookies":
		_ = t.Call(ctx, "Network.clearBrowserCookies", nil, nil)
	case "cache":
		_ = t.Call(ctx, "Network.clearBrowserCache", nil, nil)
	}
	if reload {
		return t.Call(ctx, "Page.reload", object{"ignoreCache": true}, nil)
	}
	return nil
}

type previewCapture struct{ width, height, quality int }

func (p *chromePage) captureOptions() previewCapture {
	p.mu.Lock()
	defer p.mu.Unlock()
	var size previewCapture
	for v := range p.viewers {
		size.width = max(size.width, v.capture.width)
		size.height = max(size.height, v.capture.height)
		size.quality = max(size.quality, v.capture.quality)
	}
	return size
}
func (p *chromePage) notifyCapture() {
	select {
	case p.captureChanged <- struct{}{}:
	default:
	}
}
func (p *chromePage) startCapture(tab context.Context, previous, next previewCapture) bool {
	ctx, cancel := context.WithTimeout(tab, 4*time.Second)
	defer cancel()
	t := chromedp.FromContext(ctx).Target
	if previous.width > 0 {
		_ = t.Call(ctx, "Page.stopScreencast", nil, nil)
	}
	if next.width == 0 {
		p.mu.Lock()
		p.frame = nil
		p.mu.Unlock()
		return true
	}
	_ = t.Call(ctx, "Page.bringToFront", nil, nil)
	startErr := t.Call(ctx, "Page.startScreencast", object{"format": "jpeg", "quality": next.quality, "maxWidth": next.width, "maxHeight": next.height}, nil)
	var still page.CaptureScreenshotResult
	err := t.Call(ctx, "Page.captureScreenshot", object{"format": "jpeg", "quality": next.quality}, &still)
	if err == nil && len(still.Data) > 0 {
		p.setFrame(still.Data)
	}
	// The initial navigation can replace the renderer between attaching and
	// starting the screencast. Reattach the capture once the target commits.
	return startErr == nil && err == nil
}
