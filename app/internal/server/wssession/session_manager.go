// Package wssession holds the transport-neutral session plumbing shared by
// the Server-Target's ticket-authenticated WebSocket surfaces (Voice Agent,
// streaming Dictation):
//
//   - A Session Manager that tracks active sessions, enforces per-device
//     and global concurrency limits, and mints HMAC-signed one-time tickets
//     so browser clients can upgrade a WebSocket without sending
//     Authorization headers.
//   - Origin/allowlist checks and the "ticket.<value>" Sec-WebSocket-Protocol
//     carrier (see origin.go).
//   - An idle watchdog for server-side session teardown (see
//     idle_watchdog.go) and public ws(s):// URL building (see url.go).
//
// The package is deliberately free of build tags and of linux-only imports so
// its ticket and codec logic stays natively testable on every development
// host; the mode packages that consume it stay `//go:build linux`.
package wssession

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	dataprofile "github.com/kombifyio/SpeechKit/internal/dataprofilev1"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/customize"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/voiceagent/responses"
)

// Common errors reported by the session manager.
var (
	ErrSessionNotFound      = errors.New("ws session: session not found")
	ErrSessionAlreadyActive = errors.New("ws session: session already has an active WS connection")
	ErrSessionExpired       = errors.New("ws session: session ticket expired")
	ErrInvalidTicket        = errors.New("ws session: ticket signature or payload invalid")
	ErrGlobalLimitExceeded  = errors.New("ws session: global session limit exceeded")
	// ErrIdentityLimitExceeded reports that one device of an account reached
	// its own cap. Sessions of the account's other devices never count
	// (D-2026-10-26-14), so the wire code is per_device_limit_exceeded.
	ErrIdentityLimitExceeded = errors.New("ws session: per-device session limit exceeded")
	// ErrAccountDeviceLimitExceeded is the abuse bound on how many distinct
	// devices one account holds sessions on at once; it never counts sessions.
	ErrAccountDeviceLimitExceeded = errors.New("ws session: account device limit exceeded")
	ErrVoiceBudgetUnavailable     = errors.New("ws session: voice budget expired or already claimed")
	// ErrSessionOwnerMismatch rejects a renewal whose edge-verified subject
	// or org differs from the session owner.
	ErrSessionOwnerMismatch = errors.New("ws session: renewal identity does not own the session")
	// ErrVoiceBudgetNotRenewable rejects a renewal for a session without a
	// running, renewable Voice budget (pending, unreserved or bound to an
	// agent authorization that renewal cannot extend).
	ErrVoiceBudgetNotRenewable = errors.New("ws session: voice budget is not renewable")
	// ErrDraining refuses a create once shutdown settled the live sessions.
	ErrDraining = errors.New("ws session: server is shutting down")
)

// Identity is the caller's resolved identity from the auth middleware.
// Stored on each session so closes can verify ownership.
type Identity struct {
	UserID string
	OrgID  string
	Plan   string
	Role   string
	// DeviceID is the edge-signed device of the caller (middleware Identity
	// from a v3 edge envelope); empty for a caller without one. Admission
	// counts per (UserID, DeviceID), never per account (D-2026-10-26-14).
	DeviceID     string
	VoiceInDoubt bool
}

// admissionKey is the unit every per-identity cap counts: one device of one
// account. All callers without a signed device share the account's empty
// device, which keeps the previous per-account behaviour for them.
func (id Identity) admissionKey() string {
	return id.UserID + "\x00" + id.DeviceID
}

// CustomizationSnapshot holds the user's customization words and replacements
// resolved at HTTP session-mint time while the short-lived verified database
// context token is valid. Ticket-authenticated, long-lived WebSockets consume
// this memory-only snapshot instead of issuing unauthenticated or
// expired-token database queries.
type CustomizationSnapshot struct {
	Words        []customize.Word
	Replacements []customize.Replacement
}

// VocabularySnapshot holds the resolved recognition vocabulary captured at
// Voice Agent HTTP session-mint time while the verified database context token
// is valid.
type VocabularySnapshot struct {
	Locale    string
	Keyterms  []string
	Prompt    string
	Hint      string
	Normalize func(string) string
}

// VoicePrefs mirrors middleware.VoicePrefs (field-for-field, so handlers can
// convert directly) without importing the linux-only middleware package —
// this package stays build-tag-free and natively testable, the same reason
// Identity above duplicates the middleware's Identity fields. The values are
// non-secret catalogue model ids, persona, voice and language names the
// fronting edge resolved for the user (account voice settings v3); they are
// captured at session-mint time because the WebSocket upgrade authenticates
// via ticket and never sees the edge headers.
type VoicePrefs struct {
	VAPersona  string
	STTModel   string
	TTSModel   string
	TTSVoice   string
	VAModel    string
	Vocabulary string
	Scope      string
	Language   string
}

// VoiceAgentBinding carries a Gateway-authorized registered-agent target from
// session mint to the ticket-authenticated WebSocket. Lease and endpoint are
// memory-only and are never included in tickets, API responses, or logs.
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
	// Mode* is the Gateway-signed binding of this session to its owner's
	// default model mode (middleware.ModeVoiceHeader). Every hosted think turn
	// of the session runs through it; it names no model and no credential.
	ModeBinding       string
	ModeSignature     string
	ModeEndpoint      string
	ModeExpiresAt     int64
	ModeAdmission     string
	ModeReservationID string
	// AISessionID is the chat the Gateway signed the registered-agent delegation for; the session is bound
	// to it at mint and a renewal is accepted only for the same chat.
	AISessionID string
}

// VoiceRoutePinRoute is one ordered route of a pinned voice slot: the first
// route runs, the rest are its fallbacks.
type VoiceRoutePinRoute struct {
	ID       string
	Provider string
}

// VoiceRoutePinFallback names what a pinned session does when a leg fails.
type VoiceRoutePinFallback struct {
	ProviderOutage   string
	Reconnect        string
	SubsidyExhausted string
}

// VoiceRoutePinBudgets bounds background (non-interactive) voice work.
type VoiceRoutePinBudgets struct {
	MaxConcurrentSessions int
	MaxMinutesPerDay      int
}

// VoiceRoutePin is the immutable route snapshot a session was minted with
// (platform-9ph400.1.8): one policy revision's realtime/ASR/TTS slots plus
// the ordered fallback snapshot, minted once at session start by the hosted
// pin service and signed by the Gateway. It mirrors middleware.VoiceRoutePin
// field-for-field. Later applies and rollbacks change the revision new
// sessions pin, never this snapshot, and a renewal never replaces it, so
// ongoing turns keep the routes they started with.
type VoiceRoutePin struct {
	Revision          int64
	Mode              string
	Language          string
	DeviceClass       string
	Execution         string // hosted | on_device
	ReasoningModel    string
	ReasoningEffort   string
	Realtime          string
	ASR               string
	TTS               string
	RealtimeRoutes    []VoiceRoutePinRoute
	ASRRoutes         []VoiceRoutePinRoute
	TTSRoutes         []VoiceRoutePinRoute
	Fallback          VoiceRoutePinFallback
	BackgroundBudgets VoiceRoutePinBudgets
	Qualified         bool
	Evidence          string
	Reasons           []string
}

// VoiceBudget is retained from the authenticated edge decision, never a
// client start frame. An absolute deadline cannot restart with a transport.
type VoiceBudget struct {
	ReservationID string
	ExpiresAt     int64
	ReceiptToken  string `json:"-"`
	// Deferred marks a prepared admission that holds no minutes: ExpiresAt is
	// the end of the window in which the conversation may start. The session
	// adapter activates the reservation at conversation start and runs on the
	// activated, shorter grant only.
	Deferred bool
	// Grace marks the fail-open window of a budget, quota or
	// authority check that could not be verified (D-2026-12-09-02). It carries
	// no reservation receipt, admits past the per-device caps, and settles the
	// connected time it produces as overage instead of against a hold.
	Grace bool
}

// Options configures a SessionManager.
type Options struct {
	// TicketSecret signs the one-time WS upgrade tickets. Must be at least
	// 16 bytes; when empty, the manager generates a random secret at
	// construction time (acceptable only for single-process deployments).
	TicketSecret []byte
	// TicketTTL limits how long a minted ticket remains valid. Defaults to
	// 90 seconds.
	TicketTTL time.Duration
	// MaxGlobalSessions is the abuse ceiling across all callers. With
	// separate prepared-session admission it counts running conversations
	// only and is claimed by StartConversation, so prepared and idle sessions
	// never count; otherwise it counts every session. Defaults to 100.
	MaxGlobalSessions int
	// MaxPerIdentitySessions caps concurrent sessions per device of an
	// account (Identity.admissionKey), or running conversations per device
	// when separate prepared-session admission is enabled. Defaults to 3.
	MaxPerIdentitySessions int
	// MaxAnonymousSessions caps the restricted public-guide identity, which is
	// not an account and must not inherit a raised per-account cap. Zero uses
	// MaxPerIdentitySessions.
	MaxAnonymousSessions int
	// MaxPreparedPerIdentitySessions opts a surface into separate admission for
	// unstarted sessions (including attached standby sockets), counted per
	// device like MaxPerIdentitySessions. Zero preserves
	// the shared transport's legacy total-session cap. The active conversation
	// cap remains MaxPerIdentitySessions and is claimed by StartConversation.
	MaxPreparedPerIdentitySessions int
	// MaxDevicesPerAccount bounds the distinct devices one account holds
	// sessions on at once, so device ids cannot multiply the per-device caps
	// without limit. Defaults to DefaultMaxDevicesPerAccount.
	MaxDevicesPerAccount int
	// Clock is a time source; nil means time.Now. Tests can override.
	Clock func() time.Time
}

// SessionManager tracks active WebSocket sessions for one server surface.
type SessionManager struct {
	admissionBarrier  func() error
	mu                sync.RWMutex
	sessions          map[string]*ManagedSession
	byDevice          map[string]int // Identity.admissionKey -> sessions
	opts              Options
	voiceBudgetClaims map[string]int64
	draining          bool
	finalizing        int // pending receipts handed out and not yet finished
	// modeEnd reports the end of a session that holds a platform-mode binding (SetModeEndHook).
	modeEnd func(sessionID string, owner Identity, authority *ModeAuthority, reason string)
}

// SetModeEndHook installs the best-effort report of a platform-mode session's end: it runs once per
// such session, on every way a session ends (client delete, socket close, provider failure, budget or
// authorization expiry, drain, an unattached ticket lapsing), on its own goroutine, never under the lock.
func (m *SessionManager) SetModeEndHook(hook func(sessionID string, owner Identity, authority *ModeAuthority, reason string)) {
	m.mu.Lock()
	m.modeEnd = hook
	m.mu.Unlock()
}

// AttachModeAuthority binds a session's platform-mode binding under the manager lock, so a close that
// races the mint always sees it and reports the end. If the session is already gone, no one else will
// report it: the end is reported here and false is returned (the caller refuses the mint).
func (m *SessionManager) AttachModeAuthority(id string, owner Identity, authority *ModeAuthority) bool {
	m.mu.Lock()
	s, ok := m.sessions[id]
	if ok && s.State != StateClosed {
		s.ModeAuthority = authority
		m.mu.Unlock()
		return true
	}
	hook := m.modeEnd
	m.mu.Unlock()
	if hook != nil && authority != nil {
		go hook(id, owner, authority, "socket_closed")
	}
	return false
}

// ModeAuthorityOf returns the live session's platform-mode binding authority, or nil.
func (m *SessionManager) ModeAuthorityOf(id string) *ModeAuthority {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if s, ok := m.sessions[id]; ok {
		return s.ModeAuthority
	}
	return nil
}

// AttachAgentAuthority binds a registered session's renewable delegation under the manager lock, so every
// reader that copies the session sees it published. False when the session is already gone.
func (m *SessionManager) AttachAgentAuthority(id string, authority *AgentAuthority) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok || s.State == StateClosed {
		return false
	}
	s.AgentAuthority = authority
	return true
}

// AgentAuthorityOf returns the live session's renewable registered-agent delegation, or nil.
func (m *SessionManager) AgentAuthorityOf(id string) *AgentAuthority {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if s, ok := m.sessions[id]; ok {
		return s.AgentAuthority
	}
	return nil
}

// SetEndReason records why a live session is ending (one of the Gateway lifecycle reasons) unless a
// reason is already set; the first reason wins. An unknown session is ignored.
func (m *SessionManager) SetEndReason(id, reason string) {
	m.mu.Lock()
	if s, ok := m.sessions[id]; ok && s.endReason == "" {
		s.endReason = reason
	}
	m.mu.Unlock()
}

// SessionStats reports current session occupancy and configured capacity.
type SessionStats struct {
	TotalSessions   int `json:"total_sessions"`
	ActiveSessions  int `json:"active_sessions"`
	PendingSessions int `json:"pending_sessions"`
	// IdentitySessions counts the account's sessions over all its devices.
	IdentitySessions       int `json:"identity_sessions,omitempty"`
	MaxGlobalSessions      int `json:"max_global_sessions"`
	MaxPerIdentitySessions int `json:"max_per_identity_sessions"`
}

// ManagedSession is the manager's record for one active or pending session.
// The WebSocket handler and adapter pull additional fields (conn, pumps)
// onto this struct at handshake time.
type ManagedSession struct {
	ID string
	// External sessions retain occupancy until their durable authority releases it.
	external bool
	// AISessionID binds this voice transport session to the durable agent
	// conversation that owns its turns. Empty preserves standalone sessions.
	AISessionID string
	// AnonymousGuide is memory-only public admission state, never a durable AI session.
	AnonymousGuide      bool
	AnonymousLocale     string
	AnonymousGrant      string
	Owner               Identity
	CreatedAt           time.Time
	State               State
	HasWSClient         bool   // true once the client has upgraded
	conversationStarted bool   // manager-lock protected; provider admission won
	stopConversation    func() // manager-lock protected; cancel adapter on DELETE
	closing             bool   // capacity remains held until adapter teardown

	// DelegatedCredential is the opaque, short-lived delegated credential the
	// fronting proxy minted and forwarded at session creation (see middleware
	// EdgeOboSubjectTokenFromContext). The Voice Agent surface sets it at
	// upgrade time: a registered agent's A2A turns and the session's usage
	// report carry it; the streaming-Dictation surface leaves it empty. MEMORY-ONLY
	// SECRET: it is never minted into tickets, never serialized to the wire
	// (listedSession and createSessionResponse deliberately exclude it),
	// never persisted, and MUST never appear in slog attributes.
	DelegatedCredential string

	// VoicePrefs carries the edge-resolved user voice preferences captured at
	// session-mint time (see middleware.VoicePrefsFromContext). Mode adapters
	// use them as defaults when the client's start frame omits an explicit
	// provider or persona; explicit start-frame values always win. Non-secret
	// names only — safe to log, never keys.
	VoicePrefs VoicePrefs
	// VoiceRoutePin is the immutable voice-route snapshot captured at mint
	// (nil when the edge pinned none). Renewals never replace it: a rollback
	// serves new sessions from the restored routes while this session keeps
	// the snapshot it started with.
	VoiceRoutePin *VoiceRoutePin
	// DataProfile is the server-owned policy captured at admission. It never
	// comes from a WebSocket frame or ticket. Resume also requires a current
	// authenticated profile and applies the stricter of both values.
	DataProfile *dataprofile.Profile
	// DictationCustomization is the customization snapshot captured at HTTP
	// session-mint time under the caller's verified database context so
	// streaming dictation WebSockets never query tenant tables after upgrade.
	DictationCustomization *CustomizationSnapshot
	// Vocabulary is the Voice Agent vocabulary snapshot captured at HTTP
	// session-mint time under the caller's verified database context so
	// ticketed Voice Agent WebSockets never query tenant tables after upgrade.
	Vocabulary *VocabularySnapshot

	VoiceAgentBinding VoiceAgentBinding
	// ModeAuthority is the renewable platform-mode binding of a session with no agent
	// (nil otherwise); VoiceAgentBinding.Mode* is its immutable mint snapshot.
	ModeAuthority *ModeAuthority
	// AgentAuthority is the renewable delegation of a registered-agent session (nil otherwise); the
	// Lease/CredentialExpiresAt/InstanceAuth of VoiceAgentBinding and DelegatedCredential are its mint snapshot.
	AgentAuthority *AgentAuthority
	// endReason is the first recorded reason this session ended (SetEndReason); modeEnded marks that the
	// end of a mode session was reported.
	endReason   string
	modeEnded   bool
	VoiceBudget VoiceBudget
	// voiceBudgetRenewer is installed by the running session adapter; it
	// owns the live deadline, so only it may adopt a renewed reservation.
	voiceBudgetRenewer func(VoiceBudget) error
	pendingFinalizer   func(*ManagedSession)
	pendingTimer       *time.Timer
}

// ClaimVoiceBudget consumes the admission once, including failed creates.
// This matches the hosted single-instance topology; the Cloud ledger owns
// durable holds, which are never released by this process-local replay guard.
func (m *SessionManager) claimVoiceBudgetLocked(budget VoiceBudget) error {
	now := m.opts.Clock().Unix()
	if budget.Grace {
		// A fail-open window holds no reservation, so it claims nothing and can
		// never replay one (D-2026-12-09-02).
		if budget.ReservationID != "" || budget.ExpiresAt <= now {
			return ErrVoiceBudgetUnavailable
		}
		return nil
	}
	if budget.ReservationID == "" || budget.ExpiresAt <= now {
		return ErrVoiceBudgetUnavailable
	}
	if m.voiceBudgetClaims == nil {
		m.voiceBudgetClaims = make(map[string]int64)
	}
	for id, expiry := range m.voiceBudgetClaims {
		if expiry <= now {
			delete(m.voiceBudgetClaims, id)
		}
	}
	if _, claimed := m.voiceBudgetClaims[budget.ReservationID]; claimed {
		return ErrVoiceBudgetUnavailable
	}
	m.voiceBudgetClaims[budget.ReservationID] = budget.ExpiresAt
	return nil
}

// SetVoiceBudgetRenewer installs (or with nil removes) the live renewer of
// an active session. VoiceBudget stays the immutable admission record.
func (m *SessionManager) SetVoiceBudgetRenewer(id string, renew func(VoiceBudget) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.sessions[id]; ok && s.State == StateActive && !s.Owner.VoiceInDoubt {
		s.voiceBudgetRenewer = renew
	}
}

// RenewVoiceBudget hands an edge-verified reservation to the live session
// owned by exactly the same subject and org. The reservation is claimed
// first, so a replayed grant fails with ErrVoiceBudgetUnavailable before any
// other check; every other error leaves the claimed reservation unadopted.
func (m *SessionManager) RenewVoiceBudget(id string, owner Identity, budget VoiceBudget) error {
	// A prepared admission only starts a conversation; it never extends one.
	if budget.Deferred {
		return ErrVoiceBudgetUnavailable
	}
	m.mu.Lock()
	if err := m.claimVoiceBudgetLocked(budget); err != nil {
		m.mu.Unlock()
		return err
	}
	s, ok := m.sessions[id]
	var renew func(VoiceBudget) error
	switch {
	case !ok || s.State == StateClosed:
		m.mu.Unlock()
		return ErrSessionNotFound
	case s.Owner.UserID != owner.UserID || s.Owner.OrgID != owner.OrgID:
		m.mu.Unlock()
		return ErrSessionOwnerMismatch
	case s.Owner.VoiceInDoubt:
		m.mu.Unlock()
		return ErrVoiceBudgetNotRenewable
	default:
		renew = s.voiceBudgetRenewer
	}
	m.mu.Unlock()
	if renew == nil {
		return ErrVoiceBudgetNotRenewable
	}
	return renew(budget)
}

// State captures the session's manager-level lifecycle. The Framework kernel
// has its own finer-grained state; this one only distinguishes pending ticket
// vs. active connection.
type State string

const (
	StatePendingWS State = "pending_ws"
	StateActive    State = "active"
	StateClosed    State = "closed"
)

// NewSessionManager constructs a manager with opts. Unset fields receive
// sensible defaults.
func NewSessionManager(opts Options) (*SessionManager, error) {
	if len(opts.TicketSecret) == 0 {
		opts.TicketSecret = make([]byte, 32)
		if _, err := rand.Read(opts.TicketSecret); err != nil {
			return nil, fmt.Errorf("ws session: generate ticket secret: %w", err)
		}
	}
	if len(opts.TicketSecret) < 16 {
		return nil, errors.New("ws session: ticket secret must be at least 16 bytes")
	}
	if opts.TicketTTL <= 0 {
		opts.TicketTTL = 90 * time.Second
	}
	if opts.MaxGlobalSessions <= 0 {
		opts.MaxGlobalSessions = 100
	}
	if opts.MaxPerIdentitySessions <= 0 {
		opts.MaxPerIdentitySessions = 3
	}
	if opts.MaxDevicesPerAccount <= 0 {
		opts.MaxDevicesPerAccount = DefaultMaxDevicesPerAccount
	}
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	return &SessionManager{
		sessions: make(map[string]*ManagedSession),
		byDevice: make(map[string]int),
		opts:     opts,
	}, nil
}

// Create registers a new pending session for the given caller and returns the
// session record plus a one-time WS upgrade ticket. Fails with a limit error
// when concurrency caps are exceeded.
func (m *SessionManager) Create(owner Identity) (*ManagedSession, string, error) {
	return m.CreateWithAISession(owner, "")
}

// CreateWithAISession registers a session already bound to its durable agent
// conversation. Binding inside the manager lock keeps List/Get snapshots from
// observing an unbound intermediate record.
func (m *SessionManager) CreateWithAISession(owner Identity, aiSessionID string) (*ManagedSession, string, error) {
	return m.createWithVoiceBudget(owner, aiSessionID, VoiceBudget{}, nil)
}

// CreateWithVoiceBudget keeps claim, owner and finalization under the same
// lock as Attach. A failed create has a stable receipt ID but admits no media.
func (m *SessionManager) CreateWithVoiceBudget(owner Identity, aiSessionID string, budget VoiceBudget, finalize func(*ManagedSession)) (*ManagedSession, string, error) {
	return m.createWithVoiceBudget(owner, aiSessionID, budget, finalize)
}

func (m *SessionManager) createWithVoiceBudget(owner Identity, aiSessionID string, budget VoiceBudget, finalize func(*ManagedSession)) (*ManagedSession, string, error) {
	if strings.TrimSpace(owner.UserID) == "" {
		return nil, "", errors.New("ws session: owner.UserID must not be empty")
	}
	m.mu.Lock()
	var receipts []*ManagedSession
	defer func() {
		m.mu.Unlock()
		for _, receipt := range receipts {
			m.finalize(receipt)
		}
	}()

	// Reap abandoned pending sessions first so they cannot pin concurrency
	// slots against this create (fixes the 409 brick after repeated
	// mint-without-attach flows, e.g. batch-fallback clients or crashes).
	receipts = m.sweepExpiredPendingLocked()
	now := m.opts.Clock().UTC()
	if owner.VoiceInDoubt {
		// An isolated voice session has no paid reservation or chat to
		// extend. The hour belongs to this session, never to its network.
		if aiSessionID != "" || budget.ReservationID != "" {
			return nil, "", errors.New("ws session: voice continuity cannot bind a chat or reservation")
		}
		budget = GraceBudget(now)
	}
	if budget.ReservationID != "" {
		if err := m.claimVoiceBudgetLocked(budget); err != nil {
			return nil, "", err
		}
	}
	session := &ManagedSession{
		ID: uuid.NewString(), AISessionID: strings.TrimSpace(aiSessionID), Owner: owner,
		CreatedAt: now, State: StatePendingWS, VoiceBudget: budget, pendingFinalizer: finalize,
	}
	failedCreate := func() {
		if budget.ReservationID != "" && finalize != nil {
			session.State = StateClosed
			receipts = append(receipts, session)
			m.finalizing++
		}
	}
	// The barrier may restore sessions, so it must run outside the manager lock.
	m.mu.Unlock()
	barrierErr := m.admissionReady()
	m.mu.Lock()
	if barrierErr != nil {
		failedCreate()
		return nil, "", ErrDraining
	}
	if err := m.admitPreparedLocked(owner, budget.Grace); err != nil {
		failedCreate()
		return nil, "", err
	}
	key := owner.admissionKey()

	m.sessions[session.ID] = session
	m.byDevice[key]++
	if budget.ReservationID != "" {
		delay := m.opts.TicketTTL
		if remaining := time.Unix(budget.ExpiresAt, 0).Sub(now); remaining < delay {
			delay = remaining
		}
		session.pendingTimer = time.AfterFunc(delay, func() { m.closePending(session.ID) })
	}

	ticket := m.mintTicket(session.ID, now.Add(m.opts.TicketTTL))
	return session, ticket, nil
}

// Get returns the session with the given ID, or ErrSessionNotFound.
func (m *SessionManager) Get(id string) (*ManagedSession, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sessions[id]
	if !ok {
		return nil, ErrSessionNotFound
	}
	return s, nil
}

// List returns a snapshot of sessions owned by the given user (or all when
// userID is empty — reserved for admin callers).
func (m *SessionManager) List(userID string) []*ManagedSession {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*ManagedSession, 0, len(m.sessions))
	for _, s := range m.sessions {
		if userID == "" || s.Owner.UserID == userID {
			snapshot := *s
			out = append(out, &snapshot)
		}
	}
	return out
}

// Stats returns a point-in-time session and capacity snapshot.
func (m *SessionManager) Stats(userID string) SessionStats {
	m.mu.RLock()
	defer m.mu.RUnlock()

	stats := SessionStats{
		TotalSessions:          len(m.sessions),
		MaxGlobalSessions:      m.opts.MaxGlobalSessions,
		MaxPerIdentitySessions: m.opts.MaxPerIdentitySessions,
	}
	for _, session := range m.sessions {
		if userID != "" && session.Owner.UserID == userID {
			stats.IdentitySessions++
		}
		if m.opts.MaxPreparedPerIdentitySessions > 0 {
			if session.conversationStarted {
				stats.ActiveSessions++
			} else {
				stats.PendingSessions++
			}
			continue
		}
		switch session.State {
		case StateActive:
			stats.ActiveSessions++
		case StatePendingWS:
			stats.PendingSessions++
		case StateClosed:
		}
	}
	return stats
}

// StartConversation atomically exchanges one prepared slot for an active slot
// before any paid provider connection. Attaching a standby socket alone does
// not claim that slot. Removal releases it on every failure or disconnect.
func (m *SessionManager) StartConversation(id string) error {
	return m.startConversation(id, false)
}

// StartVoiceMedia counts a speaking client against the server ceiling even
// when its own device quota is soft. A soft refusal outside the manager would
// leave an active provider socket uncounted. Public guide caps stay strict.
func (m *SessionManager) StartVoiceMedia(id string) error {
	return m.startConversation(id, true)
}

func (m *SessionManager) startConversation(id string, soft bool) error {
	if err := m.admissionReady(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.startConversationLocked(id, soft)
}

func (m *SessionManager) startConversationLocked(id string, soft bool) error {
	s := m.sessions[id]
	if s == nil || s.State != StateActive || !s.HasWSClient || s.closing {
		return ErrSessionNotFound
	}
	if s.conversationStarted {
		return ErrSessionAlreadyActive
	}
	if s.Owner.VoiceInDoubt {
		counts := m.voiceContinuityCountsLocked(s.Owner.UserID)
		// At the hosted ceiling (40) keep one ten-room household's
		// capacity available to fully bound sessions. Small deployments
		// can still use their first ten slots for standalone media.
		mediaLimit := max(10, m.opts.MaxGlobalSessions-m.opts.MaxGlobalSessions/4)
		if counts.active >= maxVoiceContinuityActivePerSubject || counts.totalActive >= mediaLimit {
			return ErrGlobalLimitExceeded
		}
	}
	if m.opts.MaxPreparedPerIdentitySessions > 0 {
		// The device cap counts only this device's own conversations and is
		// reported first; the abuse ceiling counts those of every caller. A
		// grace session already admitted a speaking socket, so the device cap
		// never ends it (D-2026-12-09-02); the abuse ceiling still applies.
		if !s.VoiceBudget.Grace && (!soft || s.AnonymousGuide) {
			if _, active := m.conversationCountsLocked(s.Owner.admissionKey()); active >= m.sessionCapLocked(s.Owner) {
				return ErrIdentityLimitExceeded
			}
		}
		if m.runningLocked() >= m.opts.MaxGlobalSessions {
			return ErrGlobalLimitExceeded
		}
	}
	s.conversationStarted = true
	return nil
}

// sessionCapLocked is the running-conversation cap of one device: accounts get
// MaxPerIdentitySessions per device, the anonymous public guide its own smaller cap.
func (m *SessionManager) sessionCapLocked(owner Identity) int {
	if owner.Role == "anonymous" && m.opts.MaxAnonymousSessions > 0 {
		return m.opts.MaxAnonymousSessions
	}
	return m.opts.MaxPerIdentitySessions
}

// DefaultMaxDevicesPerAccount matches the edge-device registry's limit of
// devices per account.
const DefaultMaxDevicesPerAccount = 32

// devicesLocked counts the distinct devices an account holds sessions on.
func (m *SessionManager) devicesLocked(userID string) int {
	prefix := Identity{UserID: userID}.admissionKey()
	devices := 0
	for key := range m.byDevice {
		if strings.HasPrefix(key, prefix) {
			devices++
		}
	}
	return devices
}

// runningLocked counts started conversations across all callers.
func (m *SessionManager) runningLocked() int {
	running := 0
	for _, s := range m.sessions {
		if s.conversationStarted {
			running++
		}
	}
	return running
}

// conversationCountsLocked counts one device's prepared and running sessions.
func (m *SessionManager) conversationCountsLocked(key string) (prepared, active int) {
	for _, s := range m.sessions {
		if s.Owner.admissionKey() != key {
			continue
		}
		if s.conversationStarted {
			active++
		} else {
			prepared++
		}
	}
	return
}

// Attach moves a session from pending to active. Returns an error when the
// session is already attached to another WS client or has been closed.
func (m *SessionManager) Attach(id string) error {
	m.mu.Lock()
	var receipt *ManagedSession
	defer func() {
		m.mu.Unlock()
		if receipt != nil {
			m.finalize(receipt)
		}
	}()
	s, ok := m.sessions[id]
	if !ok {
		return ErrSessionNotFound
	}
	if s.State == StateClosed {
		return ErrSessionNotFound
	}
	if s.HasWSClient {
		return ErrSessionAlreadyActive
	}
	// Only the one-time ticket window bounds the upgrade. A reservation that
	// lapsed between mint and dial never refuses the socket: the adapter
	// continues the conversation on the 60-minute grace window instead
	// (D-2026-12-09-02).
	if s.VoiceBudget.ReservationID != "" && !m.opts.Clock().Before(s.CreatedAt.Add(m.opts.TicketTTL)) {
		receipt = m.removeLocked(s)
		return ErrSessionExpired
	}
	s.HasWSClient = true
	s.State = StateActive
	if s.pendingTimer != nil {
		s.pendingTimer.Stop()
	}
	return nil
}

// SetConversationStop binds an attached voice adapter's lifetime to DELETE.
// Registration under the manager lock also closes the accept/delete race.
func (m *SessionManager) SetConversationStop(id string, stop func()) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[id]
	if s == nil || !s.HasWSClient || s.closing {
		return ErrSessionNotFound
	}
	s.stopConversation = stop
	return nil
}

// FinishConversation releases capacity only after the adapter has closed its
// provider and joined its pumps. A prior DELETE requests shutdown but cannot
// make a still-running provider invisible to concurrency admission.
func (m *SessionManager) FinishConversation(id string) {
	m.mu.Lock()
	s := m.sessions[id]
	var receipt *ManagedSession
	if s != nil {
		s.stopConversation = nil
		receipt = m.removeLocked(s)
	}
	m.mu.Unlock()
	if receipt != nil {
		m.finalize(receipt)
	}
}

// Remove requests adapter shutdown before removing an attached voice session.
// Other surfaces and unconnected preparations are removed immediately.
// Safe to call multiple times.
func (m *SessionManager) Remove(id string) {
	m.mu.Lock()
	s, ok := m.sessions[id]
	if !ok {
		m.mu.Unlock()
		return
	}
	if s.endReason == "" {
		s.endReason = "client_ended"
	}
	if stop := s.stopConversation; stop != nil {
		s.closing = true
		m.mu.Unlock()
		stop()
		return
	}
	receipt := m.removeLocked(s)
	m.mu.Unlock()
	if receipt != nil {
		m.finalize(receipt)
	}
}

// Drain ends every session before the process exits, because the hold of a
// session lives only in this process: an unconnected preparation settles at
// zero through its finalizer, an attached adapter is stopped and settles its
// connected time itself. Later creates fail with ErrDraining (settled at
// zero). Drain stops the adapters and returns the zero settlements of the
// unconnected sessions, which the caller runs (they may block on the
// ledger). Settled reports when the last reserved session has finished.
func (m *SessionManager) Drain() []func() {
	m.mu.Lock()
	m.draining = true
	var receipts []*ManagedSession
	var stops []func()
	for _, s := range m.sessions {
		if s.endReason == "" {
			s.endReason = "server_closed"
		}
		if stop := s.stopConversation; stop != nil {
			s.closing = true
			stops = append(stops, stop)
			continue
		}
		if s.HasWSClient {
			// Attached, adapter not bound yet: closing makes
			// SetConversationStop fail, and the upgrade path settles it.
			s.closing = true
			continue
		}
		if receipt := m.removeLocked(s); receipt != nil {
			receipts = append(receipts, receipt)
		}
	}
	m.mu.Unlock()
	for _, stop := range stops {
		stop()
	}
	settle := make([]func(), 0, len(receipts))
	for _, receipt := range receipts {
		settle = append(settle, func() { m.finalize(receipt) })
	}
	return settle
}

// finalize runs a pending receipt outside the lock; Settled counts it until
// it returns.
func (m *SessionManager) finalize(receipt *ManagedSession) {
	defer func() {
		m.mu.Lock()
		m.finalizing--
		m.mu.Unlock()
	}()
	receipt.pendingFinalizer(receipt)
}

// Settled reports whether no session holding a Voice reservation is left
// and every pending receipt handed out has finished.
func (m *SessionManager) Settled() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.finalizing > 0 {
		return false
	}
	for _, s := range m.sessions {
		if s.external || s.VoiceBudget.ReservationID != "" {
			return false
		}
	}
	return true
}

func (m *SessionManager) closePending(id string) {
	m.mu.Lock()
	s := m.sessions[id]
	var receipt *ManagedSession
	if s != nil && s.State == StatePendingWS && !s.HasWSClient {
		receipt = m.removeLocked(s)
	}
	m.mu.Unlock()
	if receipt != nil {
		m.finalize(receipt)
	}
}

func (m *SessionManager) removeLocked(s *ManagedSession) *ManagedSession {
	var receipt *ManagedSession
	if s.State == StatePendingWS && !s.HasWSClient && s.VoiceBudget.ReservationID != "" && s.pendingFinalizer != nil {
		// Only immutable admission fields belong in a pending receipt. The
		// HTTP minter may still be filling preference/credential overlays.
		receipt = &ManagedSession{ID: s.ID, AISessionID: s.AISessionID, Owner: s.Owner,
			VoiceBudget: s.VoiceBudget, State: StateClosed, pendingFinalizer: s.pendingFinalizer}
		m.finalizing++
	}
	s.pendingFinalizer = nil
	if s.pendingTimer != nil {
		s.pendingTimer.Stop()
	}
	if s.ModeAuthority != nil && !s.modeEnded && m.modeEnd != nil {
		s.modeEnded = true
		reason := s.endReason
		if reason == "" {
			reason = "socket_closed"
		}
		go m.modeEnd(s.ID, s.Owner, s.ModeAuthority, reason)
	}
	s.State = StateClosed
	delete(m.sessions, s.ID)
	m.decrementDeviceLocked(s.Owner.admissionKey())
	return receipt
}

// sweepExpiredPendingLocked reaps sessions that were minted but never
// attached within the ticket TTL. Their ticket can no longer pass
// VerifyTicket, so no WS upgrade will ever claim them — without the sweep
// every abandoned session-create (client crash, network drop after mint,
// batch-only fallback) permanently consumes a per-identity slot. Caller must
// hold m.mu.
func (m *SessionManager) sweepExpiredPendingLocked() []*ManagedSession {
	var receipts []*ManagedSession
	cutoff := m.opts.Clock().UTC().Add(-m.opts.TicketTTL)
	for _, s := range m.sessions {
		if s.external || s.State != StatePendingWS || !s.CreatedAt.Before(cutoff) {
			continue
		}
		if receipt := m.removeLocked(s); receipt != nil {
			receipts = append(receipts, receipt)
		}
	}
	return receipts
}

// decrementDeviceLocked lowers the per-device counter and drops the map
// entry at zero so byDevice does not grow one entry per distinct device
// forever. Caller must hold m.mu.
func (m *SessionManager) decrementDeviceLocked(key string) {
	if n := m.byDevice[key]; n > 1 {
		m.byDevice[key] = n - 1
	} else {
		delete(m.byDevice, key)
	}
}

// TicketExpiresAt reports when a ticket minted right now would expire. Session
// handlers surface this in their create responses so clients know how long the
// WS upgrade window stays open.
func (m *SessionManager) TicketExpiresAt() time.Time {
	return m.opts.Clock().UTC().Add(m.opts.TicketTTL)
}

// VerifyTicket validates a ticket string against its expected session ID.
// Returns nil when the ticket is cryptographically valid, un-expired, and
// bound to this sessionID. Mutates nothing; callers must follow up with
// Attach to mark the session active.
func (m *SessionManager) VerifyTicket(sessionID, ticket string) error {
	if strings.TrimSpace(ticket) == "" {
		return ErrInvalidTicket
	}
	raw, err := base64.RawURLEncoding.DecodeString(ticket)
	if err != nil || len(raw) < 8+len(sessionID)+sha256.Size {
		return ErrInvalidTicket
	}
	expiryUint := binary.BigEndian.Uint64(raw[:8])
	const maxInt64AsUint = uint64(1<<63 - 1)
	if expiryUint > maxInt64AsUint {
		return ErrInvalidTicket
	}
	expiryUnix := int64(expiryUint) // #nosec G115 -- expiryUint is checked against MaxInt64 above.
	payloadEnd := len(raw) - sha256.Size
	sid := string(raw[8:payloadEnd])
	sig := raw[payloadEnd:]

	if sid != sessionID {
		return ErrInvalidTicket
	}
	if m.opts.Clock().UTC().Unix() > expiryUnix {
		return ErrSessionExpired
	}
	want := m.hmacTicket(raw[:payloadEnd])
	if !hmac.Equal(sig, want) {
		return ErrInvalidTicket
	}
	return nil
}

// mintTicket produces a base64url-encoded ticket: 8-byte big-endian expiry +
// sessionID + HMAC-SHA256(expiry||sessionID). Kept tight to avoid bloating
// WS URLs.
func (m *SessionManager) mintTicket(sessionID string, expiry time.Time) string {
	buf := make([]byte, 8+len(sessionID))
	expiryUnix := expiry.UTC().Unix()
	if expiryUnix < 0 {
		expiryUnix = 0
	}
	binary.BigEndian.PutUint64(buf[:8], uint64(expiryUnix)) // #nosec G115 -- negative expiries are clamped to zero above.
	copy(buf[8:], sessionID)
	mac := m.hmacTicket(buf)
	out := make([]byte, len(buf)+len(mac))
	copy(out, buf)
	copy(out[len(buf):], mac)
	return base64.RawURLEncoding.EncodeToString(out)
}

func (m *SessionManager) hmacTicket(buf []byte) []byte {
	h := hmac.New(sha256.New, m.opts.TicketSecret)
	h.Write(buf)
	return h.Sum(nil)
}

const (
	// Gateway signs either a network subject or a verified account.
	// Rotating device hints cannot take more slots in either case.
	maxVoiceContinuityActivePerSubject = 12
	// A full burst of 100 tickets may be prepared without spending
	// any provider slots. Bound aggregate memory across subjects too.
	maxVoiceContinuityPreparedPerSubject = 120
	maxVoiceContinuityPrepared           = 4 * maxVoiceContinuityPreparedPerSubject
)

type voiceContinuityCounts struct {
	prepared, active, totalPrepared, totalActive int
}

func (m *SessionManager) voiceContinuityCountsLocked(subject string) (counts voiceContinuityCounts) {
	for _, session := range m.sessions {
		if !session.Owner.VoiceInDoubt {
			continue
		}
		if session.conversationStarted {
			counts.totalActive++
			if session.Owner.UserID == subject {
				counts.active++
			}
		} else {
			counts.totalPrepared++
			if session.Owner.UserID == subject {
				counts.prepared++
			}
		}
	}
	return counts
}

// admitPreparedLocked applies the admission caps to a new session. A grace
// admission skips the per-device and per-account device caps, because those
// are the person's own soft quota and the golden rules never refuse a speaking
// user for them (D-2026-12-09-02); the global abuse ceiling and a draining
// server still apply.
func (m *SessionManager) admitPreparedLocked(owner Identity, grace bool) error {
	if owner.VoiceInDoubt {
		counts := m.voiceContinuityCountsLocked(owner.UserID)
		limit := maxVoiceContinuityPreparedPerSubject
		if m.opts.MaxPreparedPerIdentitySessions <= 0 {
			// A surface charging tickets to the global pool must leave
			// capacity for other networks, including signed-in callers.
			limit = min(limit, max(1, m.opts.MaxGlobalSessions/4))
		}
		if counts.prepared >= limit || counts.totalPrepared >= maxVoiceContinuityPrepared {
			return ErrGlobalLimitExceeded
		}
	}
	if m.draining {
		return ErrDraining
	}

	// With separate prepared-session admission the global ceiling counts
	// running conversations only (StartConversation); a prepared or idle
	// session never takes global capacity (D-2026-10-26-14).
	if m.opts.MaxPreparedPerIdentitySessions <= 0 && len(m.sessions) >= m.opts.MaxGlobalSessions {
		return ErrGlobalLimitExceeded
	}
	key := owner.admissionKey()
	atLimit := !grace && m.byDevice[key] >= m.sessionCapLocked(owner)
	// The restricted public-guide identity is not an account. Its verified
	// anonymous role retains the existing total-session cap, even though the
	// public and account routes share this manager.
	if m.opts.MaxPreparedPerIdentitySessions > 0 && owner.Role != "anonymous" {
		prepared, _ := m.conversationCountsLocked(key)
		atLimit = !grace && prepared >= m.opts.MaxPreparedPerIdentitySessions
	}
	if atLimit {
		return ErrIdentityLimitExceeded
	}
	if !grace && m.byDevice[key] == 0 && owner.Role != "anonymous" && m.devicesLocked(owner.UserID) >= m.opts.MaxDevicesPerAccount {
		return ErrAccountDeviceLimitExceeded
	}

	return nil
}

// SetAdmissionBarrier is installed at boot only when external occupancy cannot
// yet be reconstructed. An absent optional schema installs no barrier.
func (m *SessionManager) SetAdmissionBarrier(check func() error) {
	m.mu.Lock()
	m.admissionBarrier = check
	m.mu.Unlock()
}
func (m *SessionManager) admissionReady() error {
	m.mu.RLock()
	check := m.admissionBarrier
	m.mu.RUnlock()
	if check != nil {
		return check()
	}
	return nil
}

// ReserveExternal shares ordinary prepared/device/account caps and reservation
// replay protection. The caller installs the durable deadline with SetExternalExpiry.
func (m *SessionManager) ReserveExternal(id string, owner Identity, budget VoiceBudget, stop func()) error {
	return m.reserveExternal(id, owner, budget, stop, budget.Grace)
}

// ReserveExternalGrace shares ReserveExternal's claim and owner checks but
// admits past the owner's own per-device and per-account device caps. Those are
// soft quota and never refuse a speaking user (D-2026-12-09-02); the
// reservation itself is unchanged, so it still settles exactly once.
func (m *SessionManager) ReserveExternalGrace(id string, owner Identity, budget VoiceBudget, stop func()) error {
	return m.reserveExternal(id, owner, budget, stop, true)
}

func (m *SessionManager) reserveExternal(id string, owner Identity, budget VoiceBudget, stop func(), grace bool) error {
	// External (remote) media has no conversation-start activation.
	if budget.Deferred {
		return ErrVoiceBudgetUnavailable
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.sessions[id]; exists {
		return ErrSessionAlreadyActive
	}
	if err := m.admitPreparedLocked(owner, grace); err != nil {
		return err
	}
	if err := m.claimVoiceBudgetLocked(budget); err != nil {
		return err
	}
	m.sessions[id] = &ManagedSession{ID: id, Owner: owner, CreatedAt: m.opts.Clock(), State: StatePendingWS, external: true, stopConversation: stop}
	m.byDevice[owner.admissionKey()]++
	return nil
}
func (m *SessionManager) StartExternal(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[id]
	if s == nil || !s.external {
		return ErrSessionNotFound
	}
	s.State = StateActive
	s.HasWSClient = true
	return m.startConversationLocked(id, false)
}

// ClaimExternalBudget shares the ordinary renewal claim guard. A durable
// journal reservation key additionally prevents replay across process restart.
func (m *SessionManager) ClaimExternalBudget(budget VoiceBudget) error {
	if budget.Deferred {
		return ErrVoiceBudgetUnavailable
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.claimVoiceBudgetLocked(budget)
}

// RestoreExternal installs a durable obligation even above today's caps. New
// admissions see that occupancy and fail until reconciliation releases it.
func (m *SessionManager) RestoreExternal(id string, owner Identity, active bool, budgets []VoiceBudget, stop func()) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if old := m.sessions[id]; old != nil {
		if old.external {
			return nil
		}
		return ErrSessionAlreadyActive
	}
	s := &ManagedSession{ID: id, Owner: owner, CreatedAt: m.opts.Clock(), State: StatePendingWS, external: true, stopConversation: stop}
	if active {
		s.State = StateActive
		s.HasWSClient = true
		s.conversationStarted = true
	}
	m.sessions[id] = s
	m.byDevice[owner.admissionKey()]++
	if m.voiceBudgetClaims == nil {
		m.voiceBudgetClaims = map[string]int64{}
	}
	for _, b := range budgets {
		m.voiceBudgetClaims[b.ReservationID] = b.ExpiresAt
	}
	return nil
}
func (m *SessionManager) ReleaseExternal(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.sessions[id]; s != nil && s.external {
		m.removeLocked(s)
	}
}

// SetExternalExpiry releases capacity at the hard deadline before invoking the
// accounting callback. A slow ledger can never extend shared occupancy. Renewal
// replaces the timer; a stale callback checks the exact generation under mu.
func (m *SessionManager) SetExternalExpiry(id string, expiry time.Time, expired func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[id]
	if s == nil || !s.external {
		return
	}
	if s.pendingTimer != nil {
		s.pendingTimer.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(time.Until(expiry), func() {
		m.mu.Lock()
		current := m.sessions[id]
		if current != s || s.pendingTimer != timer {
			m.mu.Unlock()
			return
		}
		m.removeLocked(s)
		m.mu.Unlock()
		expired()
	})
	s.pendingTimer = timer
}
