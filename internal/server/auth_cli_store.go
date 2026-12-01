package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func cliSchemaReady(path string) (bool, error) {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	db, err := openDB(path)
	if err != nil {
		return false, err
	}
	defer db.Close()
	var present bool
	if err = db.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='effect_sql_migrations' AND type='table')").Scan(&present); err != nil || !present {
		return false, err
	}
	head, _, err := databaseHistory(db)
	return head >= len(migrationNames)-1, err
}

func prepareCLIAuthDB(dir string, quiet bool) error {
	path := filepath.Join(dir, "statev2.sqlite")
	if ready, err := cliSchemaReady(path); err != nil || ready {
		return err
	}
	var owner store
	defer owner.close()
	err := owner.holdOwnershipLock(dir)
	if errors.Is(err, ErrOwned) {
		// A competing command may have completed the migration while we waited.
		if ok, e := cliSchemaReady(path); e != nil || ok {
			return e
		}
	}
	if errors.Is(err, ErrOwned) || err == nil && legacyServerOwns(dir) {
		return authCLIError("ServerOwnsDatabaseError", fmt.Sprintf("Another T3 Code process, usually a running server, owns %s, and this CLI would change its database schema. Use the `t3go` that matches the running server, or stop that server, then retry. The database was not changed.", dir))
	}
	if err != nil {
		return err
	}
	if err = initializeV2Database(path); err != nil {
		return err
	}
	db, err := openDB(path)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err = migrateWithProgress(db, func(msg string, first, last int) {
		if !quiet {
			logAuthMigration(msg, first, last)
		}
	}); err != nil {
		return err
	}
	return resetPlannerStats(db)
}

func logAuthMigration(msg string, first, last int) {
	fmt.Printf("[%s] INFO (#27): %s", time.Now().Format("15:04:05.000"), msg)
	switch {
	case msg == "Migrations ran successfully":
		var names []string
		for n := first; n <= last && len(names) < 100; n++ {
			names = append(names, fmt.Sprintf("'%d_%s'", n, migrationNames[n]))
		}
		if extra := last - first + 1 - len(names); extra > 0 {
			names = append(names, fmt.Sprintf("... %d more items", extra))
		}
		fmt.Print(" {\n  migrations: [\n    " + strings.Join(names, ",\n    ") + "\n  ]\n}")
	case strings.HasPrefix(msg, "Upgrading database"):
		fmt.Printf(" { migration: '%d_%s', progress: '%s' }", first, migrationNames[first], strings.TrimSuffix(strings.TrimPrefix(msg, "Upgrading database ("), ")"))
	}
	fmt.Println()
}

func openCLIAuth(ctx context.Context, dir string, config Config, quiet bool) (_ *Server, err error) {
	if err = prepareCLIPaths(dir); err != nil {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Join(dir, "secrets"), 0700); err != nil {
		return nil, err
	}
	if err = prepareCLIAuthDB(dir, quiet); err != nil {
		return nil, err
	}
	db, err := openDB(filepath.Join(dir, "statev2.sqlite"))
	if err != nil {
		return nil, err
	}
	s := &Server{ctx: ctx, dir: dir, store: &store{db: db}, Config: config}
	defer func() {
		if err != nil {
			s.store.close()
		}
	}()
	if err = s.initIdentity(dir); err != nil {
		return nil, err
	}
	if err = s.revokePolicyClients(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Server) localCLIAccess(change func() (bool, error)) (bool, error) {
	var owner store
	defer owner.close()
	if err := owner.holdOwnershipLock(s.dir); err != nil {
		return false, err
	}
	if legacyServerOwns(s.dir) {
		return false, fmt.Errorf("%w: %s", ErrOwned, s.dir)
	}
	changed, err := change()
	if err != nil {
		return false, err
	}
	if err = os.Remove(filepath.Join(s.dir, "server-runtime.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return changed, nil
}

func (s *Server) temporaryAccessSession() (claims, error) {
	return s.issueBearer("cli", "t3 cli", []string{"access:write"}, 120000)
}

// The bearer credential belongs to the local environment. Check the address
// selected by the dialer so DNS changes cannot redirect that credential.
func localControlDial(_ context.Context, network, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip.IsLoopback() {
		return nil
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return err
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && ip.Equal(n.IP) {
			return nil
		}
	}
	return errors.New("runtime address is not local")
}

func (s *Server) changeCLIAccess(ctx context.Context, path, field string, payload object, change func() (bool, error)) (bool, error) {
	state := liveRuntimeRecord(s.dir, nil)
	if state == nil {
		ok, err := s.localCLIAccess(change)
		if errors.Is(err, ErrOwned) {
			return false, errors.Join(ErrOwned, authCLIError("ServerAlreadyRunningError", fmt.Sprintf("A T3 Code server already owns %s. Stop that server, or use a separate T3 home and pair with it, then retry. No server was stopped. server-owner.sqlite is the ownership lock; do not delete it while a server is running.", s.dir)))
		}
		return ok, err
	}
	origin := str(state, "origin")
	c, err := s.temporaryAccessSession()
	if err != nil {
		return false, err
	}
	defer func() { _, _ = s.db.Exec("UPDATE auth_sessions SET revoked_at=? WHERE session_id=?", now(), c.ID) }()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+path, bytes.NewBufferString(jsonValue(payload)))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+signed(s.key, c))
	dialer := net.Dialer{ControlContext: localControlDial}
	client := http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DialContext: dialer.DialContext}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	res, err := client.Do(req)
	if err != nil {
		var dns *net.DNSError
		var op *net.OpError
		if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.EADDRNOTAVAIL) || errors.As(err, &dns) && dns.IsNotFound || errors.As(err, &op) && op.Op == "dial" && op.Timeout() {
			ok, err := s.localCLIAccess(change)
			if errors.Is(err, ErrOwned) {
				return false, authCLIError("RunningServerUnreachableError", fmt.Sprintf("The T3 Code server at %s is running but refused the connection, so nothing was changed. Retry, or restart the server and retry.", origin))
			}
			return ok, err
		}
		return false, authCLIError("RunningServerNoReplyError", fmt.Sprintf("The T3 Code server at %s did not reply, so the change may or may not have been made. Check the current state before you retry.", origin))
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return false, fmt.Errorf("server returned %s", res.Status)
	}
	var out map[string]*bool
	if err = json.NewDecoder(res.Body).Decode(&out); err != nil {
		return false, err
	}
	if out[field] == nil {
		return false, fmt.Errorf("server response did not contain %s", field)
	}
	return *out[field], nil
}
