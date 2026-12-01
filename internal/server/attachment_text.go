package server

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"t3go/internal/document"
)

type documentWorkers struct {
	slots    chan struct{}
	once     sync.Once
	mu       sync.Mutex
	failures map[string]time.Time
	running  map[string]chan struct{}
	order    []string
}

func (w *documentWorkers) remember(path string, until time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.failures[path]; !ok {
		if len(w.order) == 1024 {
			delete(w.failures, w.order[0])
			w.order = w.order[1:]
		}
		w.order = append(w.order, path)
	}
	w.failures[path] = until
}

func (s *Server) extractAttachmentText(ctx context.Context, path string) {
	ext := strings.ToLower(filepath.Ext(path))
	if !document.Supported(ext) {
		return
	}
	if _, err := os.Stat(path + ".txt"); err == nil {
		return
	}
	w := &s.assets.uploads.documents
	w.once.Do(func() {
		w.slots = make(chan struct{}, 2)
		w.failures = make(map[string]time.Time)
		w.running = make(map[string]chan struct{})
	})
	for {
		w.mu.Lock()
		done := w.running[path]
		if done == nil {
			retry, found := w.failures[path]
			if found && (retry.IsZero() || time.Now().Before(retry)) {
				w.mu.Unlock()
				return
			}
			done = make(chan struct{})
			w.running[path] = done
			w.mu.Unlock()
			defer func() {
				w.mu.Lock()
				delete(w.running, path)
				close(done)
				w.mu.Unlock()
			}()
			break
		}
		w.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-done:
		}
		if _, err := os.Stat(path + ".txt"); err == nil {
			return
		}
	}
	s.runDocumentWorker(ctx, path, ext, w)
}

func (s *Server) runDocumentWorker(ctx context.Context, path, ext string, w *documentWorkers) {
	select {
	case w.slots <- struct{}{}:
	case <-ctx.Done():
		return
	}
	defer func() { <-w.slots }()
	if _, err := os.Stat(path + ".txt"); err == nil {
		return
	}
	// Pin the published file until the worker exits. An upload can be discarded and
	// replaced at the same path while the worker is reading its previous contents.
	f, err := s.openAttachmentFile(path)
	if err != nil {
		return
	}
	defer f.Close()
	source, err := f.Stat()
	if err != nil || source.Size() > document.MaxInput {
		return
	}
	binary, err := os.Executable()
	if err != nil {
		return
	}
	workerCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(workerCtx, binary, "__document-text", path, ext).Output()
	lock := s.assets.uploads.lockFor(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
	lock.Lock()
	defer lock.Unlock()
	current, statErr := os.Stat(path)
	if ctx.Err() != nil || statErr != nil || !os.SameFile(source, current) {
		return
	}
	if err != nil {
		retry := time.Now().Add(time.Second)
		var e *exec.ExitError
		if errors.As(err, &e) && e.ExitCode() == 2 {
			retry = time.Time{}
		}
		w.remember(path, retry)
		return
	}
	_ = writeAttachment(path+".txt", out)
}
