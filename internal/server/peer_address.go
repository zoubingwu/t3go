package server

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	weburl "github.com/nationallibraryofnorway/whatwg-url/url"
)

func peerFailure(reason, message string) *rpcFailure {
	return &rpcFailure{object{"_tag": "PeerLinkError", "reason": reason, "message": message}}
}

var tailnetPrefix = netip.MustParsePrefix("fd7a:115c:a1e0::/48")

func peerOrigin(address string) (string, *rpcFailure) {
	u, err := weburl.Parse(address)
	if err != nil || (u.Protocol() != "http:" && u.Protocol() != "https:") || u.Host() == "" {
		return "", peerFailure("unreachable", "That address is not an http or https address.")
	}
	origin := u.Protocol() + "//" + u.Host()
	host := normalizedHost(u.Hostname())
	ip, _ := netip.ParseAddr(host)
	if u.Protocol() == "http:" && !loopback(host) && !strings.HasSuffix(host, ".ts.net") && !tailnetPrefix.Contains(ip) {
		return "", peerFailure("unreachable", origin+" is plain http, which would send the link's credentials unencrypted. Use its https address, or its Tailscale address.")
	}
	return origin, nil
}

func peerAddressTimeout(host string) time.Duration {
	if loopback(host) {
		return 3 * time.Second
	}
	return 10 * time.Second
}

func peerConnectionCode(err error) string {
	var dns *net.DNSError
	var authority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	switch {
	case errors.As(err, &hostname):
		return "ERR_TLS_CERT_ALTNAME_INVALID"
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		if time.Now().Before(invalid.Cert.NotBefore) {
			return "CERT_NOT_YET_VALID"
		}
		return "CERT_HAS_EXPIRED"
	case errors.As(err, &authority):
		if bytes.Equal(authority.Cert.RawIssuer, authority.Cert.RawSubject) {
			return "DEPTH_ZERO_SELF_SIGNED_CERT"
		}
		return "UNABLE_TO_VERIFY_LEAF_SIGNATURE"
	case errors.As(err, &dns) && dns.IsNotFound:
		return "ENOTFOUND"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "ECONNREFUSED"
	case errors.Is(err, syscall.ECONNRESET):
		return "ECONNRESET"
	case errors.Is(err, syscall.ENETUNREACH):
		return "ENETUNREACH"
	case errors.Is(err, syscall.EHOSTUNREACH):
		return "EHOSTUNREACH"
	}
	return ""
}

// Read the unauthenticated descriptor before sending any link credential.
func probePeerAddress(ctx context.Context, origin string) (object, *rpcFailure) {
	u, err := url.Parse(origin)
	if err != nil {
		return nil, peerFailure("unreachable", "That address is not an http or https address.")
	}
	timeout := peerAddressTimeout(u.Hostname())
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var failure *rpcFailure
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/.well-known/t3/environment", nil)
		if err != nil {
			return nil, peerFailure("unreachable", origin+" did not answer.")
		}
		resp, err := peerHTTP.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, peerFailure("unreachable", fmt.Sprintf("%s did not answer within %d seconds.", origin, int(timeout.Seconds())))
			}
			code := peerConnectionCode(err)
			if strings.Contains(code, "CERT") || strings.Contains(code, "VERIFY") {
				return nil, peerFailure("unreachable", origin+" presented a certificate this machine rejected ("+code+").")
			}
			detail := ""
			if code != "" {
				detail = " (" + code + ")"
			}
			failure = peerFailure("unreachable", origin+" did not answer"+detail+".")
			continue
		}
		var body object
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
		resp.Body.Close()
		if readErr == nil && len(data) <= 1<<20 && resp.StatusCode == http.StatusOK && json.Unmarshal(data, &body) == nil {
			if v, ok := decodeStoredShape(storageContracts.Roots["ExecutionEnvironmentDescriptor"], body, ""); ok {
				return asObject(v), nil
			}
		}
		failure = peerFailure("not_a_t3_environment", origin+" answered, but not as a T3 Code environment this version understands.")
	}
	return nil, failure
}

type peerAddresses struct {
	origins    []string
	descriptor object
}

func selectPeerAddresses(ctx context.Context, input object) (peerAddresses, error) {
	urls := []string{rawString(input, "url")}
	for _, v := range arrayField(input, "alternateUrls") {
		urls = append(urls, v.(string))
	}
	var selected peerAddresses
	expected := rawString(input, "expectedEnvironmentId")
	if expected == "" {
		for _, address := range urls {
			origin, fail := peerOrigin(address)
			if fail != nil {
				return selected, fail
			}
			selected.origins = append(selected.origins, origin)
		}
		desc, fail := probePeerAddress(ctx, selected.origins[0])
		if fail != nil {
			return selected, fail
		}
		selected.descriptor = desc
		return selected, nil
	}
	label := rawString(input, "expectedLabel")
	if label == "" {
		label = expected
	}
	type checked struct {
		origin  string
		desc    object
		failure *rpcFailure
	}
	matches := make([]checked, len(urls))
	var group sync.WaitGroup
	for i, address := range urls {
		group.Go(func() {
			entry := &matches[i]
			entry.origin, entry.failure = peerOrigin(address)
			if entry.failure != nil {
				return
			}
			u, _ := url.Parse(entry.origin)
			if loopback(u.Hostname()) {
				entry.failure = peerFailure("unreachable", entry.origin+" is this machine, not "+label+".")
				return
			}
			entry.desc, entry.failure = probePeerAddress(ctx, entry.origin)
			if entry.failure == nil && entry.desc["environmentId"] != expected {
				name := rawString(entry.desc, "label")
				entry.failure = peerFailure("unreachable", entry.origin+" answered as another environment, "+name+".")
				entry.failure.value["answeredAs"] = name
			}
		})
	}
	group.Wait()
	var problems []string
	var answered any
	for _, entry := range matches {
		if entry.failure != nil {
			problems = append(problems, entry.failure.Error())
			if answered == nil {
				answered = entry.failure.value["answeredAs"]
			}
			continue
		}
		if selected.descriptor == nil {
			selected.descriptor = entry.desc
		}
		if !slices.Contains(selected.origins, entry.origin) {
			selected.origins = append(selected.origins, entry.origin)
		}
	}
	if selected.descriptor == nil {
		fail := peerFailure("unreachable", "This environment could not reach "+label+": "+strings.Join(problems, " "))
		if answered != nil {
			fail.value["answeredAs"] = answered
		}
		return selected, fail
	}
	return selected, nil
}
