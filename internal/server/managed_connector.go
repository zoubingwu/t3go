package server

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

type connectorConfig struct {
	ProviderKind   string `json:"providerKind"`
	ConnectorToken string `json:"connectorToken"`
	TunnelID       string `json:"tunnelId"`
	TunnelName     string `json:"tunnelName"`
}

func (s *Server) confirmedConnector(host string) (connectorConfig, bool) {
	var config connectorConfig
	secrets := filepath.Join(s.dir, "secrets")
	if !s.policy.allowsConnect() {
		return config, false
	}
	if _, err := os.Stat(filepath.Join(secrets, "cloud-link-revoked.bin")); !os.IsNotExist(err) {
		return config, false
	}
	mode, err := os.ReadFile(filepath.Join(secrets, "cloud-cli-desired-link.bin"))
	if (err != nil && !os.IsNotExist(err)) || string(mode) == "publish_only" {
		return config, false
	}
	read := func(name string, dst any) bool {
		raw, err := os.ReadFile(filepath.Join(secrets, name+".bin"))
		return err == nil && json.Unmarshal(raw, dst) == nil
	}
	var marker struct {
		Config connectorConfig `json:"config"`
		Origin struct {
			Host string `json:"localHttpHost"`
			Port int    `json:"localHttpPort"`
		} `json:"origin"`
	}
	ok := read("cloud-endpoint-runtime-config", &config) && config.ProviderKind == "cloudflare_tunnel" && strings.TrimSpace(config.ConnectorToken) != "" && read("cloud-endpoint-confirmed-origin", &marker) && marker.Config == config && marker.Origin.Host == host && marker.Origin.Port == s.Port
	return config, ok
}

var connectorMetricsLine = regexp.MustCompile(`\bStarting metrics server on (127\.0\.0\.1:[0-9]+)/metrics\b`)

type liveConnector struct{ metrics atomic.Pointer[string] }

func (s *Server) startConfirmedConnector(host string) {
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if _, ok := s.confirmedConnector(host); !ok {
		return
	}
	s.jobs.Go(func() {
		delay := time.Second
		for s.ctx.Err() == nil {
			config, ok := s.confirmedConnector(host)
			if !ok {
				return
			}
			client := s.relayClientStatus(s.ctx)
			if client["status"] != "available" {
				return
			}
			s.runConnector(rawString(client, "executablePath"), config.ConnectorToken)
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(delay):
			}
			delay = min(2*delay, time.Minute)
		}
	})
}

func (s *Server) runConnector(path, token string) {
	cmd := exec.CommandContext(s.ctx, path, "tunnel", "--no-autoupdate", "--loglevel", "info", "--output", "default", "--metrics", "127.0.0.1:0", "run")
	cmd.Env = append(os.Environ(), "TUNNEL_TOKEN="+token)
	r, w, err := os.Pipe()
	if err != nil {
		return
	}
	defer r.Close()
	cmd.Stdout, cmd.Stderr = w, w
	err = cmd.Start()
	w.Close()
	if err != nil {
		return
	}
	live := new(liveConnector)
	s.connector.Store(live)
	done := make(chan struct{})
	go func() {
		defer close(done)
		lines := bufio.NewScanner(r)
		for lines.Scan() {
			if m := connectorMetricsLine.FindStringSubmatch(lines.Text()); m != nil {
				live.metrics.Store(&m[1])
			}
		}
		io.Copy(io.Discard, r)
	}()
	cmd.Wait()
	s.connector.CompareAndSwap(live, nil)
	r.Close()
	<-done
}

var connectorHTTP = &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (s *Server) connectorHostname(ctx context.Context) string {
	live := s.connector.Load()
	if live == nil {
		return ""
	}
	addr := live.metrics.Load()
	if addr == nil {
		return ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+*addr+"/config", nil)
	if err != nil {
		return ""
	}
	res, err := connectorHTTP.Do(req)
	if err != nil {
		return ""
	}
	defer res.Body.Close()
	var reply struct {
		Config struct {
			Ingress []struct {
				Hostname string
				Service  string
			}
		}
	}
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&reply) != nil || s.connector.Load() != live {
		return ""
	}
	for _, rule := range reply.Config.Ingress {
		if rule.Hostname != "" {
			return rule.Hostname
		}
	}
	return ""
}
