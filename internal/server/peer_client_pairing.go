package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

var peerHTTPErrorTags = map[int]string{
	http.StatusUnauthorized:        "EnvironmentHttpUnauthorizedError",
	http.StatusForbidden:           "EnvironmentHttpForbiddenError",
	http.StatusInternalServerError: "EnvironmentHttpInternalServerError",
}

const peerClientPairingPath = "/api/peer-link/client-pairing"
const linkedEnvironmentsOff = "Linked environments is off on this machine. Turn it on in Settings → Labs."

func (s *Server) issuePeerPairing(w http.ResponseWriter, r *http.Request) {
	var raw any
	if readSingleJSON(w, r, &raw) != nil {
		w.WriteHeader(400)
		return
	}
	v, ok := decodeStoredShape(storageContracts.Roots["PeerLinkClientPairingRequest"], raw, "")
	if !ok {
		w.WriteHeader(400)
		return
	}
	noStore(w)
	fail := func(status int, msg string) {
		tag := peerHTTPErrorTags[status]
		response(w, status, object{"_tag": tag, "message": msg})
	}
	if r.Header.Values("Origin") != nil {
		fail(403, "This route does not accept browser requests.")
		return
	}
	caller, _, err := s.mcpClientSession(r, mcpBearer(r))
	if errors.Is(err, invalidGrant) {
		fail(401, "Only a linked environment's session is accepted here.")
		return
	}
	if err != nil {
		fail(500, "The session could not be checked.")
		return
	}
	if !s.linksEnabled() {
		fail(403, linkedEnvironmentsOff)
		return
	}
	ceiling := ""
	if s.policy != nil {
		ceiling = rawString(asObject(s.policy.data["limits"]), "maxRuntimeMode")
	}
	if caller.Peer != 1 || caller.Ceiling != "full-access" || !slices.Contains(caller.Scopes, "orchestration:operate") || (ceiling != "" && ceiling != "full-access") {
		fail(403, "Only a full-access link may pair a client here.")
		return
	}
	req := asObject(v)
	via := strings.TrimPrefix(caller.label, "T3 Code · ")
	ttl := pairingMillis(3 * 60 * 1000)
	subject := "one-time-token"
	var scopes []string
	var label string
	if link := asObject(req["link"]); link != nil {
		level := rawString(link, "access")
		subject = "mcp-approval:peer-link:" + level
		scopes = accessLevelScopes(level)
		ttl = defaultPairTTL
		label = "Link · via " + via
	} else {
		requested := arrayField(req, "scopes")
		for _, scope := range standard {
			if slices.Contains(requested, any(scope)) {
				scopes = append(scopes, scope)
			}
		}
		if len(scopes) == 0 {
			fail(403, "The client holds no access a pairing could carry.")
			return
		}
		name := []rune(rawString(req, "clientLabel"))
		label = string(name[:min(len(name), 80)]) + " · via " + via
	}
	if !s.policy.allowsClient("remote") {
		fail(403, s.policy.refuse("remote clients", cannotPair).Error())
		return
	}
	issued, err := s.pairing(scopes, subject, label, ttl)
	if err != nil {
		fail(500, "The pairing could not be created.")
		return
	}
	response(w, 200, object{"credential": issued["credential"], "expiresAt": issued["expiresAt"]})
}

func (c *socket) peerPairClientLabel(ctx context.Context) string {
	var label, browser, system string
	err := c.db.QueryRowContext(ctx, "SELECT COALESCE(client_label,''),COALESCE(client_browser,''),COALESCE(client_os,'') FROM auth_sessions WHERE session_id=?", c.session.ID).Scan(&label, &browser, &system)
	if err == nil {
		if label != "" {
			return label
		}
		if browser != "" && system != "" {
			return browser + " on " + system
		}
		if browser != "" {
			return browser
		}
		if system != "" {
			return system
		}
	}
	return "T3 Code client"
}

func (c *socket) requestPeerPairing(ctx context.Context, input object) (object, error) {
	if !c.linksEnabled() {
		return nil, peerFailure("disabled", linkedEnvironmentsOff)
	}
	id := rawString(input, "environmentId")
	links, err := c.readPeerLinks(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(links) == 0 {
		return nil, peerFailure("unknown_link", "This environment is no longer linked to that one.")
	}
	link := links[0]
	if expires, _ := legacyTime(link.ExpiresAt); expires <= time.Now().UnixMilli() {
		return nil, peerFailure("expired", "The link to "+link.Label+" expired. Link it again with a new pairing code from "+link.Label+".")
	}
	result := object{"type": "unsupported", "environmentId": id, "label": link.Label, "urls": link.URLs}
	unsupported := func(reason string) (object, error) { result["reason"] = reason; return result, nil }
	if link.Access != "full-access" {
		return unsupported("link_access")
	}
	if strings.ContainsAny(link.secretName, "/\\\x00") {
		return unsupported("unreachable")
	}
	token, err := os.ReadFile(c.slotPath(link.secretName))
	if err != nil {
		return unsupported("unreachable")
	}
	origin, desc := firstAnsweringPeer(ctx, id, link.URLs, nil)
	if desc == nil {
		return unsupported("unreachable")
	}
	caps := asObject(desc["capabilities"])
	if caps["linkFence"] != true || caps["mcpModeLimitHeader"] != true {
		return unsupported("unreachable")
	}
	if label := rawString(desc, "label"); label != link.Label {
		_, _ = c.db.ExecContext(ctx, "UPDATE peer_environment_links SET label=? WHERE environment_id=?", label, id)
		result["label"] = label
	}
	forLink := input["access"] != nil
	if caps["linkClientPairing"] != true || forLink && caps["linkPairingForLink"] != true {
		return unsupported("version")
	}
	request := object{"clientLabel": c.peerPairClientLabel(ctx), "scopes": c.session.Scopes}
	if forLink {
		request["scopes"] = []string{}
		request["link"] = object{"access": input["access"]}
	}
	u, _ := url.Parse(origin)
	ctx, cancel := context.WithTimeout(ctx, peerAddressTimeout(u.Hostname()))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+peerClientPairingPath, strings.NewReader(jsJSON(request)))
	if err != nil {
		return unsupported("unreachable")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+string(token))
	resp, err := peerHTTP.Do(req)
	if err != nil {
		return unsupported("unreachable")
	}
	defer resp.Body.Close()
	var data object
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return unsupported("unreachable")
	}
	decoded := json.Unmarshal(body, &data) == nil
	if resp.StatusCode != 200 {
		tag := peerHTTPErrorTags[resp.StatusCode]
		if _, ok := data["message"].(string); ok && tag != "" && data["_tag"] == tag {
			return unsupported("refused")
		}
		return unsupported("unreachable")
	}
	issued, ok := decodeStoredShape(storageContracts.Roots["PeerLinkClientPairingCredential"], data, "")
	if !decoded || !ok {
		return unsupported("refused")
	}
	result["type"] = "credential"
	result["credential"] = asObject(issued)["credential"]
	result["expiresAt"] = asObject(issued)["expiresAt"]
	return result, nil
}
