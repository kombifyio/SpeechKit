package io.kombify.speechkit.app.companion

import android.annotation.SuppressLint
import android.content.ComponentName
import android.content.Context
import android.content.Intent
import android.content.ServiceConnection
import android.os.IBinder
import android.provider.Settings
import io.kombify.speechkit.coinstall.v1.CoinstallContract
import io.kombify.speechkit.coinstall.v1.ICoinstallService
import io.kombify.speechkit.coinstall.v1.ProvisionRequest
import io.kombify.speechkit.domain.ConnectionProfile
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.runInterruptible
import java.util.concurrent.CountDownLatch
import java.util.concurrent.Executor
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicReference

/**
 * Asks kombify Companion for the logged-in user's SpeechKit session.
 *
 * The bind runs off the caller thread. The keyboard reads the last known
 * session immediately; a cold Companion is given several seconds in the
 * background instead of stalling the IME for 800 ms and missing the JWT.
 */
class CompanionProvisioner internal constructor(
    private val installed: () -> Boolean,
    private val binder: (rejectedBearer: String?) -> CompanionProvision,
    private val cache: CompanionSessionCache = CompanionSessionCache(),
    private val executor: Executor = companionProvisionExecutor,
) {
    constructor(context: Context) : this(
        installed = { companionInstalled(context) },
        binder = { rejectedBearer -> bindCompanion(context, rejectedBearer) },
    )

    private val refreshing = AtomicBoolean(false)

    fun currentSession(): ConnectionProfile.Server? {
        if (!installed()) return null
        if (cache.needsRefresh()) refresh()
        return cache.current()
    }

    fun isCompanionInstalled(): Boolean = installed()

    /** Drop a leftover user session after Disconnect. The next currentSession() re-binds if Companion is still signed in. */
    fun forgetSession() {
        cache.clear()
    }

    /**
     * Bind now for an explicit Connect. Updates the cache so the next
     * session open can already see the user JWT.
     */
    fun provisionNow(): CompanionProvision {
        if (!installed()) return CompanionProvision.Unavailable
        val outcome = binder(null)
        when (outcome) {
            is CompanionProvision.Session -> cache.offer(outcome.profile, outcome.expiresAtEpochMs)
            CompanionProvision.Empty -> cache.clear()
            CompanionProvision.Rejected, CompanionProvision.Unavailable -> Unit
        }
        return outcome
    }

    /**
     * Fetch a renewal credential without changing the shared Companion cache.
     *
     * [rejectedBearer] is a bearer the Gateway answered 401 for: Companion is asked to renew it rather
     * than answer with the session it still holds, and answers [CompanionProvision.Unavailable] when it
     * cannot renew right now. A Companion older than the request ignores it and hands the held bearer
     * back, which is reported as Unavailable as well, so a refused bearer is never reused.
     */
    suspend fun provisionForVoiceRenewal(rejectedBearer: String? = null): CompanionProvision =
        runInterruptible(Dispatchers.IO) {
            if (installed()) binder(rejectedBearer) else CompanionProvision.Unavailable
        }

    /** Keep the cached session in step with a bearer renewed for the same account. */
    fun offer(session: CompanionProvision.Session) {
        cache.offer(session.profile, session.expiresAtEpochMs)
    }

    /** Start a bind so the first dictation can already see a user session. */
    fun warm() {
        if (installed()) refresh()
    }

    private fun refresh() {
        if (!refreshing.compareAndSet(false, true)) return
        executor.execute {
            try {
                when (val outcome = binder(null)) {
                    is CompanionProvision.Session -> cache.offer(outcome.profile, outcome.expiresAtEpochMs)
                    CompanionProvision.Empty -> cache.clear()
                    CompanionProvision.Rejected, CompanionProvision.Unavailable -> Unit
                }
            } finally {
                refreshing.set(false)
            }
        }
    }

}



private val companionProvisionExecutor: Executor = Executors.newSingleThreadExecutor { task ->
    Thread(task, "speechkit-companion-provision").apply { isDaemon = true }
}

private val companionBinderExecutor: Executor = Executors.newCachedThreadPool { task ->
    Thread(task, "speechkit-companion-binder").apply { isDaemon = true }
}

private fun companionInstalled(context: Context): Boolean =
    CompanionPackage.resolve(context.packageManager, ownPackage = context.packageName) != null

// ANDROID_ID is the contract v1 ProvisionRequest.deviceId: Companion keys
// idempotent provisioning on it (docs/architecture/android-coinstall-contract.md).
// [rejectedBearer] rides in the additive ProvisionRequest.rejectedBearerDigest as
// a digest: Companion renews that bearer instead of answering with the session it
// still holds (docs/architecture/android-coinstall-contract.md, "Bearer lifetime").
@SuppressLint("HardwareIds")
private fun bindCompanion(context: Context, rejectedBearer: String? = null): CompanionProvision {
    val ready = CountDownLatch(1)
    val outcome = AtomicReference<CompanionProvision>(CompanionProvision.Unavailable)
    // Only a bearer the caller names as refused can come back refused: an ordinary
    // provision legitimately answers with the session already held.
    val renewalAsked = !rejectedBearer.isNullOrEmpty()
    val conn = object : ServiceConnection {
        override fun onServiceConnected(name: ComponentName?, service: IBinder?) {
            companionBinderExecutor.execute {
                try {
                    val api = ICoinstallService.Stub.asInterface(service)
                    if (api.getContractVersion() < CoinstallContract.VERSION) {
                        outcome.set(CompanionProvision.Unavailable)
                        return@execute
                    }
                    val provisioned = api.provision(
                        ProvisionRequest().apply {
                            deviceId = Settings.Secure.getString(
                                context.contentResolver,
                                Settings.Secure.ANDROID_ID,
                            ).orEmpty()
                            rejectedBearerDigest = CoinstallContract.bearerDigest(rejectedBearer)
                        },
                    )
                    val url = provisioned?.serverUrl?.trim().orEmpty()
                    val token = provisioned?.bearerToken?.trim().orEmpty()
                    val handedBackTheRefusedBearer = renewalAsked && token == rejectedBearer
                    outcome.set(
                        when {
                            url.isNotEmpty() && token.isNotEmpty() && !handedBackTheRefusedBearer ->
                                CompanionProvision.Session(
                                    ConnectionProfile.Server(url, token),
                                    expiresAtEpochMs = provisioned.expiresAtEpochMs,
                                )
                            // A renewal that cannot run now (older Companion, offline, identity
                            // provider fault) is retried later or answered on the device, never
                            // by sending the refused bearer again.
                            renewalAsked || provisioned?.renewalOutcome == CoinstallContract.RENEWAL_UNAVAILABLE ->
                                CompanionProvision.Unavailable
                            else -> CompanionProvision.Empty
                        },
                    )
                } catch (_: SecurityException) {
                    // Companion still pins some builds. SpeechKit must not treat
                    // that as a connect failure: independent kombify login runs.
                    outcome.set(CompanionProvision.Rejected)
                } catch (_: android.os.RemoteException) {
                    outcome.set(CompanionProvision.Unavailable)
                } finally {
                    ready.countDown()
                }
            }
        }

        override fun onServiceDisconnected(name: ComponentName?) = Unit
    }
    val companion = CompanionPackage.resolve(context.packageManager, ownPackage = context.packageName)
        ?: return CompanionProvision.Unavailable
    val intent = Intent(CoinstallContract.BIND_ACTION).setPackage(companion)
    val bound = runCatching {
        context.bindService(intent, conn, Context.BIND_AUTO_CREATE)
    }.getOrDefault(false)
    if (!bound) return CompanionProvision.Unavailable
    try {
        if (!ready.await(COMPANION_BIND_TIMEOUT_MS, TimeUnit.MILLISECONDS)) {
            return CompanionProvision.Unavailable
        }
    } finally {
        runCatching { context.unbindService(conn) }
    }
    return outcome.get()
}

sealed interface CompanionProvision {
    data class Session(
        val profile: ConnectionProfile.Server,
        val expiresAtEpochMs: Long = 0L,
    ) : CompanionProvision
    data object Empty : CompanionProvision

    /**
     * Companion answered, but refused this caller: our signing certificate is
     * not in its pinned allow-list. This is a configuration mismatch between
     * the two apps, not something the user can fix by signing in again, so it
     * is reported separately from a plain Unavailable.
     */
    data object Rejected : CompanionProvision
    data object Unavailable : CompanionProvision
}
