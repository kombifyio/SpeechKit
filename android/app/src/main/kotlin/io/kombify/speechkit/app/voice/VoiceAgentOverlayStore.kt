package io.kombify.speechkit.app.voice

import android.graphics.Bitmap
import android.inputmethodservice.InputMethodService
import android.os.SystemClock
import android.view.View
import io.kombify.speechkit.app.hybrid.HybridTextSource
import io.kombify.speechkit.domain.ConnectionProfile
import io.kombify.speechkit.domain.ExecutionPolicy
import io.kombify.speechkit.net.VoiceAgentUiState
import io.kombify.speechkit.net.VoiceRenewalProfileSource
import java.util.UUID
import java.util.concurrent.atomic.AtomicLong

/** One finalized utterance in the floating Voice Agent overlay conversation. */
data class VoiceDialogTurn(
    val id: Long,
    val speaker: VoiceAgentUiState.Speaker,
    val text: String,
)

/**
 * In-process handoff store for [VoiceAgentOverlayActivity].
 *
 * Keeps ephemeral session state, captured screen bitmaps, conversation turns,
 * and editor insert handoffs strictly inside this process rather than passing
 * them through Intent extras.
 */
object VoiceAgentOverlayStore {
    const val EXTRA_NONCE = "voice_agent_overlay_nonce"
    const val EXTRA_AUTO_START = "voice_agent_overlay_auto_start"

    internal class Session(
        val nonce: String,
        val profile: ConnectionProfile,
        val policyOverride: ExecutionPolicy?,
        val effectivePolicy: ExecutionPolicy,
        val localVoiceAgentMode: Boolean,
        val needsAgentSetup: Boolean,
        val agentProvider: String?,
        val agentModel: String?,
        val voiceRenewalProfiles: VoiceRenewalProfileSource,
        val revision: Long,
        val originEditorPackage: String?,
        val originEditorFieldId: Int,
        val canInsertIntoEditor: Boolean,
        val createdAtMs: Long = SystemClock.elapsedRealtime(),
    ) {
        val turns: MutableList<VoiceDialogTurn> = mutableListOf()
        var screenBitmap: Bitmap? = null
        var screenSummary: String? = null
        var summaryText: String? = null
        var summarySource: HybridTextSource? = null
        var finished: Boolean = false
        var captureInFlight: Boolean = false
    }

    private data class PendingInsert(
        val editorPackage: String,
        val editorFieldId: Int,
        val text: String,
        val createdAtMs: Long = SystemClock.elapsedRealtime(),
    )

    private val lock = Any()
    private val turnIds = AtomicLong(1L)
    private var active: Session? = null
    private var pendingInsert: PendingInsert? = null

    internal fun create(
        profile: ConnectionProfile,
        policyOverride: ExecutionPolicy?,
        effectivePolicy: ExecutionPolicy,
        localVoiceAgentMode: Boolean,
        needsAgentSetup: Boolean,
        agentProvider: String?,
        agentModel: String?,
        voiceRenewalProfiles: VoiceRenewalProfileSource,
        revision: Long,
        originEditorPackage: String?,
        originEditorFieldId: Int,
        canInsertIntoEditor: Boolean,
    ): Session = synchronized(lock) {
        recycleSessionBitmap(active)
        val session = Session(
            nonce = UUID.randomUUID().toString(),
            profile = profile,
            policyOverride = policyOverride,
            effectivePolicy = effectivePolicy,
            localVoiceAgentMode = localVoiceAgentMode,
            needsAgentSetup = needsAgentSetup,
            agentProvider = agentProvider,
            agentModel = agentModel,
            voiceRenewalProfiles = voiceRenewalProfiles,
            revision = revision,
            originEditorPackage = originEditorPackage,
            originEditorFieldId = originEditorFieldId,
            canInsertIntoEditor = canInsertIntoEditor,
        )
        active = session
        session
    }

    internal fun session(nonce: String?): Session? = synchronized(lock) {
        val current = active ?: return@synchronized null
        if (nonce.isNullOrBlank() || current.nonce != nonce) return@synchronized null
        if (SystemClock.elapsedRealtime() - current.createdAtMs > MAX_SESSION_AGE_MS) {
            recycleSessionBitmap(current)
            active = null
            return@synchronized null
        }
        current
    }

    internal fun appendTurn(nonce: String, speaker: VoiceAgentUiState.Speaker, text: String): List<VoiceDialogTurn> =
        synchronized(lock) {
            val current = active?.takeIf { it.nonce == nonce } ?: return@synchronized emptyList()
            val cleaned = text.trim()
            if (cleaned.isEmpty()) return@synchronized current.turns.toList()
            val last = current.turns.lastOrNull()
            if (last != null && last.speaker == speaker && last.text == cleaned) {
                return@synchronized current.turns.toList()
            }
            current.turns.add(VoiceDialogTurn(turnIds.getAndIncrement(), speaker, cleaned))
            current.turns.toList()
        }

    internal fun historyPairs(nonce: String): List<Pair<String, String>> = synchronized(lock) {
        val current = active?.takeIf { it.nonce == nonce } ?: return@synchronized emptyList()
        val pairs = ArrayList<Pair<String, String>>()
        var pendingUser: String? = null
        for (turn in current.turns) {
            when (turn.speaker) {
                VoiceAgentUiState.Speaker.USER -> pendingUser = turn.text
                VoiceAgentUiState.Speaker.AGENT -> {
                    val user = pendingUser
                    if (user != null) {
                        pairs.add(user to turn.text)
                        pendingUser = null
                    }
                }
            }
        }
        pairs
    }

    internal fun attachScreen(nonce: String, bitmap: Bitmap): Boolean = synchronized(lock) {
        val current = active?.takeIf { it.nonce == nonce } ?: run {
            bitmap.recycle()
            return@synchronized false
        }
        if (current.screenBitmap !== bitmap) {
            current.screenBitmap?.recycle()
            current.screenBitmap = bitmap
            current.screenSummary = null
        }
        current.captureInFlight = false
        current.finished = false
        true
    }

    internal fun clearScreen(nonce: String) = synchronized(lock) {
        val current = active?.takeIf { it.nonce == nonce } ?: return@synchronized
        recycleSessionBitmap(current)
        current.screenSummary = null
    }

    internal fun setCaptureInFlight(nonce: String, inFlight: Boolean) = synchronized(lock) {
        active?.takeIf { it.nonce == nonce }?.captureInFlight = inFlight
    }

    internal fun discard(nonce: String) = synchronized(lock) {
        val current = active?.takeIf { it.nonce == nonce } ?: return@synchronized
        if (current.captureInFlight) return@synchronized
        recycleSessionBitmap(current)
        active = null
    }

    internal fun submitInsert(nonce: String, text: String): Boolean = synchronized(lock) {
        val current = active?.takeIf { it.nonce == nonce } ?: return@synchronized false
        val pkg = current.originEditorPackage?.takeIf { it.isNotBlank() } ?: return@synchronized false
        val trimmed = text.trim()
        if (!current.canInsertIntoEditor || trimmed.isEmpty() || trimmed.length > MAX_INSERT_CHARS) {
            return@synchronized false
        }
        pendingInsert = PendingInsert(
            editorPackage = pkg,
            editorFieldId = current.originEditorFieldId,
            text = trimmed,
        )
        true
    }

    /** Called by [io.kombify.speechkit.app.keyboard.InlineVoicePanel.onInputViewStarted]. */
    fun applyPendingInsert(service: InputMethodService): Boolean {
        val pending = synchronized(lock) {
            val current = pendingInsert ?: return false
            if (SystemClock.elapsedRealtime() - current.createdAtMs > MAX_INSERT_AGE_MS) {
                pendingInsert = null
                return false
            }
            val editor = service.currentInputEditorInfo ?: return false
            val packageMatches = editor.packageName == current.editorPackage
            val fieldMatches = current.editorFieldId == View.NO_ID || editor.fieldId == current.editorFieldId
            if (!packageMatches || !fieldMatches) return false
            pendingInsert = null
            current
        }
        val ic = service.currentInputConnection ?: return false
        return runCatching {
            val before = ic.getTextBeforeCursor(1, 0)?.toString().orEmpty()
            val needsLeadingSpace = before.isNotEmpty() && !before.last().isWhitespace()
            val payload = if (needsLeadingSpace) " ${pending.text}" else pending.text
            ic.commitText(payload, 1)
        }.getOrDefault(false)
    }

    fun formatDialogTranscript(
        turns: List<VoiceDialogTurn>,
        userLabel: String,
        agentLabel: String,
    ): String = turns.joinToString("\n\n") { turn ->
        val speaker = if (turn.speaker == VoiceAgentUiState.Speaker.USER) userLabel else agentLabel
        "$speaker: ${turn.text}"
    }

    private fun recycleSessionBitmap(session: Session?) {
        val bmp = session?.screenBitmap ?: return
        session.screenBitmap = null
        if (!bmp.isRecycled) bmp.recycle()
    }

    private const val MAX_SESSION_AGE_MS = 30 * 60 * 1000L
    private const val MAX_INSERT_AGE_MS = 2 * 60 * 1000L
    private const val MAX_INSERT_CHARS = 24_000
}
