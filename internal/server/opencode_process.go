package server

import (
	"bufio"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

var openCodeListening = regexp.MustCompile(`(?i)server listening on\s+(https?://[^\s\x1b]+)`)

type openCodeProcesses struct {
	mu   sync.Mutex
	live map[[32]byte]*openCodeProcess
}

type openCodeProcess struct {
	client openCodeServer
	ready  chan struct{}
	err    error
	stop   context.CancelFunc
	users  int
	idle   *time.Timer
}

func (s *Server) openCodeConnection(ctx context.Context, id string, entry object) (openCodeServer, func(), error) {
	cfg := asObject(entry["config"])
	if strings.TrimSpace(rawString(cfg, "serverUrl")) != "" {
		client, err := configuredOpenCode(cfg)
		if err == nil {
			err = client.detectVersion(ctx)
		}
		return client, func() {}, err
	}
	// Consent changes do not change the running OpenCode process.
	entry = maps.Clone(entry)
	delete(entry, "usageAccess")
	pool := &s.openCode
	key := sha256.Sum256([]byte(id + "\x00" + jsJSON(entry)))
	pool.mu.Lock()
	p := pool.live[key]
	if p == nil {
		if pool.live == nil {
			pool.live = make(map[[32]byte]*openCodeProcess)
		}
		life, stop := context.WithCancel(s.ctx)
		p = &openCodeProcess{stop: stop, ready: make(chan struct{})}
		pool.live[key] = p
		go func() {
			defer stop()
			wait, err := s.startOpenCodeProcess(life, entry, p)
			p.err = err
			close(p.ready)
			if wait != nil {
				<-wait
			}
			pool.mu.Lock()
			if pool.live[key] == p {
				delete(pool.live, key)
			}
			pool.mu.Unlock()
		}()
	}
	p.users++
	if p.idle != nil {
		p.idle.Stop()
		p.idle = nil
	}
	pool.mu.Unlock()
	release := func() {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		p.users--
		if p.users == 0 && pool.live[key] == p {
			p.idle = time.AfterFunc(15*time.Second, func() {
				pool.mu.Lock()
				defer pool.mu.Unlock()
				if p.users == 0 && pool.live[key] == p {
					delete(pool.live, key)
					p.stop()
				}
			})
		}
	}
	select {
	case <-ctx.Done():
		release()
		return openCodeServer{}, nil, ctx.Err()
	case <-p.ready:
		if p.err != nil {
			release()
			return openCodeServer{}, nil, p.err
		}
		return p.client, release, nil
	}
}

func (s *Server) startOpenCodeProcess(ctx context.Context, entry object, p *openCodeProcess) (<-chan struct{}, error) {
	versionCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	versionCmd, err := s.nativeProviderCommand(versionCtx, entry, s.Cwd, "opencode", "--version")
	if err == nil {
		var data []byte
		data, err = versionCmd.Output()
		if err == nil {
			for _, f := range strings.Fields(string(data)) {
				v := strings.TrimPrefix(f, "v")
				if _, ok := policyVersion(v); ok {
					p.client.version = v
					break
				}
			}
			if p.client.version == "" {
				err = errors.New("Unable to determine OpenCode CLI version.")
			}
		}

	}
	cancel()
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			binary := cmp.Or(rawString(asObject(entry["config"]), "binaryPath"), "opencode")
			return nil, fmt.Errorf("OpenCode CLI (`%s`) is not installed or not on PATH.", binary)
		}
		return nil, err
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err = ln.Close(); err != nil {
		return nil, err
	}
	cmd, err := s.nativeProviderCommand(ctx, entry, s.Cwd, "opencode", "serve", "--hostname=127.0.0.1", fmt.Sprintf("--port=%d", port))
	if err != nil {
		return nil, err
	}
	p.client.local, p.client.base, p.client.password = true, fmt.Sprintf("http://127.0.0.1:%d", port), rand.Text()
	v, _ := policyVersion(p.client.version)
	p.client.legacy = v[0] < 2
	cmd.Env = slices.DeleteFunc(cmd.Env, func(s string) bool {
		key, _, _ := strings.Cut(s, "=")
		return strings.EqualFold(key, "OPENCODE_SERVER_PASSWORD") || strings.EqualFold(key, "OPENCODE_PASSWORD")
	})
	variable := "OPENCODE_PASSWORD"
	if p.client.legacy {
		variable = "OPENCODE_SERVER_PASSWORD"
	}
	cmd.Env = append(cmd.Env, variable+"="+p.client.password)
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = writer, writer
	err = cmd.Start()
	writer.Close()
	if err != nil {
		reader.Close()
		return nil, err
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); reader.Close(); close(done) }()
	announced := make(chan struct{})
	go func() {
		scan := bufio.NewScanner(reader)
		scan.Buffer(make([]byte, 4096), 1<<20)
		seen := false
		for scan.Scan() {
			if seen {
				continue
			}
			match := openCodeListening.FindStringSubmatch(scan.Text())
			if len(match) > 1 && strings.TrimRight(match[1], "/") == p.client.base {
				close(announced)
				seen = true
			}
		}
		if scan.Err() != nil {
			p.stop()
		}
	}()
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return done, ctx.Err()
	case <-done:
		return done, errors.New("OpenCode exited before accepting connections")
	case <-timer.C:
		p.stop()
		return done, errors.New("Timed out starting the OpenCode server.")
	case <-announced:
		return done, nil
	}
}
