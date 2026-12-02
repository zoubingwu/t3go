package server

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

//go:embed defaults.json
var defaults []byte

//go:embed keybindings.json
var keybindingFile []byte

type object = map[string]any

func queryIDs(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, query string, args ...any) ([]string, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func iso(t time.Time) string {
	t = t.UTC()
	if y := t.Year(); y < 0 || y > 9999 {
		return fmt.Sprintf("%+07d", y) + t.Format("-01-02T15:04:05.000Z")
	}
	return t.Format("2006-01-02T15:04:05.000Z")
}
func now() string { return iso(time.Now()) }

func atomicFile(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".t3go-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
func readOrCreate(path string, initial []byte) ([]byte, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		err = installSecretFile(path, initial)
		if errors.Is(err, os.ErrExist) {
			return os.ReadFile(path)
		}
		return initial, err
	}
	return b, err
}
func openDB(path string) (*sql.DB, error) {
	// Reserve the write lock before reading command state. A deferred read cannot
	// upgrade its WAL snapshot after a concurrent maintenance write commits.
	db, err := sql.Open("sqlite", sqliteFileURI(path, "rwc")+"&_txlock=immediate&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err = db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

var ErrOwned = errors.New("a T3 Code server already owns this data directory")

type store struct {
	db, lock, exportReaders   *sql.DB
	paletteIndex, paletteScan atomic.Pointer[sql.Stmt]
	owner                     *sql.Conn
	id                        string
	migrationHead             int
	key                       []byte
}

func (s *store) close() {
	for _, stmt := range []*sql.Stmt{s.paletteIndex.Load(), s.paletteScan.Load()} {
		if stmt != nil {
			stmt.Close()
		}
	}
	if s.exportReaders != nil {
		s.exportReaders.Close()
	}
	if s.db != nil {
		s.db.Close()
	}
	if s.owner != nil {
		s.owner.ExecContext(context.Background(), "ROLLBACK")
		s.owner.Close()
	}
	if s.lock != nil {
		s.lock.Close()
	}
}
func (s *store) holdOwnershipLock(dir string) (err error) {
	defer func() {
		var code interface{ Code() int }
		if errors.As(err, &code) && (code.Code()&255 == 5 || code.Code()&255 == 6) {
			err = fmt.Errorf("%w: %s", ErrOwned, dir)
		}
	}()
	s.lock, err = sql.Open("sqlite", sqliteFileURI(filepath.Join(dir, "server-owner.sqlite"), "rwc")+"&_pragma=busy_timeout(250)")
	if err != nil {
		return err
	}
	s.owner, err = s.lock.Conn(context.Background())
	if err != nil {
		return err
	}
	_, err = s.owner.ExecContext(context.Background(), "BEGIN EXCLUSIVE")
	return err
}
func openStore(dir string) (_ *store, err error) {
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	s := &store{}
	defer func() {
		if err != nil {
			s.close()
		}
	}()
	if err := s.holdOwnershipLock(dir); err != nil {
		return nil, err
	}
	if legacyServerOwns(dir) {
		return nil, fmt.Errorf("%w: %s", ErrOwned, dir)
	}
	path := filepath.Join(dir, "statev2.sqlite")
	if err := initializeV2Database(path); err != nil {
		return nil, err
	}
	s.db, err = openDB(path)
	if err != nil {
		return nil, err
	}
	s.migrationHead, err = initializeSchema(s.db, func(message string) { fmt.Fprintln(os.Stderr, message) })
	if err != nil {
		return nil, err
	}
	if err = resetPlannerStats(s.db); err != nil {
		return nil, err
	}
	for _, sub := range []string{"secrets", "logs", "attachments"} {
		if err = os.MkdirAll(filepath.Join(dir, sub), 0700); err != nil {
			return nil, err
		}
	}
	sweepPending(filepath.Join(dir, "attachments"), time.Now())
	if err = s.initIdentity(dir); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *store) initEnvironmentID(dir string) error {
	b, err := readOrCreate(filepath.Join(dir, "environment-id"), []byte(uuid.NewString()+"\n"))
	if err != nil {
		return err
	}
	s.id = strings.TrimSpace(string(b))
	if s.id == "" {
		return errors.New("empty environment-id")
	}
	return nil
}

func (s *store) initIdentity(dir string) error {
	if err := s.initEnvironmentID(dir); err != nil {
		return err
	}
	key := make([]byte, 32)
	rand.Read(key)
	var err error
	s.key, err = readOrCreate(filepath.Join(dir, "secrets", "server-signing-key.bin"), key)
	if err != nil {
		return err
	}
	if len(s.key) != 32 {
		return errors.New("invalid server signing key")
	}
	return nil
}
func jsonValue(v any) string { b, _ := json.Marshal(v); return string(b) }
