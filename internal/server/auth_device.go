package server

import (
	"net/http"
	"time"
)

const approveDevicePath = "/api/auth/connect-devices/approve"
const revokeDevicePath = "/api/auth/connect-devices/revoke"

func (s *Server) deviceAccess(w http.ResponseWriter, r *http.Request) {
	_, body, ok := s.accessRequest(w, r)
	if !ok {
		return
	}
	revoke := r.URL.Path == revokeDevicePath
	field, result, reason, span := "pairingLinkId", "approved", "connect_device_approve_failed", "http.environment.auth.approveConnectDevice"
	if revoke {
		field, result, reason, span = "proofKeyThumbprint", "revoked", "connect_device_revoke_failed", "http.environment.auth.revokeConnectDevice"
	}
	value := rawString(body, field)
	started := time.Now()
	var changed bool
	var err error
	if revoke {
		changed, err = s.revokeDevice(r.Context(), value)
	} else {
		changed, err = s.approveDevice(r.Context(), value)
	}
	if err != nil {
		response(w, 500, object{"_tag": "EnvironmentInternalError", "code": "internal_error", "reason": reason, "traceId": s.trace.span(span, started, true, s.traceRPC, object{})})
		return
	}
	response(w, 200, object{result: changed})
}
