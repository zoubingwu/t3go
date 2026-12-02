package server

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

type chatTokenBroker struct {
	sync.Mutex
	endpoint string
}
type chatTokenRequest struct {
	Version     int    `json:"version"`
	Instance    string `json:"instanceId"`
	Environment string `json:"environmentId"`
	Profile     string `json:"profileKey"`
}

func chatProfile(record object) string {
	data, _ := json.Marshal([]any{record["clientId"], record["subject"], record["idToken"]})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (c *chatController) access(ctx context.Context, profile string) (object, error) {
	c.Lock()
	defer c.Unlock()
	if c.active != nil || c.stopping {
		return nil, errors.New("Provider sign-in is changing. Try again after it finishes.")
	}
	a, err := c.store.load()
	if err != nil {
		return nil, err
	}
	r := a.session(str(a.credentials, "activeClientId"))
	if r == nil {
		return nil, errors.New("Sign in with ChatGPT to use managed Codex.")
	}
	if profile != "" && chatProfile(r) != profile {
		return nil, errors.New("The ChatGPT connection changed. Start a new session.")
	}
	if !slices.Contains(arrayField(r, "scopes"), any("chatgpt.tokens.use.direct")) {
		return nil, errors.New("Token sharing is disabled. Sign in with ChatGPT and enable token sharing.")
	}
	exp, _ := r["expiresAt"].(float64)
	earliest, _ := r["earliestRefreshAt"].(float64)
	now := float64(time.Now().UnixMilli())
	if exp-now > 60000 || earliest > now && exp > now {
		return r, nil
	}
	if earliest > now {
		return nil, errors.New("ChatGPT cannot renew this connection yet. Try again shortly.")
	}
	if str(r, "refreshToken") == "" {
		return nil, errors.New("Your ChatGPT connection expired. Sign in again.")
	}
	d, err := chatDiscover(ctx)
	if err != nil {
		return nil, err
	}
	t, err := chatExchange(ctx, d.Token, url.Values{"grant_type": {"refresh_token"}, "client_id": {str(r, "clientId")}, "refresh_token": {str(r, "refreshToken")}, "resource": {chatResource}})
	if err != nil {
		return nil, errors.New("Could not renew the ChatGPT connection. Retry, or sign in again.")
	}
	if t.Refresh == "" || !strings.EqualFold(t.Type, "bearer") {
		return nil, errors.New("ChatGPT returned an invalid renewal. Sign in again.")
	}
	r["accessToken"], r["refreshToken"], r["expiresAt"], r["earliestRefreshAt"], r["scopes"] = t.Access, t.Refresh, time.Now().UnixMilli()+1000*t.Expiry, t.earliest(), strings.Fields(t.Scope)
	if err = c.store.put(credentialKind, a.credentials); err != nil {
		return nil, err
	}
	if !slices.Contains(strings.Fields(t.Scope), "chatgpt.tokens.use.direct") {
		return nil, errors.New("ChatGPT token sharing is no longer enabled. Sign in again.")
	}
	return r, nil
}

func readTokenFrame(conn net.Conn, limit int, dst any) error {
	r := bufio.NewReaderSize(conn, limit)
	line, err := r.ReadSlice('\n')
	if err != nil {
		return err
	}
	dec := json.NewDecoder(strings.NewReader(string(line)))
	dec.DisallowUnknownFields()
	if err = dec.Decode(dst); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("Invalid managed token frame.")
	}
	return nil
}

func (s *Server) brokerEndpoint() (string, error) {
	b := &s.chatBroker
	b.Lock()
	defer b.Unlock()
	if s.ctx.Err() != nil {
		return "", s.ctx.Err()
	}
	if b.endpoint != "" {
		return b.endpoint, nil
	}
	l, endpoint, closeListener, err := listenChatBroker()
	if err != nil {
		return "", err
	}
	b.endpoint = endpoint
	stop := context.AfterFunc(s.ctx, closeListener)
	s.jobs.Go(func() {
		defer stop()
		slots := make(chan struct{}, 32)
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			select {
			case slots <- struct{}{}:
				s.jobs.Go(func() { defer func() { <-slots }(); s.chatTokenConnection(conn) })
			default:
				_ = conn.Close()
			}
		}
	})
	return endpoint, nil
}
func (s *Server) chatTokenConnection(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var request chatTokenRequest
	if readTokenFrame(conn, 1024, &request) != nil || request.Version != 1 || request.Environment != s.id || request.Instance == "" || len(request.Profile) != 64 {
		return
	}
	if _, err := hex.DecodeString(request.Profile); err != nil {
		return
	}
	controller, err := s.chatController(request.Instance, "access")
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 60*time.Second)
	defer cancel()
	record, err := controller.access(ctx, request.Profile)
	if err != nil {
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_ = json.NewEncoder(conn).Encode(object{"token": record["accessToken"]})
}

func ManagedChatTokenCLI(ctx context.Context, args []string, out io.Writer) error {
	failure := errors.New("Could not access the managed ChatGPT connection. Reconnect in T3 Code.")
	if len(args) != 4 || args[0] == "" || args[1] == "" || args[2] == "" || len(args[3]) != 64 {
		return failure
	}
	ctx, cancel := context.WithTimeout(ctx, 80*time.Second)
	defer cancel()
	conn, err := dialChatBroker(ctx, args[0])
	if err != nil {
		return failure
	}
	defer conn.Close()
	end, _ := ctx.Deadline()
	_ = conn.SetDeadline(end)
	if err = json.NewEncoder(conn).Encode(chatTokenRequest{1, args[1], args[2], args[3]}); err != nil {
		return failure
	}
	var response struct {
		Token string `json:"token"`
	}
	if readTokenFrame(conn, 64<<10, &response) != nil || response.Token == "" {
		return failure
	}
	_, err = fmt.Fprint(out, response.Token)
	return err
}
