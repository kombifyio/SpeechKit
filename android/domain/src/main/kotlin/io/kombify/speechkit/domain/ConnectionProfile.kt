package io.kombify.speechkit.domain

/**
 * Where dictation, Assist, and Voice Agent audio goes. Shared by every Android
 * host so `:net` can own transport without owning the connection contract.
 *
 * Tier order: system on-device recognizer → own speechkit-server → BYOK
 * (B-M6) → local in-app models (B-M7).
 */
enum class DirectProvider { GEMINI }

sealed interface ConnectionProfile {
    /**
     * Zero-config default floor (B-M2b): the platform `SpeechRecognizer`,
     * on-device where available. No server, no keys; the session records its
     * own audio (`StreamingSttSession.capturesOwnAudio`).
     *
     * @param preferOffline sets `RecognizerIntent.EXTRA_PREFER_OFFLINE` on
     *   the pre-API-31 fallback path; the API 31+ on-device recognizer is
     *   offline by construction.
     */
    data class SystemOnDevice(val preferOffline: Boolean = true) : ConnectionProfile

    /**
     * A speechkit-server reachable over the network.
     *
     * @param baseUrl e.g. "https://speechkit.example.com" or "http://192.168.1.10:8080"
     * @param bearerToken service token for auth modes bearer / bearer_or_edge /
     *   bearer_or_oidc; null for auth mode "none" (LAN setups).
     */
    data class Server(
        val baseUrl: String,
        val bearerToken: String? = null,
        /** Persistent identity of an independently signed-in Cloud session. */
        val cloudSessionGeneration: String? = null,
        /** Local, non-secret custody identity, stable across bearer refresh. */
        val custodyId: String? = null,
        val selectionRevision: Long? = null,
        /** False if a saved credential exists but cannot be recovered from secure custody. */
        val credentialAvailable: Boolean = true,
    ) : ConnectionProfile {
        /** Base URL without trailing slashes, ready for path concatenation. */
        val normalizedBaseUrl: String get() = baseUrl.trim().trimEnd('/')

        /**
         * REST path on this profile. Origin SpeechKit is `/v1/dictation/...`.
         * A Companion-provisioned Gateway root ends with `/v1/speechkit`, so
         * the same origin path becomes `/v1/speechkit/dictation/...`.
         */
        fun endpoint(originPath: String): String {
            val base = normalizedBaseUrl
            val path = originPath.trimStart('/')
            return if (base.endsWith("/v1/speechkit")) {
                "$base/${path.removePrefix("v1/")}"
            } else {
                "$base/$path"
            }
        }
    }

    /** Direct provider streaming with user-supplied keys. Lands in B-M6. */
    data class Byok(
        val apiKey: String,
        val model: String = DEFAULT_GEMINI_LIVE_MODEL,
        val voice: String = "Kore",
        val credentialId: String,
        val provider: DirectProvider = DirectProvider.GEMINI,
        val selectionRevision: Long? = null,
    ) : ConnectionProfile {
        val hasUsableKey: Boolean get() = apiKey.isNotBlank()
        override fun toString(): String = "Byok(apiKey=[redacted], model=$model, voice=$voice, credentialId=$credentialId, provider=$provider, selectionRevision=$selectionRevision)"
    }

    /** Public Firebase client configuration; provider credentials remain in Firebase. */
    data class Firebase(
        val applicationId: String,
        val projectId: String,
        val apiKey: String,
        val cloudModel: String = "gemini-3.5-flash-lite",
        val liveModel: String = DEFAULT_GEMINI_LIVE_MODEL,
        val voice: String = "Kore",
        val debugAppCheck: Boolean = false,
        val selectionRevision: Long? = null,
    ) : ConnectionProfile {
        override fun toString(): String = "Firebase(projectId=$projectId, cloudModel=$cloudModel, liveModel=$liveModel, selectionRevision=$selectionRevision)"
    }

    /**
     * Fully on-device recognition with a downloaded Parakeet model (B-M7):
     * no server, no keys, no network once the model is installed. The host
     * pushes PCM like for the server tiers.
     */
    data object Local : ConnectionProfile

    companion object {
        /** Fallback Gemini Live model ID when the bundled catalog is unavailable in `:domain`. */
        const val DEFAULT_GEMINI_LIVE_MODEL: String = "gemini-4-live"
    }
}

fun ConnectionProfile.serverDisplayUrl(): String =
    (this as? ConnectionProfile.Server)?.baseUrl.orEmpty()

fun ConnectionProfile.serverDisplayToken(): String =
    (this as? ConnectionProfile.Server)?.bearerToken.orEmpty()

/** Log-safe identity: host and whether a bearer is present, never the secret. */
fun ConnectionProfile.describe(): String = when (this) {
    is ConnectionProfile.SystemOnDevice -> "on_device offline=$preferOffline"
    is ConnectionProfile.Server ->
        "server url=$normalizedBaseUrl credential=${if (!credentialAvailable) "unavailable" else if (bearerToken.isNullOrBlank()) "absent" else "present"}"
    is ConnectionProfile.Byok -> "byok model=$model voice=$voice"
    is ConnectionProfile.Firebase -> "firebase project=$projectId model=$liveModel"
    ConnectionProfile.Local -> "local"
}

/** Stable, non-secret local storage partition for a captured endpoint identity. */
fun ConnectionProfile.Server.storageScope(): String {
    val identity = normalizedBaseUrl + "\u0000" + (custodyId ?: cloudSessionGeneration ?: bearerToken.orEmpty())
    val digest = java.security.MessageDigest.getInstance("SHA-256").digest(identity.toByteArray())
    return "endpoint:" + digest.joinToString("") { "%02x".format(it) }
}
