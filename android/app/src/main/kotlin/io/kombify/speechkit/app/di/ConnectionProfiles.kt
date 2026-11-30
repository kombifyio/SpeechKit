package io.kombify.speechkit.app.di

import android.content.Context
import io.kombify.speechkit.BuildConfig
import io.kombify.speechkit.app.build.ShippedDefaults
import io.kombify.speechkit.app.companion.CompanionProvision
import io.kombify.speechkit.app.companion.CompanionProvisioner
import io.kombify.speechkit.domain.ConnectionMode
import io.kombify.speechkit.domain.ConnectionProfileSource
import io.kombify.speechkit.net.StoredConnectionSelection
import io.kombify.speechkit.net.StoredServerProfile
import io.kombify.speechkit.net.sameVoiceRenewalAccount
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext

/**
 * Registers the build's connection gates. Unauthenticated fresh installs stay
 * local on-device (`ConnectionMode.ON_DEVICE`, `ExecutionMode.DEVICE_ONLY`);
 * signing in (or adopting a signed-in Companion session) activates the hosted
 * cloud connection mode, and Firebase AI Logic remains available in
 * Settings when compiled in.
 */
internal fun configureDefaultConnectionSelection() {
    val firebaseEnabled = BuildConfig.CONNECTION_SETUP_ENABLED && BuildConfig.HYBRID_ENABLED && BuildConfig.FIREBASE_CLOUD_ENABLED
    StoredConnectionSelection.configureLegacyFirebase(!BuildConfig.CONNECTION_SETUP_ENABLED && BuildConfig.FIREBASE_CLOUD_ENABLED)
    StoredConnectionSelection.configureFirebase(firebaseEnabled)
    StoredConnectionSelection.configureShipped(ShippedDefaults.shippedProfile())
}

/**
 * Automatically adopts an already-signed-in Companion session on a
 * fresh install (`revision == 0` and no explicit mode chosen yet) so signed-in
 * users never hit a manual Connect/Setup wall. Also migrates legacy tester
 * installs stuck on a retired operator-only origin
 * (which is behind Cloudflare Access and returns 302/404 for customer voice
 * APIs) onto the hosted cloud when a session is available, or cleanly onto
 * On-Device. Explicit user choices (including Local only or Disconnect)
 * increment `revision` and are never overwritten.
 */
internal suspend fun autoConnectCompanionIfUnselected(
    context: Context,
    companion: CompanionProvisioner,
): Boolean {
    val selection = StoredConnectionSelection(context)
    val savedMode = StoredServerProfile.loadMode(context)
    if (savedMode == ConnectionMode.SPEECHKIT_ORIGIN && ShippedDefaults.isRetiredOrigin(ShippedDefaults.serverUrl)) {
        val currentRevision = selection.revision()
        if (!StoredServerProfile.loadCloud(context)?.bearerToken.isNullOrBlank()) {
            if (selection.selectCloud(expectedRevision = currentRevision)) return true
        }
        val session = withContext(Dispatchers.IO) {
            if (!companion.isCompanionInstalled()) null
            else companion.provisionNow() as? CompanionProvision.Session
        }
        val token = session?.profile?.bearerToken?.takeIf { it.isNotBlank() }
        if (session != null && token != null &&
            selection.connectCompanionCloud(
                url = session.profile.baseUrl,
                accessToken = token,
                expiresAtEpochMs = session.expiresAtEpochMs,
                expectedRevision = currentRevision,
            )
        ) return true
        selection.selectLocal()
        return true
    }
    if (savedMode != null ||
        selection.revision() != 0L ||
        StoredServerProfile.hasOwnCloudSession(context)
    ) return false
    val session = withContext(Dispatchers.IO) {
        if (!companion.isCompanionInstalled()) null
        else companion.provisionNow() as? CompanionProvision.Session
    } ?: return false
    val token = session.profile.bearerToken?.takeIf { it.isNotBlank() } ?: return false
    return selection.connectCompanionCloud(
        url = session.profile.baseUrl,
        accessToken = token,
        expiresAtEpochMs = session.expiresAtEpochMs,
        expectedRevision = 0L,
    )
}

/** The same explicit connection choice applies to every distribution and host. */
internal fun connectionProfiles(context: Context, companion: CompanionProvisioner): ConnectionProfileSource {
    val selection = StoredConnectionSelection(context)
    if (StoredServerProfile.cloudSelected(context) && StoredServerProfile.loadCloud(context) != null &&
        !StoredServerProfile.hasOwnCloudSession(context)
    ) companion.warm()
    return ConnectionProfileSource {
        val snapshot = selection.snapshot(ShippedDefaults.shippedProfile())
        if (!StoredServerProfile.cloudSelected(context) || StoredServerProfile.hasOwnCloudSession(context)) {
            snapshot.profile
        } else {
            val cloud = StoredServerProfile.loadCloud(context)
            val renewed = cloud?.let { captured ->
                companion.currentSession()?.takeIf { candidate ->
                    candidate.normalizedBaseUrl == captured.normalizedBaseUrl &&
                        sameVoiceRenewalAccount(captured.bearerToken, candidate.bearerToken, ShippedDefaults.tokenClaimNamespace)
                }
            }
            // Refresh custody without selecting Cloud again. A concurrent switch wins.
            if (cloud != null && renewed != null && renewed.bearerToken != cloud.bearerToken &&
                selection.revision() == snapshot.revision
            ) StoredServerProfile.saveCompanionCloud(
                context, renewed.baseUrl, renewed.bearerToken.orEmpty(),
                expectedAccessToken = cloud.bearerToken, expectedCustodyId = cloud.custodyId,
            )
            selection.snapshot(ShippedDefaults.shippedProfile()).profile
        }
    }
}
