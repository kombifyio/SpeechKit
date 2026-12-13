package cloudlink

import (
	"context"
	"fmt"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
)

// Closed remediation action vocabulary for the governed edge-device channel.
// Anything outside these four actions is refused fail-closed; the device
// never runs a shell command on a remote instruction.
const (
	ActionCollectDiagnostics      = "collect_diagnostics"
	ActionResyncSettings          = "resync_settings"
	ActionRestartAssistantService = "restart_assistant_service"
	ActionRebootSafe              = "reboot_safe"
)

const (
	remediationCacheMax        = 64
	remediationMaxSummaryUTF16 = 512
	remediationHandlerTimeout  = 10 * time.Second
)

var remediationIDPattern = regexp.MustCompile(`^rem_[0-9a-f]{24}$`)

// PendingRemediation is one queued governed action handed to the device in a
// check-in response. Pull only: the Gateway never calls the device.
type PendingRemediation struct {
	RemediationID string `json:"remediation_id"`
	Action        string `json:"action"`
	RequestedAt   string `json:"requested_at,omitempty"`
	ExpiresAt     string `json:"expires_at,omitempty"`
}

// RemediationAck is the terminal outcome reported back on the next check-in
// as remediation_result. It carries exactly the Gateway-validated fields.
type RemediationAck struct {
	RemediationID string `json:"remediation_id"`
	Status        string `json:"status"`
	ResultCode    string `json:"result_code,omitempty"`
	ResultSummary string `json:"result_summary,omitempty"`
}

// RemediationOutcome is the operator view of the last handled remediation,
// exposed on Status. It adds the action and completion time to the ack.
type RemediationOutcome struct {
	RemediationID string    `json:"remediation_id"`
	Action        string    `json:"action"`
	Status        string    `json:"status"`
	ResultCode    string    `json:"result_code,omitempty"`
	ResultSummary string    `json:"result_summary,omitempty"`
	CompletedAt   time.Time `json:"completed_at"`
}

// RemediationHooks are the host-provided handlers for the closed actions.
// A nil hook falls back to the safe default in executeRemediation: diagnostics
// and resync collect sanitised local state, restart and reboot fail closed.
type RemediationHooks struct {
	CollectDiagnostics      func(context.Context) (string, error)
	ResyncSettings          func(context.Context) (string, error)
	RestartAssistantService func(context.Context) (string, error)
	RebootSafe              func(context.Context) (string, error)
}

type remediationCacheEntry struct {
	ack     RemediationAck
	outcome RemediationOutcome
}

// isValidRemediationID mirrors the Gateway receipt id shape.
func isValidRemediationID(id string) bool {
	return remediationIDPattern.MatchString(id)
}

// sanitizeResultCode lowercases and strips a code to the Gateway shape
// ^[a-z0-9][a-z0-9_.-]{0,63}$, returning "" when nothing valid remains.
func sanitizeResultCode(code string) string {
	code = strings.ToLower(strings.TrimSpace(code))
	var b strings.Builder
	for _, r := range code {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '.', r == '-':
			b.WriteRune(r)
		}
	}
	out := b.String()
	// The first character must be alphanumeric.
	out = strings.TrimLeft(out, "_.-")
	if len(out) > 64 {
		out = out[:64]
	}
	if out == "" {
		return ""
	}
	return out
}

// sanitizeResultSummary makes hook output safe for the Gateway wire: \r, \n
// and \t become spaces, other control runes (<0x20, 0x7f) are removed,
// whitespace runs collapse to one space, ends are trimmed and the result is
// truncated cleanly to at most 512 UTF-16 code units (matching JS String.length
// in Gateway strictText) without splitting UTF-8.
func sanitizeResultSummary(s string) string {
	var b strings.Builder
	lastSpace := true // also trims leading whitespace
	for _, r := range s {
		switch {
		case r == '\r' || r == '\n' || r == '\t':
			if !lastSpace {
				b.WriteRune(' ')
				lastSpace = true
			}
		case r < 0x20 || r == 0x7f:
			// drop other control runes
		case unicode.IsSpace(r):
			if !lastSpace {
				b.WriteRune(' ')
				lastSpace = true
			}
		default:
			b.WriteRune(r)
			lastSpace = false
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return ""
	}
	var clipped strings.Builder
	units := 0
	for _, r := range out {
		u := utf16.RuneLen(r)
		if u <= 0 {
			continue
		}
		if units+u > remediationMaxSummaryUTF16 {
			break
		}
		clipped.WriteRune(r)
		units += u
	}
	return strings.TrimSpace(clipped.String())
}

func (m *Manager) remediationReport() Report {
	if m.report != nil {
		return m.report()
	}
	return Report{Version: m.version}
}

func defaultDiagnosticsSummary(m *Manager) string {
	r := m.remediationReport()
	version := firstNonEmpty(r.Version, m.version, "dev")
	lan := "no"
	if strings.TrimSpace(r.LANURL) != "" {
		lan = "yes"
	}
	modes := strings.Join(nonEmptyStrings(r.Modes), ",")
	if modes == "" {
		modes = "none"
	}
	return fmt.Sprintf("version=%s arch=%s modes=%s lan_url_configured=%s", version, runtime.GOARCH, modes, lan)
}

func defaultResyncSummary(m *Manager) string {
	r := m.remediationReport()
	lan := "no"
	if strings.TrimSpace(r.LANURL) != "" {
		lan = "yes"
	}
	modes := strings.Join(nonEmptyStrings(r.Modes), ",")
	if modes == "" {
		modes = "none"
	}
	return fmt.Sprintf("reported state refreshed modes=%s lan_url_configured=%s", modes, lan)
}

func nonEmptyStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if v := strings.TrimSpace(s); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func makeRemediationAckOutcome(id, action, status, code, summary string, completedAt time.Time) (*RemediationAck, *RemediationOutcome) {
	code = sanitizeResultCode(code)
	summary = sanitizeResultSummary(summary)
	ack := &RemediationAck{RemediationID: id, Status: status, ResultCode: code, ResultSummary: summary}
	outcome := &RemediationOutcome{
		RemediationID: id,
		Action:        action,
		Status:        status,
		ResultCode:    code,
		ResultSummary: summary,
		CompletedAt:   completedAt,
	}
	return ack, outcome
}

// executeRemediation runs one pending remediation fail-closed, records its
// outcome in the bounded dedup cache and queues the ack when the link is still
// active and unchanged (same linkIdentity and remediationEpoch). It returns
// true when an ack was queued for immediate follow-up check-in.
func (m *Manager) executeRemediation(ctx context.Context, pending *PendingRemediation, link string) bool {
	now := time.Now().UTC()
	if pending == nil || !isValidRemediationID(pending.RemediationID) {
		id, action := "", ""
		if pending != nil {
			id, action = pending.RemediationID, pending.Action
		}
		_, outcome := makeRemediationAckOutcome(id, action, "failed", "invalid_remediation_id", "remediation_id is not a valid receipt id", now)
		if m.stillLinkedTo(link) {
			m.mu.Lock()
			if m.remediationLink == "" || m.remediationLink == link {
				oc := *outcome
				m.lastRemediation = &oc
			}
			m.mu.Unlock()
		}
		return false
	}
	id := pending.RemediationID
	action := pending.Action

	// Bounded deduplication with in-flight reservation, scoped to the current link.
	m.mu.Lock()
	if m.remediationLink != "" && link != "" && m.remediationLink != link {
		m.remediationCache = make(map[string]remediationCacheEntry)
		m.remediationOrder = nil
		m.remediationInFlight = make(map[string]struct{})
		m.remediationEpoch++
	}
	if link != "" {
		m.remediationLink = link
	}
	if m.remediationCache == nil {
		m.remediationCache = make(map[string]remediationCacheEntry)
	}
	if m.remediationInFlight == nil {
		m.remediationInFlight = make(map[string]struct{})
	}
	if entry, ok := m.remediationCache[id]; ok {
		ac := entry.ack
		oc := entry.outcome
		m.lastRemediation = &oc
		m.pendingAck = &ac
		m.pendingAckLink = link
		m.mu.Unlock()
		return true
	}
	if _, running := m.remediationInFlight[id]; running {
		// Another concurrent CheckIn is already executing this remediation_id.
		m.mu.Unlock()
		return false
	}
	m.remediationInFlight[id] = struct{}{}
	epoch := m.remediationEpoch
	hooks := m.remediationHooks
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		if m.remediationEpoch == epoch {
			delete(m.remediationInFlight, id)
		}
		m.mu.Unlock()
	}()

	finish := func(status, code, summary string) bool {
		ack, outcome := makeRemediationAckOutcome(id, action, status, code, summary, now)
		return m.commitRemediationResult(link, epoch, *ack, *outcome)
	}

	// Closed allowlist: never run a hook (and never a shell) for anything else.
	switch action {
	case ActionCollectDiagnostics, ActionResyncSettings, ActionRestartAssistantService, ActionRebootSafe:
	default:
		return finish("failed", "unsupported_action", "action is outside the closed remediation allowlist")
	}

	// Expiry: an expired or unparseable expires_at fails closed without executing.
	if rawExpiry := strings.TrimSpace(pending.ExpiresAt); rawExpiry != "" {
		expiresAt, err := time.Parse(time.RFC3339, rawExpiry)
		if err != nil {
			return finish("failed", "invalid_expires_at", "remediation expires_at is not a valid RFC3339 timestamp")
		}
		if now.After(expiresAt) {
			return finish("failed", "remediation_expired", "remediation expired before execution")
		}
	}

	runHook := func(hook func(context.Context) (string, error), failCode, okCode, failSummary, okSummary string) bool {
		summary, err := hook(ctx)
		if err != nil {
			text := summary
			if strings.TrimSpace(text) == "" {
				text = err.Error()
			}
			if strings.TrimSpace(text) == "" {
				text = failSummary
			}
			return finish("failed", failCode, text)
		}
		if strings.TrimSpace(summary) == "" {
			summary = okSummary
		}
		return finish("succeeded", okCode, summary)
	}

	switch action {
	case ActionCollectDiagnostics:
		if hooks.CollectDiagnostics != nil {
			return runHook(hooks.CollectDiagnostics, "diagnostics_failed", "diagnostics_collected", "diagnostics hook failed", "diagnostics collected")
		}
		return finish("succeeded", "diagnostics_collected", defaultDiagnosticsSummary(m))
	case ActionResyncSettings:
		if hooks.ResyncSettings != nil {
			return runHook(hooks.ResyncSettings, "settings_resync_failed", "settings_resynced", "settings resync hook failed", "reported state refreshed")
		}
		return finish("succeeded", "settings_resynced", defaultResyncSummary(m))
	case ActionRestartAssistantService:
		if hooks.RestartAssistantService != nil {
			return runHook(hooks.RestartAssistantService, "restart_failed", "assistant_service_restarted", "assistant service restart hook failed", "assistant service restart requested")
		}
		return finish("failed", "restart_hook_unavailable", "no managed assistant restart hook is wired in this runtime")
	case ActionRebootSafe:
		if hooks.RebootSafe != nil {
			return runHook(hooks.RebootSafe, "reboot_failed", "reboot_initiated", "reboot hook failed", "safe reboot requested")
		}
		return finish("failed", "reboot_not_supported_in_server", "speechkit-server runs as an unprivileged service and cannot reboot the host OS")
	}
	return finish("failed", "unsupported_action", "action is outside the closed remediation allowlist")
}

func (m *Manager) stillLinkedTo(link string) bool {
	if link == "" {
		return false
	}
	cred, err := loadCredential(m.settings.StateDir)
	return err == nil && cred != nil && linkIdentity(cred) == link && m.credentialMismatch(cred) == ""
}

// commitRemediationResult atomically stores the dedup entry, lastRemediation
// and pendingAck only if the link credential on disk is unchanged and Unlink
// has not advanced remediationEpoch while the hook was running.
func (m *Manager) commitRemediationResult(link string, epoch uint64, ack RemediationAck, outcome RemediationOutcome) bool {
	if !m.stillLinkedTo(link) {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.remediationEpoch != epoch || (m.remediationLink != "" && m.remediationLink != link) {
		return false
	}
	if m.remediationCache == nil {
		m.remediationCache = make(map[string]remediationCacheEntry)
	}
	id := ack.RemediationID
	if _, exists := m.remediationCache[id]; !exists {
		m.remediationOrder = append(m.remediationOrder, id)
		for len(m.remediationOrder) > remediationCacheMax {
			oldest := m.remediationOrder[0]
			m.remediationOrder = m.remediationOrder[1:]
			delete(m.remediationCache, oldest)
		}
	}
	m.remediationCache[id] = remediationCacheEntry{ack: ack, outcome: outcome}
	oc := outcome
	ac := ack
	m.lastRemediation = &oc
	m.pendingAck = &ac
	m.pendingAckLink = link
	return true
}

// clearRemediationStateLocked clears all remediation receipts and advances the
// epoch so any in-flight hook cannot repopulate cache or queue an ack after
// Unlink. Caller holds mu.
func (m *Manager) clearRemediationStateLocked() {
	m.remediationEpoch++
	m.pendingAck = nil
	m.pendingAckLink = ""
	m.lastRemediation = nil
	m.remediationLink = ""
	m.remediationInFlight = make(map[string]struct{})
	m.remediationCache = make(map[string]remediationCacheEntry)
	m.remediationOrder = nil
}
