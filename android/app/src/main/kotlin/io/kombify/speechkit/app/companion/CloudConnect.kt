package io.kombify.speechkit.app.companion

import android.content.Context
import io.kombify.speechkit.domain.ConnectionMode
import io.kombify.speechkit.domain.ConnectionProfile
import io.kombify.speechkit.net.CloudBearer
import io.kombify.speechkit.net.CloudReprovision
import io.kombify.speechkit.net.CloudReprovisionReason
import io.kombify.speechkit.net.CloudSession
import io.kombify.speechkit.net.StoredServerProfile
import io.kombify.speechkit.net.sameVoiceRenewalAccount
import kotlinx.coroutines.runBlocking

/**
 * Companion is optional. It can bootstrap a session before SpeechKit signs in.
 * Pin mismatch, signed-out, and missing Companion are not connect failures:
 * SpeechKit signs in to kombify itself.
 */
fun cloudModeAfterProvision(outcome: CompanionProvision): ConnectionMode? =
    when (outcome) {
        is CompanionProvision.Session -> ConnectionMode.KOMBIFY_CLOUD
        CompanionProvision.Empty,
        CompanionProvision.Rejected,
        CompanionProvision.Unavailable,
        -> null
    }

fun companionCloudProfile(outcome: CompanionProvision): ConnectionProfile.Server? =
    (outcome as? CompanionProvision.Session)?.profile

/** Resume must not start a second sign-in after Cloud is already connected. */
fun shouldStartConnectOnResume(
    requested: Boolean,
    alreadyConnected: Boolean,
    connecting: Boolean,
): Boolean = requested && !alreadyConnected && !connecting

/**
 * The one recovery path for a Cloud bearer the server rejected (401). The token
 * lifecycle renews it: with the device's own refresh token when it signed in
 * itself, otherwise by asking Companion again for the same account, so a
 * refused independent login never switches to Companion's account. The renewed
 * session is already persisted when this returns. A bearer that is neither
 * (self-host, tester origin) is left alone and yields null, as does a renewal
 * that failed: the caller never sends the rejected bearer again.
 *
 * Blocks on the network and waits for the Companion bind, which the system
 * delivers on the main thread: never call it on the main thread (it would
 * time out and freeze the UI). Use `withContext(Dispatchers.IO)`.
 */
fun recoverCloudSession(
    context: Context,
    companion: CompanionProvisioner,
    failed: ConnectionProfile,
): ConnectionProfile.Server? {
    val server = failed as? ConnectionProfile.Server ?: return null
    val rejected = server.bearerToken ?: return null
    val captured = StoredServerProfile.currentCloudIfCaptured(context, server) ?: return null
    // Another request of the same login already renewed it.
    if (captured.bearerToken != rejected) return captured
    // A Companion bearer without Companion installed cannot be renewed here.
    if (!StoredServerProfile.hasOwnCloudSession(context) && !companion.isCompanionInstalled()) return null
    runBlocking { CloudBearer.recoverRejected(rejected, server.cloudSessionGeneration, server.normalizedBaseUrl) }
        ?: return null
    return StoredServerProfile.currentCloudIfCaptured(context, server)?.takeIf { it.bearerToken != rejected }
}

/**
 * Renews the bearer Companion provisioned to this device, for the token
 * lifecycle. Binding starts Companion's service when it is not running, so
 * the user never has to open Companion; Companion renews its own session with
 * its refresh token. Only a bearer for the same origin and account replaces
 * the stored one.
 *
 * The refused bearer [CloudSession.accessToken] is named in the request when [reason] is
 * [CloudReprovisionReason.Rejected], so Companion renews instead of answering with the session it
 * still holds; when it cannot renew right now (offline, identity provider fault, a Companion older
 * than the additive field) the answer is Unavailable, and the caller retries later or answers on the
 * device. The refused bearer is never returned as a renewal. An expiring bearer asks as usual: the
 * same bearer back keeps the session, because Companion renews on its own schedule.
 */
suspend fun reprovisionCompanionBearer(
    context: Context,
    companion: CompanionProvisioner,
    session: CloudSession,
    claimNamespace: String,
    reason: CloudReprovisionReason,
): CloudReprovision {
    val stored = StoredServerProfile.loadCloud(context) ?: return CloudReprovision.Unavailable
    if (StoredServerProfile.hasOwnCloudSession(context) || stored.bearerToken != session.accessToken) {
        return CloudReprovision.Unavailable
    }
    val rejectedBearer = session.accessToken.takeIf { reason == CloudReprovisionReason.Rejected }
    val fresh = companion.provisionForVoiceRenewal(rejectedBearer = rejectedBearer) as? CompanionProvision.Session
        ?: return CloudReprovision.Unavailable
    val token = fresh.profile.bearerToken?.takeIf { it.isNotBlank() } ?: return CloudReprovision.Unavailable
    if (rejectedBearer != null && token == rejectedBearer) return CloudReprovision.Unavailable
    if (fresh.profile.normalizedBaseUrl != stored.normalizedBaseUrl ||
        !sameVoiceRenewalAccount(session.accessToken, token, claimNamespace)
    ) return CloudReprovision.Unavailable
    companion.offer(fresh)
    return CloudReprovision.Provisioned(token, fresh.expiresAtEpochMs)
}
