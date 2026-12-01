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
	"strings"
	"sync"
	"time"
)

type githubFailure struct {
	detail string
	cause  object
}

func githubError(kind, message string) *githubFailure {
	return &githubFailure{message, namedCause(kind, message, nil)}
}

const githubNoPR = "Pull request not found. Check the PR number or URL and try again."

func githubNotFound(cause string) *githubFailure {
	return &githubFailure{githubNoPR, namedCause("Error", cause, nil)}
}

type githubCredential struct {
	token   string
	failure *githubFailure
	expires time.Time
}
type githubClient struct {
	comments         githubComments
	refusedReviewers readCacheEntries
	workflowEtags    readCacheEntries
	checkValidators  pullReadMemoryCache[string, *checkValidators]
	quota            githubQuota
	coverage         githubCoverageCache
	identities       githubIdentityCache
	once             sync.Once
	http             *http.Client
	slots            chan struct{}
	loading          map[string]chan struct{}
	mu               sync.Mutex
	batches          map[githubHeadKey]*githubHeadBatch
	lookupBatches    map[string]*githubLookupBatch
	viewedBatches    map[string]*viewedBatch
	credentials      map[string]githubCredential
}

type githubSocketTransport struct{ transport *http.Transport }

func (t githubSocketTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.URL.Scheme = "http"
	return t.transport.RoundTrip(r)
}
func (s *Server) githubHTTP() *http.Client {
	g := &s.github
	g.once.Do(func() {
		g.slots = make(chan struct{}, 8)
		ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
		defer cancel()
		socket, err := githubCLI(ctx, "config", "get", "http_unix_socket")
		var transport http.RoundTripper = http.DefaultTransport
		if err == nil && socket != "" {
			transport = githubSocketTransport{&http.Transport{DisableKeepAlives: true, DialContext: func(c context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(c, "unix", socket)
			}}}
		}
		g.http = &http.Client{Transport: transport, Timeout: 30 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 10 {
				return http.ErrUseLastResponse
			}
			prev := via[len(via)-1]
			if prev.Header.Get("Authorization") == "" {
				req.Header.Del("Authorization")
			}
			if req.URL.Host != prev.URL.Host || req.URL.Scheme != prev.URL.Scheme {
				if prev.Method != "GET" && prev.Method != "HEAD" {
					return http.ErrUseLastResponse
				}
				req.Header.Del("Authorization")
				req.Header.Del("Proxy-Authorization")
				req.Header.Del("Cookie")
			}
			return nil
		}}
	})
	return g.http
}
func githubEndpoint(host string, graph bool) string {
	prefix := "https://" + host + "/api"
	if host == "github.com" || strings.HasSuffix(host, ".ghe.com") {
		prefix = "https://api." + host
	} else if !graph {
		prefix += "/v3"
	}
	if graph {
		prefix += "/graphql"
	}
	return prefix
}
func githubTransportCause(client *http.Client, req *http.Request, err error) object {
	dest := *req.URL
	if _, ok := client.Transport.(githubSocketTransport); ok {
		dest.Scheme = "http"
	}
	var transport *url.Error
	if errors.As(err, &transport) {
		err = transport.Err
	}
	message := err.Error()
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		message = "socket hang up"
	}
	return namedCause("HttpClientError", "Transport error ("+req.Method+" "+dest.String()+")", namedCause("Error", message, nil))
}
func (s *Server) githubRequest(ctx context.Context, host, token, path string, body object) (any, *githubFailure) {
	return s.githubSend(ctx, host, token, path, body, githubHTTPOptions{})
}

type githubRawRead struct {
	accept    string
	limit     int
	truncated bool
}

type githubHTTPOptions struct {
	raw          *githubRawRead
	retryAt      *float64
	internalRead bool
	method       string
	status       *int
	statusOnly   bool
	quota        githubQuotaUse
	typedGraphQL bool
	conditional  *checkRESTResponse
	ifNoneMatch  string
	etag         *string
}

func (s *Server) githubSend(ctx context.Context, host, token, path string, body object, opts githubHTTPOptions) (any, *githubFailure) {
	graph := path == "" && body != nil
	method := opts.method
	if method == "" {
		method = "GET"
		if graph {
			method = "POST"
		}
	}
	var data []byte
	if body != nil {
		data, _ = json.Marshal(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, githubEndpoint(host, graph)+path, bytes.NewReader(data))
	if err != nil {
		return nil, githubError("GitHubApiRequestError", "Could not reach GitHub at "+host+".")
	}
	req.Header.Set("User-Agent", "t3code")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if graph {
		req.Header.Set("Accept", "application/graphql-response+json, application/json")
	} else {
		req.Header.Set("Accept", "application/vnd.github+json")
	}
	if opts.raw != nil {
		req.Header.Set("Accept", opts.raw.accept)
	}
	if opts.ifNoneMatch != "" {
		req.Header.Set("If-None-Match", opts.ifNoneMatch)
	}
	client := s.githubHTTP()
	if opts.raw != nil {
		// Raw diff reads carry a per-operation deadline.
		client = &http.Client{Transport: client.Transport, CheckRedirect: client.CheckRedirect}
	}
	select {
	case s.github.slots <- struct{}{}:
		defer func() { <-s.github.slots }()
	case <-ctx.Done():
		return nil, githubError("GitHubApiRequestError", "Could not reach GitHub at "+host+".")
	}
	lease := 0
	var scope string
	if opts.quota != githubQuotaUnspecified {
		var failure *githubFailure
		scope = githubTokenScope(token)
		var until float64
		lease, until, failure = s.github.quota.admit(host, scope, graph, opts.quota)
		if failure != nil {
			if opts.retryAt != nil {
				*opts.retryAt = until
			}
			return nil, failure
		}
	}
	res, err := client.Do(req)
	if err != nil && opts.typedGraphQL && ctx.Err() == nil {
		transport := githubTransportCause(client, req, err)
		detail := str(transport, "message")
		cause := githubGraphFailure(str(body, "operationName"), "TransportError", detail).cause
		asObject(cause["cause"])["cause"] = transport
		message := "Could not reach GitHub at " + host + "."
		return nil, &githubFailure{message, namedCause("GitHubApiRequestError", message, cause)}
	}
	if err != nil {
		message := "Could not reach GitHub at " + host + "."
		if opts.retryAt == nil {
			return nil, githubError("GitHubApiRequestError", message)
		}
		return nil, &githubFailure{message, namedCause("GitHubApiRequestError", message, githubTransportCause(client, req, err))}
	}
	defer res.Body.Close()
	if opts.etag != nil {
		*opts.etag = strings.TrimSpace(res.Header.Get("ETag"))
	}
	if opts.status != nil {
		*opts.status = res.StatusCode
	}
	limit := 8 << 20
	if body["operationName"] == "PullRequestsByHead" {
		limit = 16_000_000
	}
	if opts.raw != nil {
		limit = opts.raw.limit
	}
	raw, e := io.ReadAll(io.LimitReader(res.Body, int64(limit+1)))
	var value any
	valid := e == nil && len(raw) <= limit && (opts.raw == nil || res.StatusCode >= 300) && json.Unmarshal(raw, &value) == nil
	code := res.StatusCode
	fail := func() *githubFailure {
		return githubError("GitHubApiResponseError", fmt.Sprintf("GitHub returned HTTP %d.", code))
	}
	info := asObject(value)
	errs := arrayField(info, "errors")
	limited := code == 429 || ((code == 403 || len(errs) > 0) && res.Header.Get("X-Ratelimit-Remaining") == "0")
	if code == 403 {
		msg := strings.ToLower(string(raw))
		limited = limited || strings.Contains(msg, "rate limit") || strings.Contains(msg, "abuse detection mechanism")
	}
	for _, item := range errs {
		err := asObject(item)
		m := strings.ToLower(str(err, "message"))
		limited = limited || err["type"] == "RATE_LIMITED" || strings.Contains(m, "rate limit exceeded") || strings.Contains(m, "rate limit already exceeded")
	}
	if opts.quota != githubQuotaUnspecified && e == nil {
		s.github.quota.observe(host, scope, res.Header, lease, limited, code >= 200 && code < 300)
	}
	if opts.ifNoneMatch != "" && code == http.StatusNotModified {
		return nil, nil
	}
	if limited {
		if opts.retryAt != nil {
			*opts.retryAt = githubRetryAt(res.Header, float64(time.Now().UnixMilli()))
		}
		return nil, &githubFailure{"GitHub API rate limit exceeded. Requests resume when the limit resets.", namedCause("GitHubApiRateLimitError", "GitHub API rate limit exceeded.", nil)}
	}
	if graph && opts.typedGraphQL && valid && strings.HasPrefix(res.Header.Get("Content-Type"), "application/graphql-response+json") {
		if len(errs) > 0 {
			return value, nil
		}
		if code < 200 || code >= 300 {
			return nil, githubGraphFailure(str(body, "operationName"), "TransportError", fmt.Sprintf("HTTP %d response without GraphQL errors", code))
		}
	}
	if code == 401 {
		s.invalidateAppToken(host, token)
		s.github.mu.Lock()
		for key, v := range s.github.credentials {
			if strings.HasPrefix(key, host+"\x00") && v.token == token {
				delete(s.github.credentials, key)
			}
		}
		s.github.mu.Unlock()
		return nil, &githubFailure{"GitHub is not authenticated. Run `gh auth login` (or set GH_TOKEN) and retry.", namedCause("GitHubApiAuthenticationError", "GitHub refused the credential for "+host+". Run `gh auth login --hostname "+host+"` and retry.", nil)}
	}
	if code == 404 {
		return nil, &githubFailure{githubNoPR, namedCause("GitHubApiNotFoundError", "GitHub could not find the requested resource, or the credential cannot see it.", nil)}
	}
	if !graph && (code < 200 || code >= 300) {
		if details := githubRestErrors(info); len(details) > 0 {
			return nil, githubError("GitHubApiResponseError", "GitHub returned an error: "+strings.Join(details, "; "))
		}
	}
	if opts.raw != nil && code >= 200 && code < 300 && e == nil {
		opts.raw.truncated = len(raw) > limit
		return string(raw[:min(len(raw), limit)]), nil
	}
	if opts.conditional != nil && code >= 200 && code < 300 && e == nil {
		opts.conditional.next = strings.Contains(res.Header.Get("Link"), `rel="next"`)
		opts.conditional.truncated = len(raw) > limit
		return value, nil
	}
	if opts.statusOnly && code >= 200 && code < 300 && e == nil {
		return nil, nil
	}
	if !graph && code >= 200 && code < 300 && !valid && e == nil && len(raw) <= limit {
		return nil, githubRestDecode("Expected a valid JSON string")
	}
	if code < 200 || code >= 300 || !valid {
		return nil, fail()
	}
	if graph {
		ct := strings.Split(res.Header.Get("Content-Type"), ";")[0]
		if ct != "application/json" && ct != "application/graphql-response+json" {
			return nil, fail()
		}
	}
	return value, nil
}
