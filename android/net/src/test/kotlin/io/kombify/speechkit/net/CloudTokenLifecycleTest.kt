package io.kombify.speechkit.net

import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertFalse
import org.junit.jupiter.api.Assertions.assertNull
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.Test

class CloudTokenLifecycleTest {

    private class MemoryStore(var session: CloudSession?) : CloudSessionStore {
        var signedOut = false
        override fun load() = session
        override fun saveIfCurrent(expected: CloudSession, replacement: CloudSession): Boolean {
            if (session != expected) return false
            session = replacement
            return true
        }
        override fun signOutIfCurrent(expected: CloudSession): Boolean {
            if (session != expected) return false
            session = null
            signedOut = true
            return true
        }
    }

    private val now = 1_000_000L

    private fun expiring(refresh: String? = "old-rt") =
        CloudSession("old-at", refresh, expiresAtEpochMs = now + 30_000L)

    @Test
    fun `an expiring session is renewed once and keeps the rotated refresh token`() = runBlocking<Unit> {
        val store = MemoryStore(expiring())
        var calls = 0
        val lifecycle = CloudTokenLifecycle(
            store = store,
            refresher = { refreshToken ->
                calls++
                assertEquals("old-rt", refreshToken)
                CloudRefresh.Refreshed(KombifyCloudAuth.Tokens("new-at", "new-rt", 900))
            },
            nowMs = { now },
        )

        assertEquals("new-at", lifecycle.bearerFor("old-at"))
        assertEquals(CloudSession("new-at", "new-rt", now + 900_000L), store.session)

        // A request object built before the rotation still carries the old
        // token; it is answered with the new one, not a second refresh.
        assertEquals("new-at", lifecycle.bearerFor("old-at"))
        assertEquals("new-at", lifecycle.recoverRejected("old-at"))
        assertEquals(1, calls)
    }

    @Test
    fun `a caller cancelled after the server rotated the refresh token still persists the rotation`() =
        runBlocking<Unit> {
            val store = MemoryStore(expiring())
            // The identity provider accepts each refresh token once.
            var serverRefreshToken = "old-rt"
            val rotated = CompletableDeferred<Unit>()
            val replyArrives = CompletableDeferred<Unit>()
            val lifecycle = CloudTokenLifecycle(
                store = store,
                refresher = { refreshToken ->
                    if (refreshToken != serverRefreshToken) {
                        CloudRefresh.Rejected
                    } else {
                        serverRefreshToken = "new-rt"
                        rotated.complete(Unit)
                        replyArrives.await()
                        CloudRefresh.Refreshed(KombifyCloudAuth.Tokens("new-at", "new-rt", 900))
                    }
                },
                nowMs = { now },
            )

            // The keyboard closes while the exchange is on the wire.
            val caller = launch { lifecycle.bearerFor("old-at") }
            rotated.await()
            caller.cancel()
            replyArrives.complete(Unit)
            caller.join()

            assertEquals(CloudSession("new-at", "new-rt", now + 900_000L), store.session)
            assertFalse(store.signedOut)
            // The next caller keeps working with the rotated session.
            assertEquals("new-at", lifecycle.bearerFor("old-at"))
        }

    @Test
    fun `a refused refresh token signs the session out`() = runBlocking<Unit> {
        val store = MemoryStore(expiring())
        val lifecycle = CloudTokenLifecycle(
            store = store,
            refresher = { CloudRefresh.Rejected },
            nowMs = { now },
        )

        assertNull(lifecycle.bearerFor("old-at"))
        assertTrue(store.signedOut)
        assertNull(store.session)
    }

    @Test
    fun `public bearer hooks do not restore a rejected credential`() = runBlocking<Unit> {
        val lifecycle = CloudTokenLifecycle(
            store = MemoryStore(expiring()),
            refresher = { CloudRefresh.Rejected },
            nowMs = { now },
        )
        CloudBearer.install(lifecycle)
        try {
            assertNull(CloudBearer.freshForSession("old-at"))
            assertNull(CloudBearer.fresh("old-at"))
        } finally {
            CloudBearer.install(null)
        }
    }

    @Test
    fun `session generation rejects an unseen old account after restart`() = runBlocking<Unit> {
        val store = MemoryStore(CloudSession("account-c", "rt-c", now + 900_000L, "generation-c"))
        val lifecycle = CloudTokenLifecycle(store, { CloudRefresh.Unavailable }, nowMs = { now })
        CloudBearer.install(lifecycle)
        try {
            assertNull(CloudBearer.fresh("unseen-account-b", "generation-b"))
            assertEquals("account-c", CloudBearer.fresh("old-rotation-c", "generation-c"))
            store.session = null
            assertNull(CloudBearer.freshForSession("account-c", "generation-c"))
        } finally {
            CloudBearer.install(null)
        }
    }

    @Test
    fun `an account switch during refresh cannot replace the new session`() = runBlocking<Unit> {
        val old = CloudSession("account-a", "rt-a", now + 30_000L, "generation-a")
        val next = CloudSession("account-b", "rt-b", now + 900_000L, "generation-b")
        val store = MemoryStore(old)
        val exchangeStarted = CompletableDeferred<Unit>()
        val finishExchange = CompletableDeferred<Unit>()
        val lifecycle = CloudTokenLifecycle(store, {
            exchangeStarted.complete(Unit)
            finishExchange.await()
            CloudRefresh.Refreshed(KombifyCloudAuth.Tokens("rotated-a", "rotated-rt-a", 900))
        }, nowMs = { now })
        var result: String? = "pending"
        val caller = launch { result = lifecycle.bearerFor("account-a", generation = "generation-a") }
        exchangeStarted.await()
        store.session = next
        finishExchange.complete(Unit)
        caller.join()
        assertNull(result)
        assertEquals(next, store.session)
    }

    @Test
    fun `a rejected refresh cannot sign out a newly installed session`() = runBlocking<Unit> {
        val old = CloudSession("account-a", "rt-a", now + 30_000L, "generation-a")
        val next = CloudSession("account-b", "rt-b", now + 900_000L, "generation-b")
        val store = MemoryStore(old)
        val lifecycle = CloudTokenLifecycle(store, {
            store.session = next
            CloudRefresh.Rejected
        }, nowMs = { now })
        assertNull(lifecycle.bearerFor("account-a", generation = "generation-a"))
        assertEquals(next, store.session)
        assertFalse(store.signedOut)
    }

    @Test
    fun `a voice session mint renews a token with less than ten minutes left`() = runBlocking<Unit> {
        // Five minutes is enough for a REST call; a new session asks for
        // a bearer with a larger freshness margin.
        val store = MemoryStore(CloudSession("old-at", "old-rt", expiresAtEpochMs = now + 5 * 60_000L))
        var calls = 0
        val lifecycle = CloudTokenLifecycle(
            store = store,
            refresher = {
                calls++
                CloudRefresh.Refreshed(KombifyCloudAuth.Tokens("new-at", "new-rt", 900))
            },
            nowMs = { now },
        )

        assertEquals("old-at", lifecycle.bearerFor("old-at"))
        assertEquals(0, calls)

        assertEquals(
            "new-at",
            lifecycle.bearerFor("old-at", CloudTokenLifecycle.SESSION_MIN_REMAINING_MS),
        )
        assertEquals(1, calls)
    }

    @Test
    fun `network trouble keeps the session, pauses refreshing and other bearers are never refreshed`() =
        runBlocking<Unit> {
            val store = MemoryStore(expiring())
            var calls = 0
            var clock = now
            val lifecycle = CloudTokenLifecycle(
                store = store,
                refresher = {
                    calls++
                    CloudRefresh.Unavailable
                },
                nowMs = { clock },
            )

            assertEquals("old-at", lifecycle.bearerFor("old-at"))
            assertEquals(1, calls)

            // An outage does not stall every request behind another round trip.
            assertNull(lifecycle.recoverRejected("old-at"))
            assertEquals("old-at", lifecycle.bearerFor("old-at"))
            assertEquals(1, calls)

            clock += CloudTokenLifecycle.UNAVAILABLE_BACKOFF_MS
            assertNull(lifecycle.recoverRejected("old-at"))
            assertEquals(2, calls)
            assertFalse(store.signedOut)
            assertEquals(expiring(), store.session)

            // A self-hosted or Companion bearer is not this device's session.
            assertEquals("sk-server-x", lifecycle.bearerFor("sk-server-x"))
            assertNull(lifecycle.recoverRejected("sk-server-x"))
            assertEquals(2, calls)
        }

    // A bearer Companion provisioned: no refresh token and no own-session generation.
    private fun provisioned(expiresInMs: Long) =
        CloudSession("companion-at", refreshToken = null, expiresAtEpochMs = now + expiresInMs)

    @Test
    fun `a Companion bearer close to expiry is renewed through Companion once and kept`() = runBlocking<Unit> {
        val store = MemoryStore(provisioned(expiresInMs = 30_000L))
        var calls = 0
        val lifecycle = CloudTokenLifecycle(
            store = store,
            refresher = { error("a provisioned session has no refresh token") },
            nowMs = { now },
            reprovisioner = { session, reason ->
                calls++
                assertEquals("companion-at", session.accessToken)
                // An expiring bearer asks as usual; only a 401 asks for a forced renewal.
                assertEquals(CloudReprovisionReason.Expiring, reason)
                CloudReprovision.Provisioned("companion-at-2", now + 900_000L)
            },
        )

        assertEquals("companion-at-2", lifecycle.bearerFor("companion-at"))
        assertEquals(CloudSession("companion-at-2", null, now + 900_000L), store.session)
        // A request built before the renewal gets the renewed bearer, without asking again.
        assertEquals("companion-at-2", lifecycle.bearerFor("companion-at"))
        assertEquals("companion-at-2", lifecycle.recoverRejected("companion-at"))
        assertEquals(1, calls)
        assertFalse(store.signedOut)
    }

    @Test
    fun `a session mint does not ask Companion while its bearer has more than ninety seconds left`() =
        runBlocking<Unit> {
            val store = MemoryStore(provisioned(expiresInMs = 5 * 60_000L))
            var calls = 0
            val lifecycle = CloudTokenLifecycle(
                store = store,
                refresher = { error("unused") },
                nowMs = { now },
                reprovisioner = { _, _ -> calls++; CloudReprovision.Provisioned("unused", 0L) },
            )

            assertEquals(
                "companion-at",
                lifecycle.bearerFor("companion-at", CloudTokenLifecycle.SESSION_MIN_REMAINING_MS),
            )
            assertEquals(0, calls)
        }

    @Test
    fun `a 401 on a Companion bearer renews once and never hands the rejected bearer back`() = runBlocking<Unit> {
        val store = MemoryStore(provisioned(expiresInMs = 10 * 60_000L))
        var clock = now
        var calls = 0
        var answer: CloudReprovision = CloudReprovision.Unavailable
        val reasons = mutableListOf<CloudReprovisionReason>()
        val lifecycle = CloudTokenLifecycle(
            store = store,
            refresher = { error("unused") },
            nowMs = { clock },
            reprovisioner = { _, reason -> calls++; reasons += reason; answer },
        )

        // Companion unreachable: no retry bearer, the session stays, and a
        // burst of 401s does not bind Companion again during the pause.
        assertNull(lifecycle.recoverRejected("companion-at"))
        assertNull(lifecycle.recoverRejected("companion-at"))
        assertEquals(1, calls)
        // A recovery from a 401 is the one path that asks Companion to renew, not to repeat.
        assertEquals(listOf(CloudReprovisionReason.Rejected), reasons)
        assertEquals(provisioned(expiresInMs = 10 * 60_000L), store.session)
        // Ordinary requests keep sending the current bearer meanwhile.
        assertEquals("companion-at", lifecycle.bearerFor("companion-at"))

        // Companion handing back the same bearer is not a renewal either.
        clock += CloudTokenLifecycle.UNAVAILABLE_BACKOFF_MS
        answer = CloudReprovision.Provisioned("companion-at", 0L)
        assertNull(lifecycle.recoverRejected("companion-at"))
        assertEquals(2, calls)

        clock += CloudTokenLifecycle.UNAVAILABLE_BACKOFF_MS
        answer = CloudReprovision.Provisioned("companion-at-2", 0L)
        assertEquals("companion-at-2", lifecycle.recoverRejected("companion-at"))
        assertEquals(3, calls)
        assertEquals("companion-at-2", store.session?.accessToken)
    }

    @Test
    fun `other bearers and own sessions never reach Companion`() = runBlocking<Unit> {
        var calls = 0
        val reprovisioner: suspend (CloudSession, CloudReprovisionReason) -> CloudReprovision =
            { _, _ -> calls++; CloudReprovision.Unavailable }

        // A self-hosted bearer while a Companion session is stored.
        val companion = CloudTokenLifecycle(
            store = MemoryStore(provisioned(expiresInMs = 0L)),
            refresher = { error("unused") },
            nowMs = { now },
            reprovisioner = reprovisioner,
        )
        assertEquals("sk-server-x", companion.bearerFor("sk-server-x"))
        assertNull(companion.recoverRejected("sk-server-x"))

        // A session this device signed in to refreshes with its own token.
        val own = CloudTokenLifecycle(
            store = MemoryStore(expiring()),
            refresher = { CloudRefresh.Refreshed(KombifyCloudAuth.Tokens("new-at", "new-rt", 900)) },
            nowMs = { now },
            reprovisioner = reprovisioner,
        )
        assertEquals("new-at", own.bearerFor("old-at"))
        assertEquals(0, calls)
    }

    @Test
    fun `a bearer of an earlier Companion login is never answered with another login's bearer`() = runBlocking<Unit> {
        val store = MemoryStore(provisioned(expiresInMs = 30_000L))
        var calls = 0
        val lifecycle = CloudTokenLifecycle(
            store = store,
            refresher = { error("unused") },
            nowMs = { now },
            reprovisioner = { _, _ -> calls++; CloudReprovision.Provisioned("companion-at-2", now + 900_000L) },
        )
        assertEquals("companion-at-2", lifecycle.bearerFor("companion-at"))

        // Disconnect, then another account connects through Companion.
        store.session = CloudSession("other-account-at", null, now + 900_000L)

        // A request captured before the switch keeps its own bearer.
        assertEquals("companion-at", lifecycle.bearerFor("companion-at"))
        assertNull(lifecycle.recoverRejected("companion-at"))
        assertEquals("other-account-at", lifecycle.bearerFor("other-account-at"))
        assertEquals(1, calls)
    }

    @Test
    fun `a delayed 401 on a replaced bearer asks Companion as an expiry, not as a refusal`() = runBlocking<Unit> {
        val store = MemoryStore(provisioned(expiresInMs = 30_000L))
        var clock = now
        var next = 1
        val reasons = mutableListOf<CloudReprovisionReason>()
        val lifecycle = CloudTokenLifecycle(
            store = store,
            refresher = { error("unused") },
            nowMs = { clock },
            reprovisioner = { _, reason ->
                reasons += reason
                CloudReprovision.Provisioned("companion-at-${++next}", clock + 900_000L)
            },
        )
        // A long-lived panel keeps the first bearer while the session renews it.
        assertEquals("companion-at-2", lifecycle.bearerFor("companion-at"))
        assertEquals(CloudSession("companion-at-2", null, now + 900_000L), store.session)

        // The panel's stale bearer comes back with a 401 while the replacement is due itself.
        clock += 880_000L
        assertEquals("companion-at-3", lifecycle.recoverRejected("companion-at"))
        // The refused bearer is the old one; the bearer the session holds was never refused, so
        // Companion is asked for a fresher bearer, not told that this one was rejected.
        assertEquals(listOf(CloudReprovisionReason.Expiring, CloudReprovisionReason.Expiring), reasons)
        assertEquals("companion-at-3", store.session?.accessToken)
    }

    @Test
    fun `an older bearer gets the current one renewed first when that is due too`() = runBlocking<Unit> {
        val store = MemoryStore(provisioned(expiresInMs = 30_000L))
        var clock = now
        var next = 1
        val lifecycle = CloudTokenLifecycle(
            store = store,
            refresher = { error("unused") },
            nowMs = { clock },
            reprovisioner = { _, _ -> CloudReprovision.Provisioned("companion-at-${++next}", clock + 900_000L) },
        )
        assertEquals("companion-at-2", lifecycle.bearerFor("companion-at"))

        // A long-lived panel still holds the first bearer when the second runs out.
        clock += 900_000L
        assertEquals("companion-at-3", lifecycle.bearerFor("companion-at"))
        assertEquals("companion-at-3", store.session?.accessToken)
    }

    @Test
    fun `a self-hosted server carrying the same bearer never gets a renewed Cloud bearer`() = runBlocking<Unit> {
        val cloud = "https://hosted.example/v1/speechkit"
        val store = MemoryStore(provisioned(expiresInMs = 30_000L).copy(origin = cloud))
        var calls = 0
        val lifecycle = CloudTokenLifecycle(
            store = store,
            refresher = { error("unused") },
            nowMs = { now },
            reprovisioner = { _, _ -> calls++; CloudReprovision.Provisioned("companion-at-2", now + 900_000L) },
        )

        assertEquals("companion-at", lifecycle.bearerFor("companion-at", origin = "https://speech.home.example"))
        assertNull(lifecycle.recoverRejected("companion-at", origin = "https://speech.home.example"))
        assertEquals(0, calls)

        assertEquals("companion-at-2", lifecycle.bearerFor("companion-at", origin = cloud))
        assertEquals(1, calls)
    }
}
