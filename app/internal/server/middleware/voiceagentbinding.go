//go:build linux

package middleware

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/responses"
)

const (
	VoiceAgentTargetHeader              = "X-Edge-Voice-Agent-Target"
	VoiceAgentEndpointHeader            = "X-Edge-Voice-Agent-Endpoint"
	VoiceAgentLeaseHeader               = "X-Edge-Voice-Agent-Lease"
	VoiceAgentHMACHeader                = "X-Edge-Voice-Agent-Hmac"
	VoiceAgentCredentialExpiresAtHeader = "X-Edge-Voice-Agent-Credential-Expires-At"
	VoiceAgentInstanceAuthHeader        = "X-Edge-Voice-Agent-Instance-Auth"
	VoiceAgentChatHeader                = "X-Edge-Voice-Agent-Chat"
	VoiceAgentChatHMACHeader            = "X-Edge-Voice-Agent-Chat-Hmac"
)

var voiceAgentTargetPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$`)
var voiceInstanceTargetPattern = regexp.MustCompile(`^instance:([A-Za-z0-9._:-]{1,128})$`)
var voiceAgentChatPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
var voiceEndpointWorkloadPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)

// VoiceAgentBinding is the authorization decision the Gateway made for one
// registered-agent session. Lease is secret and must never be logged or
// serialized to a client.
type VoiceAgentBinding struct {
	KnowledgeBriefing            string
	KnowledgeKeyterms            []string
	WikiEndpoint                 string
	DefaultSpaceSlug             string
	HomeEndpoint                 string
	NotesEndpoint                string
	TargetAgentID                string
	Endpoint                     string
	Lease                        string
	CredentialExpiresAt          int64
	InstanceAuth                 string
	ConsentVerified              bool
	CloudProcessing              bool
	VoiceAgentRecording          bool
	VoiceAgentRecordingUpdatedAt string
	EndpointBinding              string
	EndpointSignature            string
	RequestDigest                string
	DirectEndpoint               *responses.Context
	// Mode* is the verified platform-mode binding: the Gateway signed that this
	// session's owner opened it and consented to cloud processing, so every
	// think turn may run in the owner's default model mode. It is carried next
	// to a registered agent binding (the plain fallback answers through it) or
	// alone (a plain session). It never selects a model and is never a client field.
	ModeBinding   string
	ModeSignature string
	ModeEndpoint  string
	ModeExpiresAt int64
	// ModeAdmission is how the Gateway admitted the session: "plain" (a signed-in session with no agent, which
	// has never required the stored cloud-processing consent) or "registered" (a Companion session whose
	// stored consent was read and true; its plain fallback uses the mode). It selects the consent boundary the session keeps; it is never a client field.
	ModeAdmission string
	// ModeReservationID is the Cloud budget reservation the binding was minted for; the handler requires it to
	// equal the reservation of the same request.
	ModeReservationID string
	// AISessionID is the chat (AI session) the Gateway signed a registered-agent delegation for. The mint must
	// name the same chat, and a renewal is adopted only for the chat the session holds.
	AISessionID string
}

type voiceAgentBindingCtxKey struct{}

func VoiceAgentBindingFromContext(ctx context.Context) VoiceAgentBinding {
	if binding, ok := ctx.Value(voiceAgentBindingCtxKey{}).(VoiceAgentBinding); ok {
		return binding
	}
	return VoiceAgentBinding{}
}

func InjectVoiceAgentBindingForTest(ctx context.Context, binding VoiceAgentBinding) context.Context {
	return context.WithValue(ctx, voiceAgentBindingCtxKey{}, binding)
}

// ModeVoiceBindingHeader and ModeVoiceHMACHeader carry the Gateway-signed
// platform-mode binding (speechkit-mode-binding.ts).
const (
	ModeVoiceBindingHeader = "X-Edge-Voice-Mode-Binding"
	ModeVoiceHMACHeader    = "X-Edge-Voice-Mode-Hmac"
)

// verifiedVoiceAgentBindingFromRequest returns the registered-agent or own-endpoint
// binding of the request, carrying the verified platform-mode binding when the
// Gateway signed one.
func verifiedVoiceAgentBindingFromRequest(r *http.Request, id Identity, secret string) (VoiceAgentBinding, bool, error) {
	binding, present, err := verifiedAgentOrEndpointBinding(r, id, secret)
	if err != nil {
		return VoiceAgentBinding{}, true, err
	}
	knowledge, err := verifiedVoiceKnowledge(r, id, secret)
	if err != nil {
		// Prompt material and names carry no authority: without a valid proof
		// the session knows less, it is never refused.
		slog.Warn("voice knowledge ignored", "err", err)
		knowledge = voiceKnowledgeProof{}
	}
	binding.KnowledgeBriefing, binding.KnowledgeKeyterms = knowledge.Briefing, knowledge.Keyterms
	binding.WikiEndpoint, binding.DefaultSpaceSlug, binding.HomeEndpoint, binding.NotesEndpoint = knowledge.WikiEndpoint, knowledge.DefaultSpaceSlug, knowledge.HomeEndpoint, knowledge.NotesEndpoint
	encoded, signature := r.Header.Get(ModeVoiceBindingHeader), r.Header.Get(ModeVoiceHMACHeader)
	if encoded == "" && signature == "" {
		return binding, present || knowledge.Version != 0, nil
	}
	mode, err := verifiedModeVoiceBinding(encoded, signature, id, secret)
	if err != nil || binding.DirectEndpoint != nil {
		// An own-endpoint session runs on its own endpoint; a mode binding beside it is never valid.
		return VoiceAgentBinding{}, true, errors.New("invalid platform mode voice binding")
	}
	// The admission kind and the session shape must agree: a plain session has no agent, a registered one has, on
	// its mint and on a renewal that re-issues the delegation. A renewal may also carry the registered mode
	// binding alone (an edge that does not re-delegate yet): the session keeps its delegation, and the renewal
	// handler refuses it for a session that holds a renewable delegation.
	registeredRenewal := mode.Admission == "registered" && !present && isVoiceSessionRenewal(r)
	if !registeredRenewal && (mode.Admission == "plain") != (!present || binding.TargetAgentID == "") {
		return VoiceAgentBinding{}, true, errors.New("invalid platform mode voice binding")
	}
	binding.ModeBinding, binding.ModeSignature, binding.ModeEndpoint, binding.ModeExpiresAt = encoded, signature, mode.Endpoint, mode.ExpiresAt
	binding.ModeAdmission, binding.ModeReservationID = mode.Admission, mode.ReservationID
	if !present {
		binding.CredentialExpiresAt = mode.ExpiresAt
	}
	return binding, true, nil
}

// voiceHomePath is the path of the Gateway route an Assist turn runs a direct home command through.
const voiceHomePath = "/v1/speechkit/voiceagent/home"

type voiceKnowledgeProof struct {
	Version          int      `json:"version"`
	Kind             string   `json:"kind"`
	Subject          string   `json:"subject"`
	OrgID            string   `json:"orgId"`
	ExpiresAt        int64    `json:"expiresAt"`
	Briefing         string   `json:"briefing"`
	Keyterms         []string `json:"keyterms"`
	WikiEndpoint     string   `json:"wikiEndpoint"`
	DefaultSpaceSlug string   `json:"defaultSpaceSlug"`
	HomeEndpoint     string   `json:"homeEndpoint"`
	NotesEndpoint    string   `json:"notesEndpoint"`
}

func verifiedVoiceKnowledge(r *http.Request, id Identity, secret string) (voiceKnowledgeProof, error) {
	var proof voiceKnowledgeProof
	encoded := r.Header.Get("X-Edge-Voice-Knowledge-Context")
	signature := r.Header.Get("X-Edge-Voice-Knowledge-Hmac")
	if encoded == "" && signature == "" {
		return proof, nil
	}
	deny := errors.New("invalid voice knowledge binding")
	if encoded == "" || len(encoded) > 16384 || secret == "" || len(signature) != sha256.Size*2 || signature != strings.ToLower(signature) {
		return proof, deny
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("speechkit-voice-knowledge-v1\n" + encoded))
	sig, err := hex.DecodeString(signature)
	if err != nil || !hmac.Equal(sig, mac.Sum(nil)) {
		return proof, deny
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || !utf8.Valid(raw) || json.Unmarshal(raw, &proof) != nil || proof.Version != 1 || proof.Kind != "voice-knowledge" || proof.Subject != id.UserID || proof.OrgID != id.OrgID || proof.ExpiresAt <= time.Now().Unix() || len(proof.Briefing) > 10240 || len(proof.Keyterms) > 40 {
		return voiceKnowledgeProof{}, deny
	}
	for _, term := range proof.Keyterms {
		if utf8.RuneCountInString(term) > 48 {
			return voiceKnowledgeProof{}, deny
		}
	}
	if proof.WikiEndpoint != "" {
		endpoint, err := url.Parse(proof.WikiEndpoint)
		if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" {
			return voiceKnowledgeProof{}, deny
		}
	}
	if proof.HomeEndpoint != "" {
		// Only the Gateway's voice home route: an Assist turn sends household commands there.
		endpoint, err := url.Parse(proof.HomeEndpoint)
		if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.ForceQuery ||
			endpoint.Fragment != "" || endpoint.Path != voiceHomePath {
			return voiceKnowledgeProof{}, deny
		}
	}
	if proof.NotesEndpoint != "" {
		// Only the Gateway's voice notes route: a voice session persists notes to the workspace notes store there.
		endpoint, err := url.Parse(proof.NotesEndpoint)
		if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.ForceQuery ||
			endpoint.Fragment != "" || endpoint.Path != "/v1/speechkit/voiceagent/notes" {
			return voiceKnowledgeProof{}, deny
		}
	}
	return proof, nil
}

// isVoiceSessionRenewal reports whether the request renews a live voice session
// (POST [/api]/v1/voiceagent/sessions/{id}/renew).
func isVoiceSessionRenewal(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	path := strings.TrimPrefix(r.URL.Path, "/api")
	id, ok := strings.CutPrefix(path, "/v1/voiceagent/sessions/")
	if !ok {
		return false
	}
	id, ok = strings.CutSuffix(id, "/renew")
	return ok && id != "" && !strings.Contains(id, "/")
}

type modeVoiceProof struct {
	Version       int    `json:"version"`
	Kind          string `json:"kind"`
	Admission     string `json:"admission"`
	ReservationID string `json:"reservationId"`
	Subject       string `json:"subject"`
	OrgID         string `json:"orgId"`
	SessionNonce  string `json:"sessionNonce"`
	ExpiresAt     int64  `json:"expiresAt"`
	Endpoint      string `json:"endpoint"`
	Consent       struct {
		CloudProcessing bool   `json:"cloud_processing"`
		Recording       bool   `json:"voice_agent_recording"`
		Stamp           string `json:"voice_agent_recording_updated_at"`
	} `json:"consent"`
}

// verifiedModeVoiceBinding checks the Gateway's signature, the owner and the
// expiry. The binding is a proof of an admitted session, not a model choice.
func verifiedModeVoiceBinding(encoded, signature string, id Identity, secret string) (modeVoiceProof, error) {
	deny := errors.New("invalid platform mode voice binding")
	if secret == "" || encoded == "" || len(encoded) > 8192 || signature == "" {
		return modeVoiceProof{}, deny
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("speechkit-voice-mode-v1\n" + encoded))
	if !hmacEqual([]byte(signature), []byte(hex.EncodeToString(mac.Sum(nil)))) {
		return modeVoiceProof{}, deny
	}
	body, err := base64.StdEncoding.DecodeString(encoded)
	var proof modeVoiceProof
	if err != nil || json.Unmarshal(body, &proof) != nil || proof.Version != 1 || proof.Kind != "platform-mode" ||
		proof.Subject != id.UserID || proof.OrgID != id.OrgID || proof.SessionNonce == "" || proof.ExpiresAt <= time.Now().Unix() ||
		(proof.Admission != "plain" && proof.Admission != "registered") || proof.ReservationID == "" || (proof.Admission == "registered" && !proof.Consent.CloudProcessing) {
		return modeVoiceProof{}, deny
	}
	endpoint, err := url.Parse(proof.Endpoint)
	// The binding is only a proof of the Gateway's route: the turn tokens, the consent read and the end report
	// of the session are sent to this host, so it is pinned to the Gateway origin exactly as a registered
	// agent's endpoint is (a signed proof never redirects a service token to another host).
	if err != nil || endpoint.Scheme != "https" || endpoint.Host != "api.kombify.io" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || endpoint.Path != "/v1/ai/responses" {
		return modeVoiceProof{}, deny
	}
	if proof.Consent.Recording {
		stamp, err := time.Parse(time.RFC3339Nano, proof.Consent.Stamp)
		if err != nil || stamp.After(time.Now()) {
			return modeVoiceProof{}, deny
		}
	}
	return proof, nil
}

func verifiedAgentOrEndpointBinding(r *http.Request, id Identity, secret string) (VoiceAgentBinding, bool, error) {
	if r.Header.Get("X-Edge-Voice-Endpoint-Binding") != "" || r.Header.Get("X-Edge-Voice-Endpoint-Hmac") != "" {
		return verifiedEndpointVoiceBinding(r, id, secret)
	}
	target := strings.TrimSpace(r.Header.Get(VoiceAgentTargetHeader))
	endpoint := strings.TrimSpace(r.Header.Get(VoiceAgentEndpointHeader))
	lease := strings.TrimSpace(r.Header.Get(VoiceAgentLeaseHeader))
	presented := strings.TrimSpace(r.Header.Get(VoiceAgentHMACHeader))
	expiry := strings.TrimSpace(r.Header.Get(VoiceAgentCredentialExpiresAtHeader))
	instanceAuth := strings.TrimSpace(r.Header.Get(VoiceAgentInstanceAuthHeader))
	chat := strings.TrimSpace(r.Header.Get(VoiceAgentChatHeader))
	chatProof := strings.TrimSpace(r.Header.Get(VoiceAgentChatHMACHeader))
	present := target != "" || endpoint != "" || lease != "" || presented != "" || expiry != "" || instanceAuth != "" || chat != "" || chatProof != ""
	if !present {
		return VoiceAgentBinding{}, false, nil
	}
	if target == "" || endpoint == "" || lease == "" || presented == "" || expiry == "" || strings.TrimSpace(secret) == "" {
		return VoiceAgentBinding{}, true, errors.New("incomplete voice agent binding")
	}
	// The chat is optional and carries its own proof: an edge that does not sign it yet still issues a valid
	// binding, whose session then keeps its mint delegation (it is not re-delegated on renewal).
	if (chat == "") != (chatProof == "") || (chat != "" && !voiceAgentChatPattern.MatchString(chat)) {
		return VoiceAgentBinding{}, true, errors.New("invalid voice agent chat")
	}
	instance := voiceInstanceTargetPattern.FindStringSubmatch(target)
	if !voiceAgentTargetPattern.MatchString(target) && instance == nil {
		return VoiceAgentBinding{}, true, errors.New("invalid voice agent target")
	}
	parsed, err := url.Parse(endpoint)
	expectedPath := "/a2a/agents/" + target
	// The current catalog dispatches the kombify-ai harness through its dedicated
	// Companion route. Both values remain covered by the binding HMAC below.
	if target == "workbench-orchestrator" && endpoint == "https://api.kombify.io/a2a/agents/kombify-ai" {
		expectedPath = "/a2a/agents/kombify-ai"
	}
	if instance != nil {
		expectedPath = "/a2a/instances/" + instance[1]
		if instanceAuth == "" || len(instanceAuth) > 16384 || strings.ContainsAny(instanceAuth, "\r\n") {
			return VoiceAgentBinding{}, true, errors.New("incomplete voice instance binding")
		}
	} else if instanceAuth != "" {
		return VoiceAgentBinding{}, true, errors.New("unexpected voice instance binding")
	}
	if err != nil || parsed.Scheme != "https" || parsed.Host != "api.kombify.io" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Path != expectedPath {
		return VoiceAgentBinding{}, true, errors.New("invalid voice agent endpoint")
	}
	credentialExpiresAt, err := strconv.ParseInt(expiry, 10, 64)
	if err != nil || credentialExpiresAt <= 0 || strconv.FormatInt(credentialExpiresAt, 10) != expiry {
		return VoiceAgentBinding{}, true, errors.New("invalid voice agent credential expiry")
	}
	// The signed expiry can only narrow the lease and credential lifetimes.
	payload := strings.Join([]string{id.UserID, id.OrgID, target, endpoint, lease, expiry}, "\n")
	if instance != nil {
		payload += "\n" + instanceAuth
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(payload))
	want := hex.EncodeToString(mac.Sum(nil))
	if !hmacEqual([]byte(presented), []byte(want)) {
		return VoiceAgentBinding{}, true, errors.New("invalid voice agent binding signature")
	}
	if chat != "" {
		// The chat proof binds the delegation to the AI session it was issued for, through this binding's lease.
		chatMAC := hmac.New(sha256.New, []byte(secret))
		_, _ = chatMAC.Write([]byte(strings.Join([]string{"speechkit-voice-agent-chat-v1", id.UserID, id.OrgID, target, lease, chat}, "\n")))
		if !hmacEqual([]byte(chatProof), []byte(hex.EncodeToString(chatMAC.Sum(nil)))) {
			return VoiceAgentBinding{}, true, errors.New("invalid voice agent chat signature")
		}
	}
	if credentialExpiresAt <= time.Now().Unix() {
		return VoiceAgentBinding{}, true, errors.New("voice agent credential expired")
	}
	binding := VoiceAgentBinding{TargetAgentID: target, Endpoint: endpoint, Lease: lease, CredentialExpiresAt: credentialExpiresAt, InstanceAuth: instanceAuth, AISessionID: chat}
	if err := verifyVoiceConsentSnapshot(r, id, &binding, secret); err != nil {
		return VoiceAgentBinding{}, true, err
	}
	return binding, true, nil
}

func verifiedEndpointVoiceBinding(r *http.Request, id Identity, secret string) (VoiceAgentBinding, bool, error) {
	encoded := r.Header.Get("X-Edge-Voice-Endpoint-Binding")
	signature := r.Header.Get("X-Edge-Voice-Endpoint-Hmac")
	deny := func() (VoiceAgentBinding, bool, error) {
		return VoiceAgentBinding{}, true, errors.New("invalid own endpoint voice binding")
	}
	if secret == "" || encoded == "" || len(encoded) > 8192 || signature == "" || r.Header.Get(VoiceAgentTargetHeader) != "" || r.Header.Get(VoiceAgentLeaseHeader) != "" || r.Header.Get(VoiceAgentChatHeader) != "" || r.Header.Get(VoiceAgentChatHMACHeader) != "" {
		return deny()
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("speechkit-direct-endpoint-v1\n" + encoded))
	if !hmacEqual([]byte(signature), []byte(hex.EncodeToString(mac.Sum(nil)))) {
		return deny()
	}
	body, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return deny()
	}
	var proof struct {
		Version        int                  `json:"version"`
		Kind           string               `json:"kind"`
		Subject        string               `json:"subject"`
		OrgID          string               `json:"orgId"`
		Connection     responses.Connection `json:"connection"`
		Surface        string               `json:"surface"`
		ConversationID string               `json:"conversationId"`
		RequestDigest  string               `json:"requestDigest"`
		Nonce          string               `json:"nonce"`
		ExpiresAt      int64                `json:"expiresAt"`
		Endpoint       string               `json:"endpoint"`
		Workload       string               `json:"workload"`
		Consent        struct {
			CloudProcessing bool   `json:"cloud_processing"`
			Recording       bool   `json:"voice_agent_recording"`
			Stamp           string `json:"voice_agent_recording_updated_at"`
		} `json:"consent"`
	}
	if json.Unmarshal(body, &proof) != nil || proof.Version != 1 || proof.Kind != "direct-endpoint" || proof.Subject != id.UserID || proof.OrgID != id.OrgID ||
		proof.ExpiresAt <= time.Now().Unix() || proof.Connection.Mode != "endpoint" || proof.Connection.EndpointID == "" || proof.Connection.Model == "" ||
		(proof.Surface != "workbench-direct-chat" && proof.Surface != "floating-panel-direct-chat") || proof.ConversationID == "" || proof.Nonce == "" || len(proof.RequestDigest) != 64 ||
		!proof.Consent.CloudProcessing {
		return deny()
	}
	endpoint, err := url.Parse(proof.Endpoint)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || endpoint.Path != "/v1/ai/responses" ||
		!voiceEndpointWorkloadPattern.MatchString(proof.Workload) {
		return deny()
	}
	if proof.Consent.Recording {
		stamp, err := time.Parse(time.RFC3339Nano, proof.Consent.Stamp)
		if err != nil || stamp.After(time.Now()) {
			return deny()
		}
	}
	return VoiceAgentBinding{Endpoint: proof.Endpoint, CredentialExpiresAt: proof.ExpiresAt,
		ConsentVerified: true, CloudProcessing: true, VoiceAgentRecording: proof.Consent.Recording, VoiceAgentRecordingUpdatedAt: proof.Consent.Stamp,
		EndpointBinding: encoded, EndpointSignature: signature, RequestDigest: proof.RequestDigest,
		DirectEndpoint: &responses.Context{Connection: proof.Connection, Surface: proof.Surface, ConversationID: proof.ConversationID}}, true, nil
}

func verifyVoiceConsentSnapshot(r *http.Request, id Identity, binding *VoiceAgentBinding, secret string) error {
	cloud := r.Header.Get("X-Edge-Voice-Consent-Cloud-Processing")
	recording := r.Header.Get("X-Edge-Voice-Consent-Voice-Agent-Recording")
	stamp := r.Header.Get("X-Edge-Voice-Consent-Voice-Agent-Recording-Updated-At")
	presented := r.Header.Get("X-Edge-Voice-Consent-Hmac")
	if cloud == "" && recording == "" && stamp == "" && presented == "" {
		return nil // Legacy registered pipeline remains compatible; native denies absence.
	}
	if (cloud != "0" && cloud != "1") || (recording != "0" && recording != "1") || binding.CredentialExpiresAt <= 0 || presented == "" {
		return errors.New("incomplete voice consent decision")
	}
	if recording == "1" {
		when, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil || when.After(time.Now()) {
			return errors.New("invalid voice recording consent stamp")
		}
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(strings.Join([]string{id.UserID, id.OrgID, binding.TargetAgentID, binding.Lease, strconv.FormatInt(binding.CredentialExpiresAt, 10), cloud, recording, stamp}, "\n")))
	if !hmacEqual([]byte(presented), []byte(hex.EncodeToString(mac.Sum(nil)))) {
		return errors.New("invalid voice consent signature")
	}
	binding.ConsentVerified, binding.CloudProcessing = true, cloud == "1"
	binding.VoiceAgentRecording, binding.VoiceAgentRecordingUpdatedAt = recording == "1", stamp
	return nil
}
