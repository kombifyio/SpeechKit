//go:build linux

package middleware

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestVoiceKnowledgeSignature(t *testing.T) {
	id := Identity{UserID: "owner", OrgID: "org"}
	proof := voiceKnowledgeProof{Version: 1, Kind: "voice-knowledge", Subject: id.UserID, OrgID: id.OrgID, ExpiresAt: time.Now().Unix() + 60, Briefing: "brief", Keyterms: []string{"term", strings.Repeat("ü", 48)}, WikiEndpoint: "https://example.com/wiki"}
	raw, err := json.Marshal(proof)
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, []byte("secret"))
	_, _ = mac.Write([]byte("speechkit-voice-knowledge-v1\n" + encoded))
	request := httptest.NewRequest(http.MethodPost, "/", nil)
	request.Header.Set("X-Edge-Voice-Knowledge-Context", encoded)
	request.Header.Set("X-Edge-Voice-Knowledge-Hmac", hex.EncodeToString(mac.Sum(nil)))
	binding, present, err := verifiedVoiceAgentBindingFromRequest(request, id, "secret")
	if err != nil || !present || binding.KnowledgeBriefing != proof.Briefing {
		t.Fatalf("valid proof rejected: %v", err)
	}
	request.Header.Set("X-Edge-Voice-Knowledge-Context", encoded+"A")
	if binding, present, err := verifiedVoiceAgentBindingFromRequest(request, id, "secret"); err != nil || present || binding.KnowledgeBriefing != "" || len(binding.KnowledgeKeyterms) != 0 {
		t.Fatalf("a tampered proof must be ignored without refusing the request: %v", err)
	}
}

func TestVerifiedVoiceAgentBindingCanonicalCompanionPair(t *testing.T) {
	id := Identity{UserID: "auth0|owner", OrgID: "org_test"}
	for _, change := range []string{"current", "target", "endpoint", "foreign", "query", "unsigned", "chat"} {
		t.Run(change, func(t *testing.T) {
			target, endpoint := "workbench-orchestrator", "https://api.kombify.io/a2a/agents/kombify-ai"
			if change == "target" {
				target = "other-agent"
			}
			if change == "endpoint" {
				endpoint = "https://api.kombify.io/a2a/agents/other-agent"
			}
			if change == "foreign" {
				endpoint = "https://foreign.example/a2a/agents/kombify-ai"
			}
			if change == "query" {
				endpoint += "?target=other-agent"
			}
			request := httptest.NewRequest(http.MethodPost, "/v1/voiceagent/sessions", nil)
			signAgentBinding(request, "edge-secret", id, target, endpoint, "lease-token")
			if change == "unsigned" {
				request.Header.Set(VoiceAgentHMACHeader, "not-a-signature")
			}
			if change == "chat" {
				// The delegation is signed for one chat; another chat is never admitted with it.
				request.Header.Set(VoiceAgentChatHeader, "chat-other")
			}
			binding, present, err := verifiedVoiceAgentBindingFromRequest(request, id, "edge-secret")
			if !present || (err == nil) != (change == "current") {
				t.Fatalf("unexpected binding: %v %v", present, err)
			}
			if change == "current" && (binding.TargetAgentID != target || binding.Endpoint != endpoint || binding.AISessionID != "chat-1") {
				t.Fatal("signed pair replaced")
			}
		})
	}
}

// An edge that does not sign the chat yet still issues a valid binding (its session keeps the mint delegation);
// a chat without its proof, a proof without a chat and a proof for another chat or lease are refused.
func TestVerifiedVoiceAgentBindingChatProofIsOptionalButBound(t *testing.T) {
	id := Identity{UserID: "auth0|owner", OrgID: "org_test"}
	target, endpoint := "workbench-orchestrator", "https://api.kombify.io/a2a/agents/kombify-ai"
	for name, mutate := range map[string]func(*http.Request){
		"no chat":      func(r *http.Request) { r.Header.Del(VoiceAgentChatHeader); r.Header.Del(VoiceAgentChatHMACHeader) },
		"chat only":    func(r *http.Request) { r.Header.Del(VoiceAgentChatHMACHeader) },
		"proof only":   func(r *http.Request) { r.Header.Del(VoiceAgentChatHeader) },
		"other chat":   func(r *http.Request) { r.Header.Set(VoiceAgentChatHeader, "chat-2") },
		"other lease":  func(r *http.Request) { signChat(r, "edge-secret", id, target, "other-lease", "chat-1") },
		"forged proof": func(r *http.Request) { signChat(r, "other-secret", id, target, "lease-token", "chat-1") },
	} {
		t.Run(name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/v1/voiceagent/sessions", nil)
			signAgentBinding(request, "edge-secret", id, target, endpoint, "lease-token")
			mutate(request)
			binding, present, err := verifiedVoiceAgentBindingFromRequest(request, id, "edge-secret")
			if name == "no chat" {
				if err != nil || !present || binding.TargetAgentID != target || binding.AISessionID != "" {
					t.Fatalf("binding without a chat refused or mis-read: %+v present=%v err=%v", binding, present, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("%s admitted", name)
			}
		})
	}
}

func TestVerifiedVoiceAgentBindingRequiresCompleteValidEdgeDecision(t *testing.T) {
	id := Identity{UserID: "auth0|owner", OrgID: "org_test"}
	endpoint := "https://api.kombify.io/a2a/agents/kombify-ai"
	request := httptest.NewRequest("POST", "/v1/voiceagent/sessions", nil)
	signAgentBinding(request, "edge-secret", id, "kombify-ai", endpoint, "lease-token")

	binding, present, err := verifiedVoiceAgentBindingFromRequest(request, id, "edge-secret")
	if err != nil || !present || binding.TargetAgentID != "kombify-ai" || binding.Lease != "lease-token" {
		t.Fatalf("valid binding rejected: binding=%+v present=%v err=%v", binding, present, err)
	}

	request.Header.Set(VoiceAgentTargetHeader, "other-agent")
	if _, _, err := verifiedVoiceAgentBindingFromRequest(request, id, "edge-secret"); err == nil {
		t.Fatal("tampered target must fail closed")
	}
}

// A signed owner-instance handle may reach only its exact canonical path.
func TestAuthOwnedInstanceVoiceBindingPreservesExactSignedHandle(t *testing.T) {
	t.Setenv("TEST_EDGE_SECRET", "edge-secret")
	for _, change := range []string{"current", "handle", "target", "endpoint", "missing", "expired"} {
		t.Run(change, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/v1/voiceagent/sessions", nil)
			signEdgeHeaders(t, request, "edge-secret")
			id := Identity{UserID: "user-42", OrgID: "org-kombify"}
			target, endpoint, handle := "instance:owned-uuid", "https://api.kombify.io/a2a/instances/owned-uuid", "v1.captured.current-signature"
			expiry := strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)
			if change == "expired" {
				expiry = "1"
			}
			request.Header.Set(VoiceAgentTargetHeader, target)
			request.Header.Set(VoiceAgentEndpointHeader, endpoint)
			request.Header.Set(VoiceAgentLeaseHeader, "current-voice-lease")
			request.Header.Set(VoiceAgentCredentialExpiresAtHeader, expiry)
			request.Header.Set(VoiceAgentInstanceAuthHeader, handle)
			signChat(request, "edge-secret", id, target, "current-voice-lease", "chat-1")
			mac := hmac.New(sha256.New, []byte("edge-secret"))
			_, _ = mac.Write([]byte(strings.Join([]string{id.UserID, id.OrgID, target, endpoint, "current-voice-lease", expiry, handle}, "\n")))
			request.Header.Set(VoiceAgentHMACHeader, hex.EncodeToString(mac.Sum(nil)))
			switch change {
			case "handle":
				request.Header.Set(VoiceAgentInstanceAuthHeader, "v1.neighbor.signature")
			case "target":
				request.Header.Set(VoiceAgentTargetHeader, "instance:neighbor-uuid")
			case "endpoint":
				request.Header.Set(VoiceAgentEndpointHeader, "https://api.kombify.io/a2a/agents/owned-uuid")
			case "missing":
				request.Header.Del(VoiceAgentInstanceAuthHeader)
			}
			served := false
			handler := Auth(AuthOptions{Mode: "edge_hmac", EdgeReplay: LocalEdgeReplay(), EdgeSecretEnv: "TEST_EDGE_SECRET"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				served = true
				binding := VoiceAgentBindingFromContext(r.Context())
				if binding.InstanceAuth != handle || binding.Endpoint != endpoint || binding.TargetAgentID != target {
					t.Fatal("Signed instance handoff was replaced")
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if served != (change == "current") || (change != "current" && response.Code != http.StatusUnauthorized) {
				t.Fatal("Unexpected instance authorization effect", served, response.Code)
			}
		})
	}
}

func TestAuthVoiceAgentCredentialExpiryIsAuthenticated(t *testing.T) {
	t.Setenv("TEST_EDGE_SECRET", "edge-secret")
	validExpiry := strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)
	for _, tc := range []struct {
		name              string
		signed, presented string
		allowed           bool
	}{
		// The signed expiry is required: a binding without it is incomplete.
		{name: "absent"},
		{name: "issuer expiry", signed: validExpiry, presented: validExpiry, allowed: true},
		{name: "tampered", signed: validExpiry, presented: validExpiry + "0"},
		{name: "unsigned", presented: validExpiry},
		{name: "removed", signed: validExpiry},
		{name: "expired", signed: "1", presented: "1"},
		{name: "noncanonical", signed: "0" + validExpiry, presented: "0" + validExpiry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/v1/voiceagent/sessions", nil)
			signEdgeHeaders(t, request, "edge-secret")
			id := Identity{UserID: "user-42", OrgID: "org-kombify"}
			endpoint := "https://api.kombify.io/a2a/agents/kombify-ai"
			request.Header.Set(VoiceAgentTargetHeader, "kombify-ai")
			request.Header.Set(VoiceAgentEndpointHeader, endpoint)
			request.Header.Set(VoiceAgentLeaseHeader, "lease-token")
			signChat(request, "edge-secret", id, "kombify-ai", "lease-token", "chat-1")
			payload := id.UserID + "\n" + id.OrgID + "\nkombify-ai\n" + endpoint + "\nlease-token\n" + tc.signed
			mac := hmac.New(sha256.New, []byte("edge-secret"))
			_, _ = mac.Write([]byte(payload))
			request.Header.Set(VoiceAgentHMACHeader, hex.EncodeToString(mac.Sum(nil)))
			if tc.presented != "" {
				request.Header.Set(VoiceAgentCredentialExpiresAtHeader, tc.presented)
			}
			served := false
			handler := Auth(AuthOptions{Mode: "edge_hmac", EdgeReplay: LocalEdgeReplay(), EdgeSecretEnv: "TEST_EDGE_SECRET"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				served = true
				binding := VoiceAgentBindingFromContext(r.Context())
				if tc.presented != "" && strconv.FormatInt(binding.CredentialExpiresAt, 10) != tc.presented {
					t.Fatal("issuer expiry was not attached to the authenticated session binding")
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			if served != tc.allowed || (!tc.allowed && recorder.Code != http.StatusUnauthorized) {
				t.Fatalf("request authorization: served=%v status=%d", served, recorder.Code)
			}
		})
	}
}

// signChat sets the chat proof the Gateway signs beside an agent binding, bound to its lease.
func signChat(request *http.Request, secret string, id Identity, target, lease, chat string) {
	request.Header.Set(VoiceAgentChatHeader, chat)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(strings.Join([]string{"speechkit-voice-agent-chat-v1", id.UserID, id.OrgID, target, lease, chat}, "\n")))
	request.Header.Set(VoiceAgentChatHMACHeader, hex.EncodeToString(mac.Sum(nil)))
}

// signAgentBinding sets a registered-agent binding the way the Gateway signs it: subject, org, target,
// endpoint, lease and credential expiry, plus the chat in its own proof.
func signAgentBinding(request *http.Request, secret string, id Identity, target, endpoint, lease string) {
	expiry := strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)
	request.Header.Set(VoiceAgentTargetHeader, target)
	request.Header.Set(VoiceAgentEndpointHeader, endpoint)
	request.Header.Set(VoiceAgentLeaseHeader, lease)
	request.Header.Set(VoiceAgentCredentialExpiresAtHeader, expiry)
	signChat(request, secret, id, target, lease, "chat-1")
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(strings.Join([]string{id.UserID, id.OrgID, target, endpoint, lease, expiry}, "\n")))
	request.Header.Set(VoiceAgentHMACHeader, hex.EncodeToString(mac.Sum(nil)))
}

// Sensitive admission boundary: an altered consent snapshot cannot become a
// retained native grant through otherwise valid edge authentication.
func TestAuthVoiceConsentSnapshotRequiresBoundSignature(t *testing.T) {
	t.Setenv("TEST_EDGE_SECRET", "edge-secret")
	for _, field := range []string{"valid", "cloud", "recording", "stamp", "owner", "lease"} {
		t.Run(field, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/v1/voiceagent/sessions", nil)
			signEdgeHeaders(t, request, "edge-secret")
			id := Identity{UserID: "user-42", OrgID: "org-kombify"}
			expiry := strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)
			stamp := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
			target, endpoint, lease := "registered-agent", "https://api.kombify.io/a2a/agents/registered-agent", "bound-lease"
			request.Header.Set(VoiceAgentTargetHeader, target)
			request.Header.Set(VoiceAgentEndpointHeader, endpoint)
			request.Header.Set(VoiceAgentLeaseHeader, lease)
			request.Header.Set(VoiceAgentCredentialExpiresAtHeader, expiry)
			signChat(request, "edge-secret", id, target, lease, "chat-1")
			sign := func(payload string) string {
				mac := hmac.New(sha256.New, []byte("edge-secret"))
				_, _ = mac.Write([]byte(payload))
				return hex.EncodeToString(mac.Sum(nil))
			}
			request.Header.Set(VoiceAgentHMACHeader, sign(strings.Join([]string{id.UserID, id.OrgID, target, endpoint, lease, expiry}, "\n")))
			request.Header.Set("X-Edge-Voice-Consent-Cloud-Processing", "1")
			request.Header.Set("X-Edge-Voice-Consent-Voice-Agent-Recording", "1")
			request.Header.Set("X-Edge-Voice-Consent-Voice-Agent-Recording-Updated-At", stamp)
			signedOwner, signedLease := id.UserID, lease
			if field == "owner" {
				signedOwner = "other-owner"
			}
			if field == "lease" {
				signedLease = "other-lease"
			}
			request.Header.Set("X-Edge-Voice-Consent-Hmac", sign(strings.Join([]string{signedOwner, id.OrgID, target, signedLease, expiry, "1", "1", stamp}, "\n")))
			switch field {
			case "cloud":
				request.Header.Set("X-Edge-Voice-Consent-Cloud-Processing", "0")
			case "recording":
				request.Header.Set("X-Edge-Voice-Consent-Voice-Agent-Recording", "0")
			case "stamp":
				request.Header.Set("X-Edge-Voice-Consent-Voice-Agent-Recording-Updated-At", time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano))
			}
			served := false
			handler := Auth(AuthOptions{Mode: "edge_hmac", EdgeReplay: LocalEdgeReplay(), EdgeSecretEnv: "TEST_EDGE_SECRET"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				served = true
				binding := VoiceAgentBindingFromContext(r.Context())
				if !binding.ConsentVerified || !binding.CloudProcessing || !binding.VoiceAgentRecording || binding.VoiceAgentRecordingUpdatedAt != stamp {
					t.Error("trusted snapshot was not retained")
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			if served != (field == "valid") || (field != "valid" && recorder.Code != http.StatusUnauthorized) {
				t.Fatalf("tampered consent admitted: served=%v status=%d", served, recorder.Code)
			}
		})
	}
}

// modeBindingPair signs a platform-mode binding the way the Gateway does.
func modeBindingPair(t *testing.T, secret string, mutate func(map[string]any)) (string, string) {
	t.Helper()
	proof := map[string]any{"version": 1, "kind": "platform-mode", "admission": "plain", "subject": "auth0|owner", "orgId": "org_test", "sessionNonce": "nonce-1",
		"reservationId": "res-1", "expiresAt": time.Now().Add(time.Hour).Unix(), "endpoint": "https://api.kombify.io/v1/ai/responses"}
	if mutate != nil {
		mutate(proof)
	}
	raw, err := json.Marshal(proof)
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("speechkit-voice-mode-v1\n" + encoded))
	return encoded, hex.EncodeToString(mac.Sum(nil))
}

// The platform-mode binding proves a Gateway-admitted session of exactly this owner: a forged signature,
// another owner or org, an expired or route-shifted proof, withdrawn consent and a binding beside an own
// endpoint are all refused, and a valid one is accepted without selecting any model.
func TestVerifiedModeVoiceBindingRefusesForgedOrMismatchedProofs(t *testing.T) {
	id := Identity{UserID: "auth0|owner", OrgID: "org_test"}
	cases := map[string]func(map[string]any){
		"owner":       func(p map[string]any) { p["subject"] = "auth0|other" },
		"org":         func(p map[string]any) { p["orgId"] = "org_other" },
		"expired":     func(p map[string]any) { p["expiresAt"] = time.Now().Add(-time.Minute).Unix() },
		"kind":        func(p map[string]any) { p["kind"] = "direct-endpoint" },
		"nonce":       func(p map[string]any) { p["sessionNonce"] = "" },
		"endpoint":    func(p map[string]any) { p["endpoint"] = "https://api.kombify.io/v1/ai/models" },
		"foreign":     func(p map[string]any) { p["endpoint"] = "https://foreign.example/v1/ai/responses" },
		"query":       func(p map[string]any) { p["endpoint"] = "https://api.kombify.io/v1/ai/responses?model=x" },
		"admission":   func(p map[string]any) { p["admission"] = "anything" },
		"reservation": func(p map[string]any) { p["reservationId"] = "" },
		"registered without agent": func(p map[string]any) {
			p["admission"], p["consent"] = "registered", map[string]any{"cloud_processing": true}
		},
		"recording": func(p map[string]any) {
			p["consent"] = map[string]any{"cloud_processing": false, "voice_agent_recording": true, "voice_agent_recording_updated_at": "2999-01-01T00:00:00Z"}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			encoded, signature := modeBindingPair(t, "edge-secret", mutate)
			request := httptest.NewRequest(http.MethodPost, "/v1/voiceagent/sessions", nil)
			request.Header.Set(ModeVoiceBindingHeader, encoded)
			request.Header.Set(ModeVoiceHMACHeader, signature)
			if _, present, err := verifiedVoiceAgentBindingFromRequest(request, id, "edge-secret"); err == nil || !present {
				t.Fatalf("%s binding must fail closed: present=%v err=%v", name, present, err)
			}
		})
	}
	encoded, signature := modeBindingPair(t, "edge-secret", nil)
	for name, secret := range map[string]string{"forged": "other-secret"} {
		t.Run(name, func(t *testing.T) {
			forged, forgedSignature := modeBindingPair(t, secret, nil)
			request := httptest.NewRequest(http.MethodPost, "/v1/voiceagent/sessions", nil)
			request.Header.Set(ModeVoiceBindingHeader, forged)
			request.Header.Set(ModeVoiceHMACHeader, forgedSignature)
			if _, _, err := verifiedVoiceAgentBindingFromRequest(request, id, "edge-secret"); err == nil {
				t.Fatal("a binding signed with another secret must be refused")
			}
		})
	}
	t.Run("unsigned", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodPost, "/v1/voiceagent/sessions", nil)
		request.Header.Set(ModeVoiceBindingHeader, encoded)
		if _, _, err := verifiedVoiceAgentBindingFromRequest(request, id, "edge-secret"); err == nil {
			t.Fatal("a binding without its signature must be refused")
		}
	})
	t.Run("beside own endpoint", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodPost, "/v1/voiceagent/sessions", nil)
		request.Header.Set("X-Edge-Voice-Endpoint-Binding", "x")
		request.Header.Set("X-Edge-Voice-Endpoint-Hmac", "x")
		request.Header.Set(ModeVoiceBindingHeader, encoded)
		request.Header.Set(ModeVoiceHMACHeader, signature)
		if _, _, err := verifiedVoiceAgentBindingFromRequest(request, id, "edge-secret"); err == nil {
			t.Fatal("a mode binding must never accompany an own-endpoint binding")
		}
	})
	t.Run("plain beside an agent binding", func(t *testing.T) {
		target, agentEndpoint := "workbench-orchestrator", "https://api.kombify.io/a2a/agents/kombify-ai"
		request := httptest.NewRequest(http.MethodPost, "/v1/voiceagent/sessions", nil)
		signAgentBinding(request, "edge-secret", id, target, agentEndpoint, "lease-token")
		request.Header.Set(ModeVoiceBindingHeader, encoded)
		request.Header.Set(ModeVoiceHMACHeader, signature)
		if _, _, err := verifiedVoiceAgentBindingFromRequest(request, id, "edge-secret"); err == nil {
			t.Fatal("a plain admission must not accompany a registered agent binding")
		}
	})
	// A registered session's renewal re-issues its delegation: the renewed mode binding arrives with a renewed,
	// signed agent binding, on the renewal exactly as on the mint. A registered mode binding alone passes only on
	// the renewal path (the handler refuses it for a session holding a renewable delegation), never at mint.
	t.Run("registered renewal carries its agent binding", func(t *testing.T) {
		registered, registeredSignature := modeBindingPair(t, "edge-secret", func(p map[string]any) {
			p["admission"], p["consent"] = "registered", map[string]any{"cloud_processing": true}
		})
		target, agentEndpoint := "workbench-orchestrator", "https://api.kombify.io/a2a/agents/kombify-ai"
		for _, path := range []string{"/v1/voiceagent/sessions/s-1/renew", "/v1/voiceagent/sessions"} {
			alone := httptest.NewRequest(http.MethodPost, path, nil)
			alone.Header.Set(ModeVoiceBindingHeader, registered)
			alone.Header.Set(ModeVoiceHMACHeader, registeredSignature)
			if _, _, err := verifiedVoiceAgentBindingFromRequest(alone, id, "edge-secret"); (err == nil) != strings.HasSuffix(path, "/renew") {
				t.Fatalf("%s: registered mode binding without an agent binding: err=%v", path, err)
			}
			request := httptest.NewRequest(http.MethodPost, path, nil)
			signAgentBinding(request, "edge-secret", id, target, agentEndpoint, "renewed-lease")
			request.Header.Set(ModeVoiceBindingHeader, registered)
			request.Header.Set(ModeVoiceHMACHeader, registeredSignature)
			binding, present, err := verifiedVoiceAgentBindingFromRequest(request, id, "edge-secret")
			if err != nil || !present || binding.ModeAdmission != "registered" || binding.TargetAgentID != target || binding.Lease != "renewed-lease" || binding.AISessionID != "chat-1" {
				t.Fatalf("%s: registered binding refused or mis-read: %+v present=%v err=%v", path, binding, present, err)
			}
		}
	})
	// A registered session renews with its mode binding and budget alone; the agent binding stays with the
	// session (the renewal handler checks nonce and admission). The same pair is still refused at mint.
	t.Run("registered renewal without agent binding", func(t *testing.T) {
		registered, registeredSignature := modeBindingPair(t, "edge-secret", func(p map[string]any) {
			p["admission"], p["consent"] = "registered", map[string]any{"cloud_processing": true}
		})
		for target, admitted := range map[string]bool{
			"POST /v1/voiceagent/sessions/s-1/renew": true, "POST /api/v1/voiceagent/sessions/s-1/renew": true,
			"POST /v1/voiceagent/sessions": false, "POST /v1/voiceagent/sessions/s-1/ws": false, "POST /v1/voiceagent/sessions//renew": false,
			"GET /v1/voiceagent/sessions/s-1/renew": false, "POST /v1/voiceagent/sessions/s-1%2Fx/renew": false,
		} {
			method, path, _ := strings.Cut(target, " ")
			request := httptest.NewRequest(method, path, nil)
			request.Header.Set(ModeVoiceBindingHeader, registered)
			request.Header.Set(ModeVoiceHMACHeader, registeredSignature)
			binding, present, err := verifiedVoiceAgentBindingFromRequest(request, id, "edge-secret")
			if admitted && (err != nil || !present || binding.ModeAdmission != "registered" || binding.TargetAgentID != "") {
				t.Fatalf("%s: registered renewal refused: present=%v err=%v", path, present, err)
			}
			if !admitted && err == nil {
				t.Fatalf("%s: registered binding without an agent admitted outside a renewal", path)
			}
		}
	})
	t.Run("valid", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodPost, "/v1/voiceagent/sessions", nil)
		request.Header.Set(ModeVoiceBindingHeader, encoded)
		request.Header.Set(ModeVoiceHMACHeader, signature)
		binding, present, err := verifiedVoiceAgentBindingFromRequest(request, id, "edge-secret")
		if err != nil || !present || binding.ModeBinding != encoded || binding.ModeSignature != signature || binding.TargetAgentID != "" ||
			binding.ModeEndpoint != "https://api.kombify.io/v1/ai/responses" || binding.ModeAdmission != "plain" || binding.ModeReservationID != "res-1" ||
			binding.CredentialExpiresAt != binding.ModeExpiresAt {
			t.Fatalf("valid mode binding rejected or mis-read: %+v present=%v err=%v", binding, present, err)
		}
	})
}
