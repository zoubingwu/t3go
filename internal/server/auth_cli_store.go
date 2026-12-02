package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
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
	head, err := databaseHead(db)
	return head >= len(migrationNames)-1, err
}

func prepareCLIAuthDB(dir string, report func(string)) error {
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
	if _, err = initializeSchema(db, report); err != nil {
		return err
	}
	return resetPlannerStats(db)
}

func cliMigrationLog(quiet bool, fiber int) func(string) {
	if quiet {
		return nil
	}
	return func(msg string) {
		fmt.Printf("[%s] INFO (#%d): %s", time.Now().Format("15:04:05.000"), fiber, msg)
		if msg == "Migrations ran successfully" {
			last := len(migrationNames) - 1
			var names []string
			for n := 1; n <= last && len(names) < 100; n++ {
				names = append(names, fmt.Sprintf("'%d_%s'", n, migrationNames[n]))
			}
			if extra := last - len(names); extra > 0 {
				names = append(names, fmt.Sprintf("... %d more items", extra))
			}
			fmt.Print(" {\n  migrations: [\n    " + strings.Join(names, ",\n    ") + "\n  ]\n}")
		}
		fmt.Println()
	}
}

func openCLIAuth(ctx context.Context, dir string, config Config, report func(string)) (_ *Server, err error) {
	if err = prepareCLIPaths(dir); err != nil {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Join(dir, "secrets"), 0700); err != nil {
		return nil, err
	}
	if err = prepareCLIAuthDB(dir, report); err != nil {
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

func localCLIChange[T any](s *Server, change func() (T, error)) (T, error) {
	var zero T
	var owner store
	defer owner.close()
	if err := owner.holdOwnershipLock(s.dir); err != nil {
		return zero, err
	}
	if legacyServerOwns(s.dir) {
		return zero, fmt.Errorf("%w: %s", ErrOwned, s.dir)
	}
	changed, err := change()
	if err != nil {
		return zero, err
	}
	if err = os.Remove(filepath.Join(s.dir, "server-runtime.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return zero, err
	}
	return changed, nil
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

type cliControlClient struct {
	client        *http.Client
	origin, token string
}

func (c cliControlClient) request(ctx context.Context, method, path string, payload object) (*http.Response, error) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewBufferString(jsonValue(payload))
	}
	req, err := http.NewRequestWithContext(ctx, method, c.origin+path, body)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	return c.client.Do(req)
}

func changeCLIState[T any](ctx context.Context, s *Server, scopes []string, local func() (T, error), remote func(context.Context, cliControlClient) (T, error)) (T, error) {
	var zero T
	state := liveRuntimeRecord(s.dir, nil)
	if state == nil {
		result, err := localCLIChange(s, local)
		if errors.Is(err, ErrOwned) {
			return zero, errors.Join(ErrOwned, authCLIError("ServerAlreadyRunningError", fmt.Sprintf("A T3 Code server already owns %s. Stop that server, or use a separate T3 home and pair with it, then retry. No server was stopped. server-owner.sqlite is the ownership lock; do not delete it while a server is running.", s.dir)))
		}
		return result, err
	}
	origin := str(state, "origin")
	c, err := s.issueBearer("cli", "t3 cli", scopes, 120000)
	if err != nil {
		return zero, err
	}
	defer func() { _, _ = s.db.Exec("UPDATE auth_sessions SET revoked_at=? WHERE session_id=?", now(), c.ID) }()
	dialer := net.Dialer{ControlContext: localControlDial}
	client := http.Client{Transport: &http.Transport{DialContext: dialer.DialContext}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	deadline, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	result, err := remote(deadline, cliControlClient{&client, origin, signed(s.key, c)})
	var transport *url.Error
	if !errors.As(err, &transport) && !errors.Is(err, context.DeadlineExceeded) {
		return result, err
	}
	var dns *net.DNSError
	var op *net.OpError
	if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.EADDRNOTAVAIL) || errors.As(err, &dns) && dns.IsNotFound || errors.As(err, &op) && op.Op == "dial" && op.Timeout() {
		result, err := localCLIChange(s, local)
		if errors.Is(err, ErrOwned) {
			return zero, authCLIError("RunningServerUnreachableError", fmt.Sprintf("The T3 Code server at %s is running but refused the connection, so nothing was changed. Retry, or restart the server and retry.", origin))
		}
		return result, err
	}
	return zero, authCLIError("RunningServerNoReplyError", fmt.Sprintf("The T3 Code server at %s did not reply, so the change may or may not have been made. Check the current state before you retry.", origin))
}

func (s *Server) changeCLIAccess(ctx context.Context, path, field string, payload object, change func() (bool, error)) (bool, error) {
	return changeCLIState(ctx, s, []string{"access:write"}, change, func(ctx context.Context, client cliControlClient) (bool, error) {
		res, err := client.request(ctx, http.MethodPost, path, payload)
		if err != nil {
			return false, err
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
	})
}
