// Package localization resolves stable SpeechKit message IDs against the
// repository-owned locale catalogs.
//
// Stability: Stable — no breaking change without a minor version bump and a changelog callout.
package localization

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"golang.org/x/text/language"
)

// MessageID is a stable semantic identifier for customer-facing prose.
type MessageID string

// Message IDs that Go code resolves directly. Each must also appear in
// messageIDs and in every embedded catalog; the package panics at init
// otherwise.
const (
	// DesktopCaptureBusy tells the user the current recording must finish or
	// be cancelled before switching modes.
	DesktopCaptureBusy MessageID = "desktop.capture.busy"

	// Home Assistant smart-home command outcomes reported by the Companion
	// voice skill.
	CompanionHomeAssistantNotConfigured MessageID = "companion.home_assistant.not_configured"
	CompanionHomeAssistantCommandEmpty  MessageID = "companion.home_assistant.command.empty"
	CompanionHomeAssistantNotMatched    MessageID = "companion.home_assistant.command.not_matched"
	CompanionHomeAssistantRejected      MessageID = "companion.home_assistant.command.rejected"
	CompanionHomeAssistantUnavailable   MessageID = "companion.home_assistant.unavailable"

	// Network-scope display names shown wherever a scope is named to the user.
	PrivacyScopeOpenName         MessageID = "sk.privacy.scope.open"
	PrivacyScopeLocalNetworkName MessageID = "sk.privacy.scope.local_network"
	PrivacyScopeDeviceOnlyName   MessageID = "sk.privacy.scope.device_only"

	// Disabled-reason prose for the stable reason IDs attached by the
	// network-scope policy (see NetworkScopeReason* in pkg/speechkit).
	PrivacyDisabledCloudProvider   MessageID = "sk.privacy.disabled.cloud_provider"
	PrivacyDisabledLocalService    MessageID = "sk.privacy.disabled.local_service_in_device_only"
	PrivacyDisabledServerScope     MessageID = "sk.privacy.disabled.server_in_device_only"
	PrivacyDisabledServerNotLocal  MessageID = "sk.privacy.disabled.server_url_not_local"
	PrivacyDisabledAgentBridge     MessageID = "sk.privacy.disabled.agent_bridge"
	PrivacyDisabledHomeAssistant   MessageID = "sk.privacy.disabled.home_assistant"
	PrivacyDisabledEdgeBeta        MessageID = "sk.privacy.disabled.edge_beta"
	PrivacyDisabledSetupTraffic    MessageID = "sk.privacy.disabled.setup_traffic"
	PrivacyDisabledTelemetry       MessageID = "sk.privacy.disabled.telemetry"
	PrivacyDisabledCloudAccount    MessageID = "sk.privacy.disabled.cloud_account"
	PrivacyDisabledVoiceAgentCloud MessageID = "sk.privacy.disabled.voice_agent_cloud"

	// Retention-scope display names and disabled reasons (see RetentionScope
	// and RetentionScopeReason* in pkg/speechkit). The retention axis is
	// orthogonal to the network scope: it says what outlives the work, not
	// where the process may reach.
	PrivacyRetentionRetainName      MessageID = "sk.privacy.retention.retain"
	PrivacyRetentionEphemeralName   MessageID = "sk.privacy.retention.ephemeral"
	PrivacyDisabledRetentionEphemer MessageID = "sk.privacy.disabled.retention_ephemeral"
	PrivacyDisabledProviderRetains  MessageID = "sk.privacy.disabled.provider_retains"

	// Provider-allowlist disabled reasons (see PolicyReason* in
	// pkg/speechkit): a provider the administrator's allowlist does not name,
	// and a cloud provider a managed host refuses without a machine policy.
	PolicyDisabledProvider        MessageID = "sk.policy.disabled.provider"
	PolicyDisabledNoMachinePolicy MessageID = "sk.policy.disabled.no_machine_policy"

	// Teams transcript preflight outcomes and the reasons a transcript paste is
	// refused (see app/internal/desktop/microsoft365). One stable ID each; the
	// control plane answers with the ID and the client localizes it.
	MeetingPreflightReady                MessageID = "sk.meeting.preflight.ready"
	MeetingPreflightNoTeamsMeeting       MessageID = "sk.meeting.preflight.no_teams_meeting"
	MeetingPreflightSignedOut            MessageID = "sk.meeting.preflight.signed_out"
	MeetingPreflightAdminConsentRequired MessageID = "sk.meeting.preflight.admin_consent_required"
	MeetingPreflightTenantDisabled       MessageID = "sk.meeting.preflight.tenant_disabled"
	MeetingPreflightDisabled             MessageID = "sk.meeting.preflight.disabled"
	MeetingPreflightUnavailable          MessageID = "sk.meeting.preflight.unavailable"
	MeetingPasteRefusedGrantMissing      MessageID = "sk.meeting.paste.refused.grant_missing"
	MeetingPasteRefusedImportOff         MessageID = "sk.meeting.paste.refused.import_off"
	MeetingPasteRefusedPasteOff          MessageID = "sk.meeting.paste.refused.paste_off"
	MeetingPasteRefusedNotFinished       MessageID = "sk.meeting.paste.refused.not_finished"
	MeetingPasteRefusedTranscriptPresent MessageID = "sk.meeting.paste.refused.transcript_present"
	MeetingPasteRefusedTooLarge          MessageID = "sk.meeting.paste.refused.too_large"
	MeetingPasteRefusedUnreadable        MessageID = "sk.meeting.paste.refused.unreadable"

	// Meeting Mode screenshot status prose. These mirror the stable status
	// codes emitted by app/internal/meetingsnapshot so the device UI can surface
	// selecting/capturing/saving/saved/cancelled/error accessibly and
	// translated. Captures stay local; none of these strings name a window.
	MeetingSnapshotSelecting MessageID = "meeting.snapshot.selecting"
	MeetingSnapshotCapturing MessageID = "meeting.snapshot.capturing"
	MeetingSnapshotSaving    MessageID = "meeting.snapshot.saving"
	MeetingSnapshotSaved     MessageID = "meeting.snapshot.saved"
	MeetingSnapshotCancelled MessageID = "meeting.snapshot.cancelled"
	MeetingSnapshotError     MessageID = "meeting.snapshot.error"
	MeetingSnapshotProtected MessageID = "meeting.snapshot.protected"
	MeetingSnapshotDenied    MessageID = "meeting.snapshot.denied"

	// VoiceAgentTurnNotUnderstood is spoken when somebody clearly said something
	// and no recogniser found words in it (pkg/speechkit/voiceagent/cascaded). It
	// ends in a question, so a client keeps listening for the repeat.
	VoiceAgentTurnNotUnderstood MessageID = "voiceagent.turn.not_understood"

	// Notes export statuses (see app/host/meetingexport): one
	// stable ID per state of the export of a meeting to a target such as
	// OneNote, plus the warning a failed export carries while it keeps the
	// meeting's raw material. None of them names a meeting or a destination.
	ExportPending               MessageID = "sk.export.pending"
	ExportSynced                MessageID = "sk.export.synced"
	ExportSignedOut             MessageID = "sk.export.signed_out"
	ExportConsentRequired       MessageID = "sk.export.consent_required"
	ExportDestinationGone       MessageID = "sk.export.destination_gone"
	ExportDestinationFull       MessageID = "sk.export.destination_full"
	ExportDestinationNotAllowed MessageID = "sk.export.destination_not_allowed"
	ExportTooLarge              MessageID = "sk.export.too_large"
	ExportThrottled             MessageID = "sk.export.throttled"
	ExportUnavailable           MessageID = "sk.export.unavailable"
	ExportFailed                MessageID = "sk.export.failed"
	ExportTargetUnavailable     MessageID = "sk.export.target_unavailable"
	ExportNoDestination         MessageID = "sk.export.no_destination"
	ExportReviewNotReady        MessageID = "sk.export.review_not_ready"
	ExportKeptUntilSynced       MessageID = "sk.export.kept_until_synced"

	// Headings the export renderers add to a page, in the review's language.
	ExportLabelBrief       MessageID = "sk.export.label.brief"
	ExportLabelNotes       MessageID = "sk.export.label.notes"
	ExportLabelCitations   MessageID = "sk.export.label.citations"
	ExportLabelScreenshots MessageID = "sk.export.label.screenshots"
	ExportLabelScreenshot  MessageID = "sk.export.label.screenshot"
)

var messageIDs = []MessageID{
	"desktop.setup.check_title",
	"desktop.setup.files_ready",
	"desktop.setup.files_downloading",
	"desktop.setup.files_missing",
	"desktop.setup.runtime_ready",
	"desktop.setup.runtime_pending",
	"desktop.setup.mic_available",
	"desktop.setup.mic_verified",
	"desktop.setup.mic_missing",
	"desktop.setup.mic_default",
	"desktop.setup.devices_failed",
	"desktop.setup.device_failed",
	"desktop.setup.devices_retry",
	"desktop.setup.readiness_failed",
	"desktop.setup.refresh",
	"desktop.setup.cancel",
	"desktop.setup.probe_start",
	"desktop.setup.probe_speaking",
	"desktop.setup.probe_privacy",
	"desktop.setup.probe_untested",
	"desktop.setup.probe_success",
	"desktop.setup.probe_busy",
	"desktop.setup.probe_unready",
	"desktop.setup.probe_cancelled",
	"desktop.setup.probe_timeout",
	"desktop.setup.probe_capture_failed",
	"desktop.setup.probe_empty",
	"desktop.setup.probe_failed",
	"desktop.setup.probe_method",
	"desktop.setup.transcript",
	"desktop.setup.save_failed",
	"desktop.setup.review_title",
	"desktop.setup.back_local",
	"desktop.setup.save_open",
	"desktop.setup.download_finished",
	"desktop.route.title",
	"desktop.route.device",
	"desktop.route.device_hint",
	"desktop.route.server_hint",
	"desktop.route.server_configured",
	"desktop.route.primary",
	"desktop.route.fallback",
	"desktop.route.no_fallback",
	"desktop.route.unknown",
	"desktop.route.ready",
	"desktop.route.not_ready",
	"desktop.route.unavailable",
	"desktop.route.refresh",
	"desktop.route.distinct",
	"desktop.route.scope",
	"desktop.route.server_fallback",
	"desktop.meeting.summary_preflight_signed_out",
	"desktop.meeting.summary_preflight_no_grant",
	"desktop.meeting.summary_preflight_no_model",
	"desktop.meeting.summary_preflight_degraded",
	"desktop.meeting.summary_fix_action",
	"desktop.meeting.summary_error_authentication",
	"desktop.meeting.summary_error_consent",
	"desktop.meeting.summary_error_quota",
	"desktop.meeting.summary_error_configuration",
	"desktop.meeting.summary_error_retrying",
	"desktop.meeting.summary_error_permanent",
	DesktopCaptureBusy,
	"desktop.hint.setup",
	"desktop.hint.mode_off",
	"desktop.hint.mode_dictation",
	"desktop.hint.model_missing",
	"desktop.hint.engine_missing",
	"desktop.hint.engine_down",
	"desktop.hint.engine_starting",
	"desktop.hint.service_missing",
	"desktop.hint.mic_missing",
	"desktop.hint.mic_blocked",
	"desktop.hint.mic_busy",
	"desktop.hint.mic_failed",
	"desktop.hint.mic_lost",
	"desktop.hint.nothing_heard",
	"desktop.hint.recognition_failed",
	"desktop.hint.password_field",
	"desktop.hint.not_inserted",
	"desktop.hint.insert_unsure",
	"desktop.hint.history_failed",
	"desktop.hint.meeting_running",
	"desktop.hint.assist_model_missing",
	"desktop.hint.voice_agent_model_missing",
	"desktop.hint.voice_agent_privacy",
	"desktop.hint.voice_agent_hold",
	"desktop.hint.policy_blocked",
	"desktop.hint.quota",
	"desktop.hint.key_invalid",
	"desktop.hint.llm_down",
	"desktop.hint.model_unavailable",
	"desktop.hint.offline",
	"desktop.hint.answer_failed",
	"desktop.hint.cancelled",
	"desktop.hint.start_failed",
	"desktop.hint.action_settings",
	"desktop.hint.action_model",
	"desktop.hint.action_microphone",
	"desktop.hint.action_system",
	"desktop.hint.action_copy",
	CompanionHomeAssistantNotConfigured,
	CompanionHomeAssistantCommandEmpty,
	CompanionHomeAssistantNotMatched,
	CompanionHomeAssistantRejected,
	CompanionHomeAssistantUnavailable,
	PrivacyScopeOpenName,
	PrivacyScopeLocalNetworkName,
	PrivacyScopeDeviceOnlyName,
	PrivacyDisabledCloudProvider,
	PrivacyDisabledLocalService,
	PrivacyDisabledServerScope,
	PrivacyDisabledServerNotLocal,
	PrivacyDisabledAgentBridge,
	PrivacyDisabledHomeAssistant,
	PrivacyDisabledEdgeBeta,
	PrivacyDisabledSetupTraffic,
	PrivacyDisabledTelemetry,
	PrivacyDisabledCloudAccount,
	PrivacyDisabledVoiceAgentCloud,
	PrivacyRetentionRetainName,
	PrivacyRetentionEphemeralName,
	PrivacyDisabledRetentionEphemer,
	PrivacyDisabledProviderRetains,
	PolicyDisabledProvider,
	PolicyDisabledNoMachinePolicy,
	MeetingPreflightReady,
	MeetingPreflightNoTeamsMeeting,
	MeetingPreflightSignedOut,
	MeetingPreflightAdminConsentRequired,
	MeetingPreflightTenantDisabled,
	MeetingPreflightDisabled,
	MeetingPreflightUnavailable,
	MeetingPasteRefusedGrantMissing,
	MeetingPasteRefusedImportOff,
	MeetingPasteRefusedPasteOff,
	MeetingPasteRefusedNotFinished,
	MeetingPasteRefusedTranscriptPresent,
	MeetingPasteRefusedTooLarge,
	MeetingPasteRefusedUnreadable,
	MeetingSnapshotSelecting,
	MeetingSnapshotCapturing,
	MeetingSnapshotSaving,
	MeetingSnapshotSaved,
	MeetingSnapshotCancelled,
	MeetingSnapshotError,
	MeetingSnapshotProtected,
	MeetingSnapshotDenied,
	VoiceAgentTurnNotUnderstood,
	ExportPending,
	ExportSynced,
	ExportSignedOut,
	ExportConsentRequired,
	ExportDestinationGone,
	ExportDestinationFull,
	ExportDestinationNotAllowed,
	ExportTooLarge,
	ExportThrottled,
	ExportUnavailable,
	ExportFailed,
	ExportTargetUnavailable,
	ExportNoDestination,
	ExportReviewNotReady,
	ExportKeptUntilSynced,
	ExportLabelBrief,
	ExportLabelNotes,
	ExportLabelCitations,
	ExportLabelScreenshots,
	ExportLabelScreenshot,
}

var supportedLocales = []string{"en", "de", "es", "zh-Hans", "hi", "ar"}

// Review state per catalog lives in docs/localization/review-evidence.md
// (locale, sha256, review_state, reviewer, date). review_evidence_test.go
// fails when a catalog changes without its evidence row changing with it, so
// a non-English catalog is never silently presented as human-reviewed; rows
// marked "proposal" are machine translations awaiting a named reviewer.
//
//go:embed catalogs/*.json
var catalogFiles embed.FS

var catalogs = mustLoadCatalogs()

// SupportedLocales returns the initial SpeechKit locale set. English is the
// source locale and final fallback.
func SupportedLocales() []string {
	return append([]string(nil), supportedLocales...)
}

// ResolveLocale performs deterministic BCP-47 negotiation for the registered
// catalogs. Supported regional variants fall back to their registered base
// language. Simplified Chinese variants resolve to zh-Hans; traditional
// Chinese and unsupported languages fall back to English.
func ResolveLocale(locale string) string {
	locale = strings.TrimSpace(locale)
	if locale == "" {
		return "en"
	}
	tag, err := language.Parse(locale)
	if err != nil {
		return "en"
	}
	base, _ := tag.Base()
	switch base.String() {
	case "en", "de", "es", "hi", "ar":
		return base.String()
	case "zh":
		_, rawScript, _ := tag.Raw()
		if rawScript.String() != "Zzzz" {
			if rawScript.String() == "Hans" {
				return "zh-Hans"
			}
			return "en"
		}
		script, confidence := tag.Script()
		if confidence != language.No && script.String() == "Hans" {
			return "zh-Hans"
		}
		return "en"
	default:
		return "en"
	}
}

// Message is one catalog result with the negotiated locale that must also be
// used for result metadata and TTS.
type Message struct {
	ID     MessageID
	Locale string
	Text   string
}

// Resolve negotiates the locale once and resolves id from that exact catalog.
func Resolve(locale string, id MessageID) Message {
	resolvedLocale := ResolveLocale(locale)
	text := catalogs[resolvedLocale][id]
	if text == "" {
		resolvedLocale = "en"
		text = catalogs[resolvedLocale][id]
	}
	return Message{ID: id, Locale: resolvedLocale, Text: text}
}

// Text returns the localized text for id. Missing locale entries fall back to
// English. An unknown message ID returns an empty string so callers cannot
// accidentally surface the identifier itself as customer prose.
func Text(locale string, id MessageID) string {
	return Resolve(locale, id).Text
}

func mustLoadCatalogs() map[string]map[MessageID]string {
	loaded := make(map[string]map[MessageID]string, len(supportedLocales))
	for _, locale := range supportedLocales {
		path := fmt.Sprintf("catalogs/%s.json", locale)
		raw, err := catalogFiles.ReadFile(path)
		if err != nil {
			panic(fmt.Sprintf("speechkit localization: read %s: %v", path, err))
		}
		catalog, err := decodeCatalog(raw)
		if err != nil {
			panic(fmt.Sprintf("speechkit localization: decode %s: %v", path, err))
		}
		if len(catalog) != len(messageIDs) {
			panic(fmt.Sprintf("speechkit localization: %s contains %d messages, want %d", path, len(catalog), len(messageIDs)))
		}
		for _, id := range messageIDs {
			if strings.TrimSpace(catalog[id]) == "" {
				panic(fmt.Sprintf("speechkit localization: %s is missing %q", path, id))
			}
		}
		loaded[locale] = catalog
	}
	return loaded
}

func decodeCatalog(raw []byte) (map[MessageID]string, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	opening, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := opening.(json.Delim); !ok || delim != '{' {
		return nil, fmt.Errorf("catalog root must be an object")
	}

	catalog := make(map[MessageID]string, len(messageIDs))
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		keyText, ok := key.(string)
		if !ok {
			return nil, fmt.Errorf("catalog key must be a string")
		}
		id := MessageID(keyText)
		if !knownMessageID(id) {
			return nil, fmt.Errorf("unknown message ID %q", id)
		}
		if _, duplicate := catalog[id]; duplicate {
			return nil, fmt.Errorf("duplicate message ID %q", id)
		}
		var text string
		if err := decoder.Decode(&text); err != nil {
			return nil, fmt.Errorf("message %q: %w", id, err)
		}
		catalog[id] = text
	}
	closing, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := closing.(json.Delim); !ok || delim != '}' {
		return nil, fmt.Errorf("catalog object is not closed")
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("catalog contains a trailing JSON value")
		}
		return nil, fmt.Errorf("catalog trailing data: %w", err)
	}
	return catalog, nil
}

func knownMessageID(candidate MessageID) bool {
	for _, id := range messageIDs {
		if candidate == id {
			return true
		}
	}
	return false
}
