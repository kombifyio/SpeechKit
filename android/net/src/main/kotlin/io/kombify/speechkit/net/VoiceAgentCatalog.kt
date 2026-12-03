package io.kombify.speechkit.net

import com.squareup.moshi.Json
import com.squareup.moshi.JsonClass
import io.kombify.speechkit.domain.ConnectionProfile
import java.io.IOException

/** A Voice Agent profile projected from the canonical SpeechKit catalog. */
@JsonClass(generateAdapter = true)
data class VoiceAgentProfile(
    val id: String = "",
    val mode: String = "",
    val name: String = "",
    val provider: String? = null,
    val providerKind: String = "",
    val executionMode: String? = null,
    val modelId: String? = null,
    val adapterKind: String? = null,
    val capabilities: List<String> = emptyList(),
    val authRequirement: String? = null,
    val transport: String? = null,
    @Json(name = "inferenceAllowed") val inferenceAllowed: Boolean = false,
    val variants: List<VoiceAgentVariant> = emptyList(),
) {
    /** Whether the profile declares an actual native realtime WebSocket provider. */
    val isNativeRealtimeEndpoint: Boolean
        get() = providerKind == PROVIDER_KIND_DIRECT &&
            transport == TRANSPORT_WEBSOCKET &&
            inferenceAllowed &&
            CAPABILITY_REALTIME_AUDIO in capabilities &&
            !provider.isNullOrBlank()

    /**
     * Whether the profile is a cloud pipeline (Hugging Face, OpenRouter) that the
     * server's cascaded pipeline serves. The pipeline reasons in the person's own
     * mode, so the profile's provider alias only selects it.
     */
    val isCloudPipelineEndpoint: Boolean
        get() = providerKind == PROVIDER_KIND_CLOUD &&
            transport == TRANSPORT_PIPELINE &&
            adapterKind == ADAPTER_VOICE_PIPELINE &&
            inferenceAllowed &&
            !provider.isNullOrBlank()

    /** Profiles a server can open for a Voice Agent session: native realtime or cloud pipeline. */
    val isSelectableEndpoint: Boolean
        get() = isNativeRealtimeEndpoint || isCloudPipelineEndpoint

    companion object {
        const val PROVIDER_KIND_CLOUD = "cloud_provider"
        const val TRANSPORT_PIPELINE = "pipeline"
        const val ADAPTER_VOICE_PIPELINE = "voice_pipeline"
        const val PROVIDER_KIND_DIRECT = "direct_provider"
        const val TRANSPORT_WEBSOCKET = "websocket"
        const val CAPABILITY_REALTIME_AUDIO = "realtime_audio"
    }
}

/** A selectable model or deployment variant of a Voice Agent profile. */
@JsonClass(generateAdapter = true)
data class VoiceAgentVariant(
    val id: String = "",
    val name: String = "",
    val modelId: String = "",
    val description: String? = null,
    val recommended: Boolean = false,
)

/** A retired model ID and its canonical successor, generated from Go catalog.RetiredModels. */
@JsonClass(generateAdapter = true)
data class RetiredModel(
    val provider: String = "",
    val modelId: String = "",
    val replacement: String = "",
)

/** The profile catalog uses the same `{profiles:[...]}` envelope as the REST API. */
@JsonClass(generateAdapter = true)
data class VoiceAgentProfileCatalog(
    val profiles: List<VoiceAgentProfile> = emptyList(),
    val retiredModels: List<RetiredModel> = emptyList(),
)

/** Runtime readiness for one profile on the selected SpeechKit server. */
@JsonClass(generateAdapter = true)
data class VoiceAgentReadiness(
    val schemaVersion: String? = null,
    val profileId: String = "",
    val mode: String = "",
    val providerKind: String = "",
    val active: Boolean = false,
    val default: Boolean = false,
    val configured: Boolean = false,
    val credentialsReady: Boolean = false,
    val runtimeReady: Boolean = false,
    val capabilityReady: Boolean = false,
    val ready: Boolean = false,
    val blockedByScope: Boolean = false,
    val disabledReasonId: String? = null,
    val missing: List<String> = emptyList(),
)

@JsonClass(generateAdapter = true)
data class VoiceAgentReadinessCatalog(
    val readiness: List<VoiceAgentReadiness> = emptyList(),
)

/** Local copy of the canonical profile projection for account-free setup. */
object VoiceAgentCatalog {
    private const val RESOURCE = "/speechkit-voice-profiles.json"
    private val adapter = DictationStreamCodec.defaultMoshi().adapter(VoiceAgentProfileCatalog::class.java)

    private fun bundledCatalog(): VoiceAgentProfileCatalog {
        val stream = VoiceAgentCatalog::class.java.getResourceAsStream(RESOURCE)
            ?: throw IllegalStateException("Bundled SpeechKit Voice Agent catalog is missing")
        return stream.use { input ->
            val catalog = adapter.fromJson(input.readBytes().toString(Charsets.UTF_8))
                ?: throw IOException("Bundled SpeechKit Voice Agent catalog is empty")
            require(catalog.profiles.isNotEmpty()) { "Bundled SpeechKit Voice Agent catalog has no profiles" }
            catalog
        }
    }

    fun bundled(): List<VoiceAgentProfile> = bundledCatalog().profiles

    /**
     * Returns the canonical Gemini Live model ID from the bundled SpeechKit
     * catalog projection (`speechkit-voice-profiles.json`), falling back to
     * [ConnectionProfile.DEFAULT_GEMINI_LIVE_MODEL] only if the profile omits one.
     */
    fun defaultGeminiLiveModel(): String =
        runCatching { bundled() }.getOrNull()
            ?.firstOrNull { it.adapterKind == "gemini_live" }
            ?.modelId
            ?.takeIf { it.isNotBlank() }
            ?: ConnectionProfile.DEFAULT_GEMINI_LIVE_MODEL

    /**
     * Resolves a saved Gemini Live model preference, migrating blank or retired
     * Google model IDs using the catalog-generated `retiredModels` table while
     * preserving any explicit non-retired override.
     */
    fun normalizeGeminiLiveModel(saved: String?): String {
        val trimmed = saved?.trim().orEmpty()
        if (trimmed.isEmpty()) {
            return defaultGeminiLiveModel()
        }
        val replacement = runCatching { bundledCatalog().retiredModels }.getOrNull()
            ?.firstOrNull {
                it.provider.equals("google", ignoreCase = true) &&
                    it.modelId.equals(trimmed, ignoreCase = true)
            }
            ?.replacement
            ?.takeIf { it.isNotBlank() }
        return replacement ?: trimmed
    }

    /**
     * Filters a server's catalog to native realtime and cloud pipeline profiles that the same
     * server currently reports ready. Catalog membership alone is metadata,
     * not evidence that an endpoint is configured or usable.
     */
    fun eligibleEndpointProfiles(
        profiles: List<VoiceAgentProfile>,
        readiness: List<VoiceAgentReadiness>,
    ): List<VoiceAgentProfile> {
        val readyIds = readiness.asSequence()
            .filter { it.mode == "voice_agent" && it.ready }
            .map { it.profileId }
            .toSet()
        return profiles.filter { it.isSelectableEndpoint && it.id in readyIds }
    }
}
