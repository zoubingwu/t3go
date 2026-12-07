package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type storageMonitor struct {
	mu         sync.Mutex
	latest     *storagePublication
	failure    *string
	command    string
	canRestart bool
	cancel     context.CancelFunc
}

func doctorCommand(base string) string {
	prefix := "t3go"
	exe, _ := os.Executable()
	launcher := strings.TrimSpace(os.Getenv("T3CODE_CLI_PATH"))
	same := func(a, b string) bool {
		left, e := os.Stat(a)
		right, f := os.Stat(b)
		return e == nil && f == nil && os.SameFile(left, right)
	}
	if path, e := exec.LookPath(prefix); e == nil && (same(path, launcher) || launcher == "" && same(path, exe)) {
		for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
			if runtime.GOOS != "windows" && !filepath.IsAbs(dir) {
				prefix = shellWord(absDir(path))
				break
			}
		}
	} else {
		if _, e := os.Stat(launcher); e != nil {
			launcher = exe
		}
		prefix = shellWord(launcher)
		if runtime.GOOS == "windows" {
			prefix = "& " + prefix
		}
	}
	return prefix + " doctor " + shellWord("--base-dir") + " " + shellWord(base)
}

func (s *Server) startStorage(cancel context.CancelFunc, supervised bool) {
	m := &s.storage
	m.latest = &storagePublication{changed: make(chan struct{})}
	m.command = doctorCommand(s.Base)
	m.canRestart = supervised
	m.cancel = cancel
	if b, e := os.ReadFile(filepath.Join(s.dir, "reclaim-failed")); e == nil {
		v := string(b)
		m.failure = &v
	}
	m.mu.Lock()
	s.publishStorageLocked()
	m.mu.Unlock()
	s.jobs.Go(s.scheduledCompaction)
	s.sweepRequestSecrets()
	s.jobs.Go(func() {
		for waitStorage(s.ctx, time.Minute) {
			s.sweepRequestSecrets()
			if err := s.incrementalReclaim(); err != nil && s.ctx.Err() == nil {
				fmt.Fprintln(os.Stderr, "Database space reclamation failed:", err)
			}
			m.mu.Lock()
			s.publishStorageLocked()
			m.mu.Unlock()
		}
	})
}

func (s *Server) scheduledCompaction() {
	const interval = 6 * time.Hour
	stamp := filepath.Join(s.dir, "compacted-at-v2")
	delay := time.Minute
	if raw, err := os.ReadFile(stamp); err == nil {
		if last, e := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64); e == nil && !math.IsNaN(last) && !math.IsInf(last, 0) {
			ms := min(float64(interval.Milliseconds()), max(float64(time.Minute.Milliseconds()), last+float64(interval.Milliseconds())-float64(time.Now().UnixMilli())))
			delay = time.Duration(ms) * time.Millisecond
		}
	}
	for waitStorage(s.ctx, delay) {
		err := withMaintenanceDB(s.ctx, filepath.Join(s.dir, "statev2.sqlite"), "rw", func(conn *sql.Conn) error {
			if _, e := conn.ExecContext(s.ctx, "PRAGMA busy_timeout=5000"); e != nil {
				return e
			}
			started := time.Now()
			pace := func() {
				if work := time.Since(started); work >= 25*time.Millisecond {
					waitStorage(s.ctx, 9*work)
					started = time.Now()
				}
			}
			_, e := pruneProjectionEvents(s.ctx, projectionMaintenance{conn, pace}, time.Now())
			return e
		})
		if err == nil {
			_ = os.WriteFile(stamp, []byte(strconv.FormatInt(time.Now().UnixMilli(), 10)), 0666)
		} else if s.ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "Orchestration history compaction failed:", err)
		}
		s.storage.mu.Lock()
		s.publishStorageLocked()
		s.storage.mu.Unlock()
		delay = interval
	}
}

func waitStorage(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// Each subscriber keeps its own position. Closing changed publishes next to all
// readers, and a slow reader retains only the publications it still has to send.
type storagePublication struct {
	value   object
	next    *storagePublication
	changed chan struct{}
}

func (c *socket) streamStorage(ctx context.Context, f rpcFrame, acks <-chan struct{}) {
	if !c.allowed(f.ID, "orchestration:read") {
		return
	}
	c.storage.mu.Lock()
	current := c.storage.latest
	c.storage.mu.Unlock()
	var window chunkWindow
	for window.acquire(ctx, acks) {
		if c.write(object{"_tag": "Chunk", "requestId": f.ID, "values": []object{current.value}}) != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-current.changed:
			current = current.next
		}
	}
}

func (s *Server) publishStorageLocked() {
	if s.dir != filepath.Join(s.Base, "userdata") {
		return
	}
	size, err := readStorage(s.ctx, s.db)
	if err != nil {
		if s.ctx.Err() == nil {
			fmt.Fprintln(os.Stderr, "Database storage inspection failed:", err)
		}
		return
	}
	m := &s.storage
	next := object{"databaseBytes": size.bytes, "reclaimableBytes": size.free, "incrementalVacuumEnabled": size.incremental, "compactCommand": m.command, "canReclaim": m.canRestart}
	if m.failure != nil {
		next["reclaimFailure"] = *m.failure
	}
	if reflect.DeepEqual(next, m.latest.value) {
		return
	}
	previous := m.latest
	m.latest = &storagePublication{value: next, changed: make(chan struct{})}
	previous.next = m.latest
	close(previous.changed)
}
func (s *Server) incrementalReclaim() (err error) {
	start := time.Now()
	pages := 0
	defer func() {
		s.trace.span("DatabaseStorage.reclaim", start, err != nil, s.traceRPC, object{"db.reclaimed_pages": pages})
	}()
	var mode int
	if err := s.db.QueryRowContext(s.ctx, "PRAGMA auto_vacuum").Scan(&mode); err != nil || mode != 2 {
		return err
	}
	for ; pages < 1024; pages++ {
		var free int64
		if err := s.db.QueryRowContext(s.ctx, "PRAGMA freelist_count").Scan(&free); err != nil || free == 0 {
			return err
		}
		if _, err := s.db.ExecContext(s.ctx, "PRAGMA incremental_vacuum(1)"); err != nil {
			return err
		}
		runtime.Gosched()
	}
	return nil
}
func reclaimError(reason string) error {
	return &rpcFailure{object{"_tag": "DatabaseReclaimError", "reason": reason}}
}
func (s *Server) requestReclaim(ctx context.Context) (err error) {
	start := time.Now()
	defer func() { s.trace.span("DatabaseStorage.requestReclaim", start, err != nil, s.traceRPC, object{}) }()
	m := &s.storage
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.canRestart || s.dir != filepath.Join(s.Base, "userdata") {
		return reclaimError("Stop T3 Code on this machine, then run: " + m.command)
	}
	failed := reclaimError("Could not prepare the repair. Try again.")
	var mode int
	if e := s.db.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&mode); e != nil {
		return failed
	}
	if mode != 0 {
		return reclaimError("This database already shrinks on its own. Nothing to reclaim.")
	}
	size, e := readStorage(ctx, s.db)
	if e != nil {
		return failed
	}
	need, avail, e := reclaimSpace(s.dir, size.bytes-size.free)
	if e != nil {
		return failed
	}
	if need > avail {
		return reclaimError(fmt.Sprintf("Reclaiming needs %.1f GiB of free disk space on this machine. %.1f GiB is free.", math.Round(float64(need)*10/(1<<30))/10, math.Round(float64(avail)*10/(1<<30))/10))
	}
	if e = removeReclaimFile(filepath.Join(s.dir, "reclaim-failed")); e != nil {
		return failed
	}
	m.failure = nil
	s.publishStorageLocked()
	if e = os.WriteFile(filepath.Join(s.dir, "reclaim-requested"), []byte(strconv.FormatInt(time.Now().UnixMilli(), 10)), 0666); e != nil {
		return failed
	}
	fmt.Println("Restarting to reclaim database space")
	time.AfterFunc(500*time.Millisecond, m.cancel)
	return nil
}
func reclaimSpace(dir string, live int64) (needed, available int64, err error) {
	tmp := sqliteTempDirectory()
	db, e := volumeSpace(dir)
	if e != nil {
		return 0, 0, e
	}
	t, e := volumeSpace(tmp)
	if e != nil {
		return 0, 0, e
	}
	copyBytes := int64(math.Ceil(float64(live) * 1.1))
	if t.id == db.id {
		return 2 * copyBytes, db.free, nil
	}
	if db.free < copyBytes {
		return copyBytes, db.free, nil
	}
	return copyBytes, t.free, nil
}

type diskSpace struct {
	id   uint64
	free int64
}

func removeReclaimFile(path string) error {
	info, err := os.Lstat(path)
	if err == nil {
		if info.IsDir() {
			return fmt.Errorf("cannot remove directory %q", path)
		}
		err = os.Remove(path)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
func runRequestedReclaim(dir string) {
	request := filepath.Join(dir, "reclaim-requested")
	// Consume once before opening the database so an interrupted repair is never replayed on an unrelated exit.
	if _, err := os.Lstat(request); errors.Is(err, os.ErrNotExist) {
		return
	}
	if err := removeReclaimFile(request); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(os.Stderr, "Database space reclamation failed:", err)
		}
		return
	}
	fmt.Println("Reclaiming database space before the restart. This can take minutes.")
	failure := filepath.Join(dir, "reclaim-failed")
	var err error
	var before, after, deleted int64
	for i := 0; i <= 10; i++ {
		before, after, deleted, err = compactDatabase(context.Background(), filepath.Join(dir, "statev2.sqlite"), func(string) {})
		if !errors.Is(err, busyDatabase) || i == 10 {
			break
		}
		time.Sleep(time.Second)
	}
	if err == nil {
		if e := removeReclaimFile(failure); e != nil {
			fmt.Fprintln(os.Stderr, "Database space reclamation failed:", e)
		} else {
			fmt.Printf("Reclaimed database space (before=%d after=%d deleted=%d)\n", before, after, deleted)
		}
		return
	}
	message := err.Error()
	if errors.Is(err, busyDatabase) {
		message = "Another program kept the database open. Close other T3 Code apps and t3 commands on this machine, then try again."
	} else {
		var domain *doctorError
		if errors.As(err, &domain) {
			message = domain.message
		}
	}
	if e := os.WriteFile(failure, []byte(message), 0666); e != nil {
		fmt.Fprintln(os.Stderr, e)
	}
	fmt.Fprintln(os.Stderr, "Database space reclamation failed:", message)
}

type rowQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}
