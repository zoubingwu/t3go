package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

const codexHubBase = "https://chatgpt.com/backend-api/wham"
const codexHubCredits = codexHubBase + "/rate-limit-reset-credits"

var creditNamespace = uuid.MustParse("6f1c2a9e-2d4b-4c1e-9a7f-3b8d5e0c1a42")
var managementPanel = regexp.MustCompile(`(?i)(/management\.html)?/?$`)
var hubHTTP = http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	if req.URL.Scheme != via[0].URL.Scheme || req.URL.Host != via[0].URL.Host {
		req.Header.Del("Authorization")
	}
	return nil
}}

type quotaHub struct{ address, key string }

func usageSourceError(detail string) error {
	return &rpcFailure{object{"_tag": "UsageLimitSourceError", "detail": detail}}
}
func hubShapeError() error {
	return usageSourceError("The hub returned an unexpected reset-credit response.")
}

func hubReadError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return usageSourceError("The hub did not answer within 15 seconds.")
	}
	switch code := peerConnectionCode(err); code {
	case "":
		return usageSourceError("The hub management request failed.")
	case "DEPTH_ZERO_SELF_SIGNED_CERT", "SELF_SIGNED_CERT_IN_CHAIN", "UNABLE_TO_GET_ISSUER_CERT_LOCALLY", "UNABLE_TO_VERIFY_LEAF_SIGNATURE":
		return usageSourceError("The hub's TLS certificate is not trusted (" + code + "). If it comes from a private CA, add that CA to NODE_EXTRA_CA_CERTS.")
	default:
		return usageSourceError("The hub request failed (" + code + ").")
	}
}

func (h quotaHub) management(ctx context.Context, path string, body object) (any, error) {
	base, err := url.Parse(h.address)
	if err != nil || !base.IsAbs() {
		return nil, usageSourceError("The hub URL is not valid.")
	}
	base.RawPath = managementPanel.ReplaceAllString(base.EscapedPath(), "/")
	base.Path, _ = url.PathUnescape(base.RawPath)
	dest, err := base.Parse("v0/management/" + path)
	if err != nil {
		return nil, usageSourceError("The hub URL is not valid.")
	}
	method := http.MethodGet
	var data io.Reader
	if body != nil {
		method = http.MethodPost
		data = strings.NewReader(jsonValue(body))
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, dest.String(), data)
	if err != nil || dest.User != nil {
		return nil, usageSourceError("The hub management request failed.")
	}
	req.Header.Set("Authorization", "Bearer "+h.key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hubHTTP.Do(req)
	if err != nil {
		return nil, hubReadError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, usageSourceError(fmt.Sprintf("The hub answered with HTTP %d.", resp.StatusCode))
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, hubReadError(err)
	}
	var value any
	if json.Unmarshal(bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf}), &value) != nil {
		return nil, usageSourceError("The hub management request failed.")
	}
	return value, nil
}

func (h quotaHub) accounts(ctx context.Context) ([]object, error) {
	res, err := h.management(ctx, "auth-files", nil)
	if err != nil {
		return nil, err
	}
	decoded, ok := decodeStoredShape(storageContracts.Roots["CliproxyAuthFiles"], res, "")
	if !ok {
		return nil, hubShapeError()
	}
	return providerRows(asObject(decoded)["files"]), nil
}

func hubCodexHeaders(account object) object {
	headers := object{"Authorization": "Bearer $TOKEN$", "Content-Type": "application/json", "OpenAI-Beta": "codex-1", "Originator": "Codex Desktop"}
	if workspace := rawString(asObject(account["id_token"]), "chatgpt_account_id"); workspace != "" {
		headers["Chatgpt-Account-Id"] = workspace
	}
	return headers
}

func (h quotaHub) apiCall(ctx context.Context, account, headers object, address string, body any) (string, error) {
	payload := object{"auth_index": account["auth_index"], "header": headers, "url": address, "method": "GET"}
	if body != nil {
		payload["method"] = "POST"
		payload["data"] = jsonValue(body)
	}
	res, err := h.management(ctx, "api-call", payload)
	if err != nil {
		return "", err
	}
	v, ok := decodeStoredShape(storageContracts.Roots["CliproxyApiResponse"], res, "")
	if !ok {
		return "", hubShapeError()
	}
	response := asObject(v)
	code := response["status_code"].(float64)
	if code < 200 || code >= 300 {
		return "", usageSourceError(fmt.Sprintf("The provider refused the hub request (HTTP %s).", jsJSON(code)))
	}
	return rawString(response, "body"), nil
}

func (h quotaHub) redeem(ctx context.Context, accountID, credit string) (object, error) {
	accounts, err := h.accounts(ctx)
	if err != nil {
		return nil, err
	}
	var account object
	for _, row := range accounts {
		if row["id"] == accountID {
			account = row
			break
		}
	}
	if account["provider"] != "codex" || account["disabled"] == true {
		return nil, usageSourceError("The Codex hub account is missing or disabled.")
	}
	identity, ok := asObject(account["id_token"])["chatgpt_account_id"].(string)
	if !ok {
		identity = accountID
	}
	requestID := uuid.NewSHA1(creditNamespace, []byte(identity+":"+credit))
	// Keep the JSON order used by the hub API's nested data string.
	data := struct {
		Request string `json:"redeem_request_id"`
		Credit  string `json:"credit_id"`
	}{requestID.String(), credit}
	body, err := h.apiCall(ctx, account, hubCodexHeaders(account), codexHubCredits+"/consume", data)
	if err != nil {
		return nil, err
	}
	var reply struct{ Code string }
	if json.Unmarshal([]byte(body), &reply) != nil {
		return nil, hubShapeError()
	}
	outcome := map[string]string{"reset": "reset", "nothing_to_reset": "nothingToReset", "no_credit": "noCredit", "already_redeemed": "alreadyRedeemed"}[reply.Code]
	if outcome == "" {
		return nil, hubShapeError()
	}
	result := object{"outcome": outcome}
	if outcome == "reset" || outcome == "alreadyRedeemed" {
		if _, err = h.management(ctx, "reset-quota", object{"auth_index": account["auth_index"]}); err != nil {
			result["warning"] = "Credit redeemed, but the hub cooldown could not be cleared. Routing may resume after its cooldown expires."
		}
	}
	return result, nil
}

func (s *Server) consumeHubCredit(ctx context.Context, input object) (object, error) {
	select {
	case s.hubRefresh <- struct{}{}:
		defer func() { <-s.hubRefresh }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	id := str(input, "sourceId")
	settings, err := s.runtimeSettings()
	if err != nil {
		return nil, usageSourceError("Could not read hub settings.")
	}
	cfg := asObject(asObject(settings["usageLimitSources"])[id])
	if cfg["enabled"] == false || cfg["kind"] != "cliproxy" {
		return nil, usageSourceError("The usage limit source is missing or disabled.")
	}
	h := quotaHub{address: str(cfg, "url"), key: rawString(cfg, "managementKey")}
	if ref := asObject(cfg["managementKey"]); ref != nil {
		h.key = s.secrets.read(ctx, asObject(settings["secretProviders"]), ref, false)
		if h.key == "" {
			return nil, usageSourceError("Could not read the management key from its secret provider.")
		}
	}
	if h.key == secretMarker {
		raw, err := s.readSlot("usage-limit-source-" + slotPart(id))
		if err != nil {
			return nil, usageSourceError("Could not read hub settings.")
		}
		h.key = string(raw)
	}
	if h.key == "" {
		return nil, usageSourceError("No management key configured.")
	}
	return h.redeem(ctx, str(input, "accountId"), str(input, "creditId"))
}
