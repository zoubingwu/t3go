package server

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GitHub reports balances after a request. Concurrent replies can arrive out of order.
type githubBalance struct{ limit, remaining, reset float64 }
type githubCooldown struct {
	generation, attempt int
	retryAt             float64
}
type githubQuota struct {
	mu        sync.Mutex
	balances  map[string]githubBalance
	cooldowns map[string]githubCooldown
}
type githubQuotaUse int

const (
	githubQuotaUnspecified githubQuotaUse = iota
	githubQuotaOrdinary
	githubQuotaReserve
)

func githubTokenScope(token string) string {
	d := sha256.Sum256([]byte(token))
	return hex.EncodeToString(d[:])
}

func (q *githubQuota) admit(host, scope string, graph bool, use githubQuotaUse) (int, float64, *githubFailure) {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := float64(time.Now().UnixMilli())
	key := host + "\x00" + scope
	resource := "core"
	if graph {
		resource = "graphql"
	}
	bal, cd := q.balances[key+"\x00"+resource], q.cooldowns[key]
	floor := bal.limit * 0.1
	if use == githubQuotaReserve {
		floor = 1
	}
	pausedUntil := cd.retryAt
	if bal.reset > now && bal.remaining < floor {
		pausedUntil = bal.reset
	} else if use == githubQuotaReserve {
		pausedUntil = 0
	}
	if pausedUntil > now {
		return 0, pausedUntil, pausedGitHub(host)
	}
	return cd.generation, 0, nil
}
func pausedGitHub(host string) *githubFailure {
	return githubError("SourceControlRateLimitPausedError", "github requests to "+host+" are paused until the rate limit resets.")
}

// The PR service shares a backoff across unpinned operations on a host.
func (q *githubQuota) providerLease(key string, interactive bool) (int, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	cd := q.cooldowns[key]
	return cd.generation, interactive || cd.retryAt <= float64(time.Now().UnixMilli())
}
func (q *githubQuota) providerResult(key string, lease int, limited, success bool, retryAt float64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.settleCooldown(key, lease, limited, success, float64(time.Now().UnixMilli()), retryAt)
}
func quotaNumber(h http.Header, key string) (float64, bool) {
	if _, ok := h[http.CanonicalHeaderKey(key)]; !ok {
		return 0, false
	}
	n, ok := jsNumber(strings.TrimSpace(h.Get(key)))
	return n, ok && !math.IsInf(n, 0) && !math.IsNaN(n)
}
func githubRetryAt(h http.Header, now float64) float64 {
	retry := strings.TrimSpace(h.Get("Retry-After"))
	if retry != "" {
		if strings.Trim(retry, "0123456789") == "" {
			if secs, err := strconv.ParseUint(retry, 10, 64); err == nil {
				at := now + float64(secs)*1000
				if at <= 9007199254740991 {
					return at
				}
			}
		} else if t, err := http.ParseTime(retry); err == nil && float64(t.UnixMilli()) > now {
			return float64(t.UnixMilli())
		}
	}
	if reset, ok := quotaNumber(h, "X-RateLimit-Reset"); ok && reset*1000 > now {
		return reset * 1000
	}
	return 0
}
func (q *githubQuota) observe(host, scope string, h http.Header, lease int, limited, success bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	key := host + "\x00" + scope
	if resource := strings.TrimSpace(h.Get("X-RateLimit-Resource")); resource == "core" || resource == "graphql" {
		balanceKey := key + "\x00" + resource
		limit, l := quotaNumber(h, "X-RateLimit-Limit")
		remaining, r := quotaNumber(h, "X-RateLimit-Remaining")
		reset, t := quotaNumber(h, "X-RateLimit-Reset")
		reset *= 1000
		prev, found := q.balances[balanceKey]
		if l && r && t && limit > 0 && remaining >= 0 && (!found || prev.reset <= reset) {
			if q.balances == nil {
				q.balances = map[string]githubBalance{}
			}
			q.balances[balanceKey] = githubBalance{limit, remaining, reset}
		}
	}
	now := float64(time.Now().UnixMilli())
	q.settleCooldown(key, lease, limited, success, now, githubRetryAt(h, now))
}

func (q *githubQuota) settleCooldown(key string, lease int, limited, success bool, now, next float64) {
	cd := q.cooldowns[key]
	if !limited {
		if success && cd.attempt != 0 && cd.generation == lease && cd.retryAt <= now {
			q.cooldowns[key] = githubCooldown{generation: lease}
		}
		return
	}
	if cd.generation > lease {
		if next <= cd.retryAt || next <= now {
			return
		}
		cd.retryAt = next
	} else {
		cd.attempt++
		if next <= now {
			next = now + float64(min(900, 30<<min(5, cd.attempt-1)))*1000
		}
		cd.retryAt = max(next, cd.retryAt)
		cd.generation = max(cd.generation, lease) + 1
	}
	if q.cooldowns == nil {
		q.cooldowns = map[string]githubCooldown{}
	}
	q.cooldowns[key] = cd
}
