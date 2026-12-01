package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

type runtimeState struct {
	Port         int
	Host, Origin string
}

func running(base string) (runtimeState, error) {
	var r runtimeState
	b, e := os.ReadFile(filepath.Join(base, "userdata", "server-runtime.json"))
	if e != nil {
		return r, e
	}
	if e = json.Unmarshal(b, &r); e != nil {
		return r, e
	}
	if r.Port < 1 || r.Port > 65535 {
		return r, errors.New("invalid runtime state port")
	}
	return r, nil
}
func ProjectCLI(base string, args []string, title string) error {
	if len(args) < 2 {
		return errors.New("usage: t3go project add <path> | rename <project> <title> | remove <project>")
	}
	verb, arg := args[0], args[1]
	cmd := object{"commandId": uuid.NewString()}
	var list func() ([]object, error)
	var change func(object) (object, error)
	dir := filepath.Join(base, "userdata")
	r, e := running(base)
	if errors.Is(e, os.ErrNotExist) {
		db, e := openStore(dir)
		if e != nil {
			return e
		}
		defer db.close()
		s := Server{store: db}
		list = func() ([]object, error) { return s.projects(false) }
		change = s.mutate
	} else if e != nil {
		return e
	} else {
		// Local control credentials only travel to an interface on this machine.
		host := r.Host
		if host == "" || net.ParseIP(host).IsUnspecified() {
			host = "127.0.0.1"
		}
		if !loopback(host) {
			local := false
			addrs, _ := net.InterfaceAddrs()
			for _, addr := range addrs {
				ip, _, _ := net.ParseCIDR(addr.String())
				if ip != nil && ip.Equal(net.ParseIP(host)) {
					local = true
				}
			}
			if !local {
				return errors.New("runtime address is not local")
			}
		}
		db, e := openDB(filepath.Join(dir, "statev2.sqlite"))
		if e != nil {
			return e
		}
		defer db.Close()
		key, e := os.ReadFile(filepath.Join(dir, "secrets", "server-signing-key.bin"))
		if e != nil {
			return e
		}
		t := time.Now()
		c := claims{Version: 1, Kind: "session", ID: uuid.NewString(), Subject: "cli", Method: "bearer-access-token", Scopes: []string{"orchestration:read", "orchestration:operate"}, Issued: t.UnixMilli(), Expires: t.Add(time.Minute).UnixMilli()}
		_, e = db.Exec("INSERT INTO auth_sessions(session_id,subject,scopes,method,issued_at,expires_at) VALUES(?,?,?,?,?,?)", c.ID, c.Subject, jsonValue(c.Scopes), c.Method, iso(t), iso(time.UnixMilli(c.Expires)))
		if e != nil {
			return e
		}
		defer db.Exec("UPDATE auth_sessions SET revoked_at=? WHERE session_id=?", now(), c.ID)
		client := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		defer client.CloseIdleConnections()
		call := func(method, path string, body any, out any) error {
			req, e := http.NewRequest(method, "http://"+net.JoinHostPort(host, strconv.Itoa(r.Port))+path, bytes.NewBufferString(jsonValue(body)))
			if e != nil {
				return e
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+signed(key, c))
			res, e := client.Do(req)
			if e != nil {
				return e
			}
			defer res.Body.Close()
			if res.StatusCode != 200 {
				b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
				return fmt.Errorf("%s: %s", res.Status, strings.TrimSpace(string(b)))
			}
			return json.NewDecoder(res.Body).Decode(out)
		}
		list = func() ([]object, error) {
			var out struct{ Projects []object }
			e := call("GET", "/api/projects", nil, &out)
			return out.Projects, e
		}
		change = func(cmd object) (object, error) {
			var out object
			e := call("POST", "/api/projects/mutate", cmd, &out)
			return out, e
		}
	}
	switch verb {
	case "add":
		if len(args) != 2 {
			return errors.New("expected one project directory")
		}
		root, e := normalizeDirectory(arg, false)
		if e != nil {
			return e
		}
		if title == "" {
			title = filepath.Base(root)
		}
		cmd["type"] = "project.create"
		cmd["projectId"] = uuid.NewString()
		cmd["workspaceRoot"] = root
		cmd["title"] = title
	case "rename", "remove":
		if verb == "rename" && len(args) != 3 || verb == "remove" && len(args) != 2 {
			return errors.New("invalid project arguments")
		}
		projects, e := list()
		if e != nil {
			return e
		}
		root, _ := filepath.Abs(arg)
		for _, p := range projects {
			if p["id"] == arg || p["title"] == arg || p["workspaceRoot"] == root {
				if cmd["projectId"] != nil {
					return errors.New("ambiguous project identifier")
				}
				cmd["projectId"] = p["id"]
			}
		}
		if cmd["projectId"] == nil {
			return fmt.Errorf("no active project found for %q", arg)
		}
		if verb == "remove" {
			cmd["type"] = "project.delete"
		} else {
			cmd["type"] = "project.update"
			cmd["title"] = args[2]
		}
	default:
		return fmt.Errorf("unknown project command %q", verb)
	}
	p, e := change(cmd)
	if e != nil {
		return e
	}
	switch verb {
	case "add":
		fmt.Printf("Added project %s (%s) at %s.\n", p["id"], p["title"], p["workspaceRoot"])
	case "rename":
		fmt.Printf("Renamed project %s to %s.\n", p["id"], p["title"])
	case "remove":
		fmt.Printf("Removed project %s (%s).\n", p["id"], p["title"])
	}
	return nil
}
