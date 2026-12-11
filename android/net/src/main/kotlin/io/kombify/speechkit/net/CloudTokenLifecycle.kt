package io.kombify.speechkit.net

import android.content.Context
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.launch
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext
import java.util.Base64

/** The cloud session SpeechKit signed in to itself, as persisted on the device. */
data class CloudSession(
    val accessToken: String,
    val refreshToken: String?,
    /** Epoch milliseconds the access token stops being valid; 0 when unknown. */
    val expiresAtEpochMs: Long = 0L,
    val generation: String? = null,
    /** Normalized base URL the session belongs to; null when unknown. */
    val origin: String? = null,
)

/** Where the independent Cloud session lives. */
interface CloudSessionStore {
    fun load(): CloudSession?

    /** Atomically replaces the session only if its credentials still match. */
    fun saveIfCurrent(expected: CloudSession, replacement: CloudSession): Boolean

    /** Atomically signs out only the session whose credentials were rejected. */
    fun signOutIfCurrent(expected: CloudSession): Boolean
}

/** Outcome of exchanging a refresh token. */
sealed interface CloudRefresh {
    data class Refreshed(val tokens: KombifyCloudAuth.Tokens) : CloudRefresh

    /** The refresh token is dead (revoked, expired, rotated away, refused by policy): sign in again. */
    data object Rejected : CloudRefresh

    /** Network or server trouble: the session is intact, try again later. */
    data object Unavailable : CloudRefresh
}

/** Outcome of asking Companion again for the bearer it provisioned to this device. */
sealed interface CloudReprovision {
    /** A newer bearer for the same origin and account; [expiresAtEpochMs] is 0 when unknown. */
    data class Provisioned(val accessToken: String, val expiresAtEpochMs: Long) : CloudReprovision

    /** Companion is missing, signed out, unreachable or answered for another account: keep the session. */
    data object Unavailable : CloudReprovision
}

/**
 * Why the lifecycle asks Companion for a bearer. The two differ in what the caller may ask for: an
 * expiring bearer is only worth replacing when Companion has a fresher one, while a bearer the Gateway
 * refused must be renewed rather than repeated, even though Companion still considers it valid.
 */
enum class CloudReprovisionReason {
    /** Less than [CloudTokenLifecycle.PROVISIONED_MIN_REMAINING_MS] of life left; ask as usual. */
    Expiring,

    /** The Gateway answered 401 for this bearer: ask for a renewal, never the same bearer back. */
    Rejected,
}

/**
 * Keeps the stored Cloud bearer usable.
 *
 * The access token of the Gateway API lives about fifteen minutes. This rule
 * refreshes it shortly before it expires, persists the rotated refresh token
 * the token endpoint returns (an old one stops working), and signs the session
 * out when the refresh token itself is refused. A session this device signed
 * in to (one that has a refresh token) is refreshed with that token. A bearer
 * Companion provisioned (no refresh token on this device) is renewed through
 * [reprovisioner], which asks Companion again without opening it; it is never
 * signed out here, because voice keeps working on an older bearer. A bearer
 * from a tester build or a self-hosted server passes through unchanged.
 *
 * Calls are serialized, so a burst of requests rotates the refresh token once.
 * The exchange and the save that follows it run to the end even when the caller
 * is cancelled: the token endpoint has already spent the old refresh token by
 * then. After network or server trouble the lifecycle stays quiet for
 * [UNAVAILABLE_BACKOFF_MS] instead of stalling every request on a dead endpoint.
 */
class CloudTokenLifecycle(
    private val store: CloudSessionStore,
    private val refresher: suspend (refreshToken: String) -> CloudRefresh,
    private val nowMs: () -> Long = System::currentTimeMillis,
    private val refreshSkewMs: Long = DEFAULT_REFRESH_SKEW_MS,
    private val reprovisioner: (suspend (CloudSession, CloudReprovisionReason) -> CloudReprovision)? = null,
) {
    private val mutex = Mutex()

    // Guarded by [mutex]: the Companion-provisioned bearer this lifecycle last
    // saw or wrote, the bearers it replaced within that one session, and no
    // re-provisioning before this time. A change it did not make (disconnect,
    // another account or origin) starts a new history, so an old bearer is
    // never answered with another login's bearer.
    private var provisionedObserved: String? = null
    private var provisionedReplaced: List<String> = emptyList()
    private var provisionPausedUntilMs = 0L

    // Access tokens this lifecycle replaced. A request object built before the
    // rotation still carries one; it is answered with the current token
    // instead of the stale one.
    private var replaced: List<String> = emptyList()
    private var observedToken: String? = null
    private var retired: List<String> = emptyList()

    // Guarded by [mutex]: no refresh attempt before this time (after Unavailable).
    private var pausedUntilMs = 0L

    /**
     * The bearer to put on a request that was built with [current]. Refreshes
     * first when the stored session has less than [minRemainingMs] of life
     * left; returns [current] unchanged when it is not this device's Cloud
     * session or when the refresh could not run.
     *
     * Ordinary REST calls use the default skew. A request that mints a
     * hosted voice session passes [SESSION_MIN_REMAINING_MS] to avoid
     * starting with a bearer close to expiry.
     */
    suspend fun bearerFor(
        current: String?,
        minRemainingMs: Long = refreshSkewMs,
        generation: String? = null,
        origin: String? = null,
    ): String? {
        val token = current?.takeIf { it.isNotBlank() } ?: return current
        return mutex.withLock {
            if (generation != null) {
                val owned = store.load()?.takeIf { it.generation == generation } ?: return@withLock null
                if (owned.refreshToken.isNullOrBlank()) return@withLock owned.accessToken
                val session = observeSession()?.takeIf { it.generation == generation } ?: return@withLock null
                if (!expiresWithin(session, minRemainingMs)) return@withLock session.accessToken
                val refreshed = withContext(NonCancellable) { refreshExclusive(session) }
                return@withLock refreshed ?: store.load()?.takeIf { it.generation == generation }?.accessToken
            }
            // A bearer for another origin (a self-hosted server) is never renewed or replaced.
            if (!sameOrigin(origin)) return@withLock current
            provisionedBearer(token, forced = false)?.let { return@withLock it }
            val wasOwned = token == observedToken || token in replaced
            val session = observeSession()
            if (token in retired && token != session?.accessToken) return@withLock null
            if (session == null) return@withLock if (wasOwned) null else current
            if (token != session.accessToken && token !in replaced) {
                return@withLock if (wasOwned) null else current
            }
            val activeToken = session.accessToken
            if (!expiresWithin(session, minRemainingMs)) return@withLock activeToken
            val refreshed = withContext(NonCancellable) { refreshExclusive(session) }
            refreshed ?: observeSession()?.takeIf { it.accessToken == activeToken }?.accessToken
        }
    }

    /** Returns a replacement for a rejected bearer, only for the current device session. */
    suspend fun recoverRejected(rejected: String?, generation: String? = null, origin: String? = null): String? {
        val token = rejected?.takeIf { it.isNotBlank() } ?: return null
        return mutex.withLock {
            if (generation == null && !sameOrigin(origin)) return@withLock null
            if (generation == null) provisionedBearer(token, forced = true)?.let { return@withLock it }
            val session = observeSession() ?: return@withLock null
            if (generation != null && generation != session.generation) return@withLock null
            if (token != session.accessToken) {
                return@withLock if (token in replaced) session.accessToken else null
            }
            withContext(NonCancellable) { refreshExclusive(session) }
        }
    }

    private fun sameOrigin(origin: String?): Boolean {
        val stored = store.load()?.origin ?: return true
        return origin == null || origin == stored
    }

    /**
     * The bearer for [token] when it belongs to the Companion-provisioned
     * session; null when it does not, so the own-session rules decide. Renews
     * shortly before expiry, or at once when [forced] after a 401. A failed
     * renewal keeps the current bearer for ordinary requests (voice is
     * admitted and validated afterwards) and yields null after a 401, so the
     * caller never sends the rejected bearer twice.
     */
    private suspend fun provisionedBearer(token: String, forced: Boolean): String? {
        if (reprovisioner == null) return null
        val session = store.load()?.takeIf { it.generation == null && it.refreshToken.isNullOrBlank() }
        if (session?.accessToken != provisionedObserved) {
            provisionedObserved = session?.accessToken
            provisionedReplaced = emptyList()
            provisionPausedUntilMs = 0L
        }
        if (session == null) return null
        val current = token == session.accessToken
        if (!current && token !in provisionedReplaced) return null
        // An older bearer of this session is answered with the current one,
        // which is renewed first when it is due itself.
        val due = expiresWithin(session, PROVISIONED_MIN_REMAINING_MS)
        if (!due && !(forced && current)) return session.accessToken
        val renewed = withContext(NonCancellable) {
            // Only a 401 on the bearer the session holds is a refusal. A stale bearer of the same
            // session, and the expiry path, ask Companion as usual: the current bearer was never
            // refused, so forcing a renewal there would renew a bearer nobody rejected.
            reprovisionExclusive(
                session,
                if (forced && current) CloudReprovisionReason.Rejected else CloudReprovisionReason.Expiring,
            )
        }
        if (renewed != null) return renewed
        if (!forced) return session.accessToken
        // After a 401 only a different bearer not known to be expired is worth the one retry.
        return session.accessToken.takeIf { !current && !expiresWithin(session, 0L) }
    }

    // The caller holds mutex and runs this in NonCancellable, like refreshExclusive.
    private suspend fun reprovisionExclusive(
        session: CloudSession,
        reason: CloudReprovisionReason,
    ): String? {
        val reprovision = reprovisioner ?: return null
        if (nowMs() < provisionPausedUntilMs) return null
        val outcome = reprovision(session, reason)
        if (outcome !is CloudReprovision.Provisioned || outcome.accessToken.isBlank() ||
            outcome.accessToken == session.accessToken
        ) {
            provisionPausedUntilMs = nowMs() + UNAVAILABLE_BACKOFF_MS
            return null
        }
        val replacement = session.copy(
            accessToken = outcome.accessToken,
            expiresAtEpochMs = outcome.expiresAtEpochMs.takeIf { it > 0L }
                ?: jwtExpiryEpochMs(outcome.accessToken) ?: 0L,
        )
        if (!store.saveIfCurrent(session, replacement)) return null
        provisionPausedUntilMs = 0L
        provisionedReplaced = (provisionedReplaced + session.accessToken).takeLast(MAX_REPLACED)
        provisionedObserved = replacement.accessToken
        return replacement.accessToken
    }

    // Every change not made by this lifecycle starts a new rotation history.
    // The lock serializes these observations with refresh and token replacement.
    private fun observeSession(): CloudSession? {
        val session = store.load()?.takeIf { !it.refreshToken.isNullOrBlank() }
        if (observedToken != session?.accessToken) {
            retired = (retired + replaced + listOfNotNull(observedToken)).takeLast(MAX_RETIRED)
            replaced = emptyList()
            pausedUntilMs = 0L
            observedToken = session?.accessToken
        }
        return session
    }

    private fun expiresWithin(session: CloudSession, windowMs: Long): Boolean {
        val expiry = session.expiresAtEpochMs.takeIf { it > 0L }
            ?: jwtExpiryEpochMs(session.accessToken)
            ?: return false
        return nowMs() >= expiry - windowMs
    }

    // Once the exchange starts, cancellation must not discard a rotated token.
    // The caller holds mutex and runs this part in NonCancellable.
    private suspend fun refreshExclusive(session: CloudSession): String? {
        val refreshToken = session.refreshToken?.takeIf { it.isNotBlank() } ?: return null
        if (nowMs() < pausedUntilMs) return null
        return when (val outcome = refresher(refreshToken)) {
            is CloudRefresh.Refreshed -> {
                pausedUntilMs = 0L
                val tokens = outcome.tokens
                val replacement = CloudSession(
                    accessToken = tokens.accessToken,
                    refreshToken = tokens.refreshToken ?: refreshToken,
                    expiresAtEpochMs = nowMs() + tokens.expiresInSec * 1000L,
                    generation = session.generation,
                    origin = session.origin,
                )
                if (!store.saveIfCurrent(session, replacement)) return null
                replaced = (replaced + session.accessToken).takeLast(MAX_REPLACED)
                observedToken = replacement.accessToken
                replacement.accessToken
            }

            CloudRefresh.Rejected -> {
                pausedUntilMs = 0L
                store.signOutIfCurrent(session)
                null
            }

            CloudRefresh.Unavailable -> {
                pausedUntilMs = nowMs() + UNAVAILABLE_BACKOFF_MS
                null
            }
        }
    }

    companion object {
        const val DEFAULT_REFRESH_SKEW_MS: Long = 90_000L

        /**
         * Minimum remaining token life requested when opening a hosted voice
         * session (Voice Agent or dictation stream).
         */
        const val SESSION_MIN_REMAINING_MS: Long = 10 * 60_000L

        /**
         * Remaining life below which a Companion-provisioned bearer is renewed.
         * Companion hands out a bearer with at least two minutes left and
         * renews its own only below that, so asking earlier returns the same one.
         */
        const val PROVISIONED_MIN_REMAINING_MS: Long = 90_000L

        /** How long refresh attempts are skipped after the token endpoint was unreachable. */
        const val UNAVAILABLE_BACKOFF_MS: Long = 30_000L

        private const val MAX_REPLACED = 8
        private const val MAX_RETIRED = 32
    }
}

/**
 * Process-wide hook so every Cloud request path asks the same lifecycle. The
 * app installs it once at startup; without one (OSS builds, unit tests) tokens
 * pass through untouched.
 */
object CloudBearer {
    @Volatile private var lifecycle: CloudTokenLifecycle? = null

    fun install(lifecycle: CloudTokenLifecycle?) {
        this.lifecycle = lifecycle
    }

    suspend fun fresh(current: String?, generation: String? = null, origin: String? = null): String? =
        lifecycle.let { installed ->
            if (installed == null) current.takeIf { generation == null }
            else installed.bearerFor(current, generation = generation, origin = origin)
        }

    /** Like [fresh], for a request that mints a long-lived hosted voice session. */
    suspend fun freshForSession(current: String?, generation: String? = null, origin: String? = null): String? =
        lifecycle.let { installed ->
            if (installed == null) current.takeIf { generation == null }
            else installed.bearerFor(current, CloudTokenLifecycle.SESSION_MIN_REMAINING_MS, generation, origin)
        }

    suspend fun recoverRejected(rejected: String?, generation: String? = null, origin: String? = null): String? =
        lifecycle?.recoverRejected(rejected, generation, origin)

    private val background = CoroutineScope(SupervisorJob() + Dispatchers.IO)

    /**
     * Renews the stored Cloud bearer in the background when it is close to
     * expiry (the keyboard calls this when it shows), so the next voice
     * session starts without waiting for the renewal.
     */
    fun prepare(context: Context) {
        val installed = lifecycle ?: return
        val app = context.applicationContext
        background.launch {
            runCatching {
                // Only while hosted Cloud is the chosen route and may use the
                // network, and registered like a hosted request so a route
                // switch stops it: On-Device never reaches the token endpoint
                // or Companion.
                val selection = StoredConnectionSelection(app)
                val snapshot = selection.snapshot()
                if (!snapshot.mode.isHostedCloud()) return@runCatching
                if (!snapshot.policy.allowNetwork ||
                    snapshot.policy.mode == io.kombify.speechkit.domain.ExecutionMode.DEVICE_ONLY
                ) return@runCatching
                val profile = snapshot.profile as? io.kombify.speechkit.domain.ConnectionProfile.Server
                    ?: return@runCatching
                val job = checkNotNull(coroutineContext[kotlinx.coroutines.Job])
                val listener = selection.withCurrent(profile) {
                    NetworkUseGuard.listenIfAllowed { job.cancel(); listOf(job) }
                } ?: return@runCatching
                try {
                    installed.bearerFor(
                        profile.bearerToken,
                        CloudTokenLifecycle.SESSION_MIN_REMAINING_MS,
                        profile.cloudSessionGeneration,
                        profile.normalizedBaseUrl,
                    )
                } finally {
                    listener.close()
                }
            }
        }
    }

}

private val EXP_CLAIM = Regex("\"exp\"\\s*:\\s*(\\d+)")

/** The `exp` claim of a JWT access token in epoch milliseconds, or null when it is not readable. */
internal fun jwtExpiryEpochMs(jwt: String): Long? {
    val payload = jwt.split('.').getOrNull(1)?.takeIf { it.isNotEmpty() } ?: return null
    val json = runCatching { String(Base64.getUrlDecoder().decode(payload), Charsets.UTF_8) }
        .getOrNull() ?: return null
    val seconds = EXP_CLAIM.find(json)?.groupValues?.get(1)?.toLongOrNull() ?: return null
    return seconds * 1000L
}
