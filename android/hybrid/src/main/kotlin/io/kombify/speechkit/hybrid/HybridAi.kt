package io.kombify.speechkit.hybrid

import android.content.Context
import android.graphics.Bitmap
import com.google.firebase.ai.DownloadStatus
import com.google.firebase.ai.InferenceMode
import com.google.firebase.ai.InferenceSource
import com.google.firebase.ai.OnDeviceConfig
import com.google.firebase.ai.OnDeviceModelOption
import com.google.firebase.ai.OnDeviceModelStatus
import com.google.firebase.ai.type.PublicPreviewAPI
import com.google.firebase.ai.type.content
import io.kombify.speechkit.log.VoiceLog
import io.kombify.speechkit.net.FirebaseAiProject
import io.kombify.speechkit.net.FirebaseAiServices
import io.kombify.speechkit.net.GenerationImage
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.flow.collect
import java.util.concurrent.ConcurrentHashMap

/** Public Firebase project identifiers. Cloud use additionally requires explicit permission. */
data class FirebaseProject(
    val applicationId: String,
    val projectId: String,
    val apiKey: String,
    val cloudModel: String,
    val allowCloud: Boolean = false,
    val appCheck: AppCheckMode = AppCheckMode.PLAY_INTEGRITY,
)

enum class AppCheckMode { PLAY_INTEGRITY, DEBUG }
enum class ModelCategory { AUTO, STABLE, PREVIEW, PREVIEW_FAST }
enum class DeviceReadiness { UNAVAILABLE, DOWNLOADABLE, DOWNLOADING, AVAILABLE, UNKNOWN }
enum class InferenceLocation { DEVICE, FIREBASE_CLOUD }
enum class HybridInferenceMode { ONLY_ON_DEVICE, PREFER_ON_DEVICE, PREFER_IN_CLOUD, ONLY_IN_CLOUD }
data class HybridGeneration(val text: String, val source: InferenceLocation, val modelName: String = "")
sealed interface DownloadProgress {
    data class Started(val bytes: Long) : DownloadProgress
    data class Progress(val bytes: Long) : DownloadProgress
    data object Completed : DownloadProgress
}

/** No automatic cloud fallback: the caller enforces destination policy. */
@OptIn(PublicPreviewAPI::class)
class HybridAi(context: Context, project: FirebaseProject, private val category: ModelCategory = ModelCategory.AUTO) {
    private val config = project
    private val ai = FirebaseAiServices.get(
        context,
        FirebaseAiProject(project.applicationId, project.projectId, project.apiKey, project.allowCloud, project.appCheck == AppCheckMode.DEBUG),
    )
    private val modelCache = ConcurrentHashMap<Pair<InferenceMode, OnDeviceModelOption>, com.google.firebase.ai.GenerativeModel>()

    @Volatile private var resolvedOption: OnDeviceModelOption? = fixedOption(category)
    @Volatile private var cachedDeviceModelName: String? = null

    init {
        require(project.applicationId.isNotBlank() && project.projectId.isNotBlank() && project.apiKey.isNotBlank())
        require(project.cloudModel.isNotBlank())
    }

    private fun fixedOption(cat: ModelCategory): OnDeviceModelOption? = when (cat) {
        ModelCategory.AUTO -> null
        ModelCategory.STABLE -> OnDeviceModelOption.STABLE
        ModelCategory.PREVIEW -> OnDeviceModelOption.PREVIEW
        ModelCategory.PREVIEW_FAST -> OnDeviceModelOption.PREVIEW_FAST
    }

    private fun modelFor(sdkMode: InferenceMode, option: OnDeviceModelOption): com.google.firebase.ai.GenerativeModel =
        modelCache.computeIfAbsent(sdkMode to option) {
            ai.generativeModel(
                modelName = config.cloudModel,
                onDeviceConfig = OnDeviceConfig(mode = sdkMode, modelOption = option),
            )
        }

    private val fallbackCache = ConcurrentHashMap<Pair<InferenceMode, OnDeviceModelOption>, com.google.firebase.ai.GenerativeModel>()

    /** The established cloud model that answers when the configured one is overloaded or not served. */
    private fun fallbackModelFor(sdkMode: InferenceMode, option: OnDeviceModelOption): com.google.firebase.ai.GenerativeModel =
        fallbackCache.computeIfAbsent(sdkMode to option) {
            ai.generativeModel(
                modelName = FALLBACK_CLOUD_MODEL,
                onDeviceConfig = OnDeviceConfig(mode = sdkMode, modelOption = option),
            )
        }

    private suspend fun probeOption(option: OnDeviceModelOption): DeviceReadiness {
        val ext = modelFor(InferenceMode.ONLY_ON_DEVICE, option).onDeviceExtension
        if (ext == null) {
            VoiceLog.w(VoiceLog.NET, "on-device probe option=$option: onDeviceExtension is null")
            return DeviceReadiness.UNAVAILABLE
        }
        return try {
            when (ext.checkStatus()) {
                OnDeviceModelStatus.UNAVAILABLE -> DeviceReadiness.UNAVAILABLE
                OnDeviceModelStatus.DOWNLOADABLE -> DeviceReadiness.DOWNLOADABLE
                OnDeviceModelStatus.DOWNLOADING -> DeviceReadiness.DOWNLOADING
                OnDeviceModelStatus.AVAILABLE -> DeviceReadiness.AVAILABLE
                else -> DeviceReadiness.UNKNOWN
            }
        } catch (cancelled: CancellationException) {
            throw cancelled
        } catch (error: Exception) {
            VoiceLog.w(VoiceLog.NET, "on-device probe option=$option failed: ${error.javaClass.simpleName}")
            DeviceReadiness.UNAVAILABLE
        }
    }

    /**
     * Resolves the best AICore on-device model option supported on this device.
     *
     * Consumer devices such as Samsung Galaxy Z Flip 6 / S24 / S25 ship Gemini Nano
     * under [OnDeviceModelOption.STABLE], while Pixel 9/10 preview channels may also
     * expose [OnDeviceModelOption.PREVIEW]. Probing all candidates safely guarantees
     * that a missing preview build never masks a working stable Gemini Nano model.
     */
    private suspend fun resolveOption(forceRefresh: Boolean = false): Pair<OnDeviceModelOption, DeviceReadiness> {
        val fixed = fixedOption(category)
        if (fixed != null) {
            val status = probeOption(fixed)
            resolvedOption = fixed
            return fixed to status
        }
        if (!forceRefresh) {
            val cached = resolvedOption
            if (cached != null) {
                val status = probeOption(cached)
                if (status == DeviceReadiness.AVAILABLE || status == DeviceReadiness.DOWNLOADING || status == DeviceReadiness.DOWNLOADABLE) {
                    return cached to status
                }
            }
        }
        val probed = mapOf(
            OnDeviceModelOption.STABLE to probeOption(OnDeviceModelOption.STABLE),
            OnDeviceModelOption.PREVIEW to probeOption(OnDeviceModelOption.PREVIEW),
            OnDeviceModelOption.PREVIEW_FAST to probeOption(OnDeviceModelOption.PREVIEW_FAST),
        )
        val availableOrder = listOf(OnDeviceModelOption.PREVIEW, OnDeviceModelOption.STABLE, OnDeviceModelOption.PREVIEW_FAST)
        val prepareOrder = listOf(OnDeviceModelOption.STABLE, OnDeviceModelOption.PREVIEW, OnDeviceModelOption.PREVIEW_FAST)
        val chosen = availableOrder.firstOrNull { probed[it] == DeviceReadiness.AVAILABLE }
            ?: prepareOrder.firstOrNull { probed[it] == DeviceReadiness.DOWNLOADING }
            ?: prepareOrder.firstOrNull { probed[it] == DeviceReadiness.DOWNLOADABLE }
            ?: prepareOrder.firstOrNull { probed[it] == DeviceReadiness.UNKNOWN }
            ?: OnDeviceModelOption.STABLE
        val status = probed[chosen] ?: DeviceReadiness.UNAVAILABLE
        if (resolvedOption != chosen) {
            cachedDeviceModelName = null
        }
        resolvedOption = chosen
        VoiceLog.i(
            VoiceLog.NET,
            "on-device probe stable=${probed[OnDeviceModelOption.STABLE]} preview=${probed[OnDeviceModelOption.PREVIEW]} " +
                "preview_fast=${probed[OnDeviceModelOption.PREVIEW_FAST]} chosen=$chosen status=$status",
        )
        return chosen to status
    }

    suspend fun readiness(): DeviceReadiness = classifySdkFailure {
        resolveOption(forceRefresh = true).second
    }

    /** SDK-reported model identity, when the selected on-device model supports it. */
    suspend fun deviceModelName(): String = classifySdkFailure {
        val option = resolvedOption ?: resolveOption().first
        val extension = checkNotNull(modelFor(InferenceMode.ONLY_ON_DEVICE, option).onDeviceExtension) { "On-device SDK unavailable" }
        extension.getModelName().also { if (it.isNotBlank()) cachedDeviceModelName = it }
    }

    suspend fun deviceModelNameOrNull(): String? = cachedDeviceModelName ?: runCatching { deviceModelName() }.getOrNull()

    suspend fun download(onProgress: (DownloadProgress) -> Unit) = classifySdkFailure {
        val (option, _) = resolveOption(forceRefresh = true)
        val extension = checkNotNull(modelFor(InferenceMode.ONLY_ON_DEVICE, option).onDeviceExtension) { "On-device SDK unavailable" }
        extension.download().collect { status ->
            when (status) {
                is DownloadStatus.DownloadStarted -> onProgress(DownloadProgress.Started(status.bytesToDownload))
                is DownloadStatus.DownloadInProgress -> onProgress(DownloadProgress.Progress(status.totalBytesDownloaded))
                is DownloadStatus.DownloadCompleted -> {
                    cachedDeviceModelName = null
                    onProgress(DownloadProgress.Completed)
                }
                is DownloadStatus.DownloadFailed -> throw status.exception
                else -> error("Unknown on-device download state")
            }
        }
    }

    suspend fun generateOnDevice(prompt: String, image: Bitmap? = null): HybridGeneration =
        generate(prompt, HybridInferenceMode.ONLY_ON_DEVICE, image)

    suspend fun generateFirebaseCloud(prompt: String, image: Bitmap? = null): HybridGeneration =
        generate(prompt, HybridInferenceMode.ONLY_IN_CLOUD, image)

    suspend fun generate(prompt: String, mode: HybridInferenceMode, image: Bitmap? = null): HybridGeneration {
        image?.let(GenerationImage::validate)
        require(prompt.isNotBlank() && prompt.length <= MAX_PROMPT_CHARS)
        check(mode == HybridInferenceMode.ONLY_ON_DEVICE || config.allowCloud) { "Firebase cloud is not enabled for this project" }
        val sdkMode = when (mode) {
            HybridInferenceMode.ONLY_ON_DEVICE -> InferenceMode.ONLY_ON_DEVICE
            HybridInferenceMode.PREFER_ON_DEVICE -> InferenceMode.PREFER_ON_DEVICE
            HybridInferenceMode.PREFER_IN_CLOUD -> InferenceMode.PREFER_IN_CLOUD
            HybridInferenceMode.ONLY_IN_CLOUD -> InferenceMode.ONLY_IN_CLOUD
        }
        val option = if (mode == HybridInferenceMode.ONLY_IN_CLOUD) {
            resolvedOption ?: OnDeviceModelOption.STABLE
        } else {
            val (bestOption, status) = resolveOption()
            if (mode == HybridInferenceMode.ONLY_ON_DEVICE &&
                (status == DeviceReadiness.DOWNLOADABLE || status == DeviceReadiness.DOWNLOADING)
            ) {
                // Prepare AICore weights automatically on first on-device use so keyboard
                // actions work out of the box without forcing a separate manual download step.
                download {}
            }
            bestOption
        }
        suspend fun run(model: com.google.firebase.ai.GenerativeModel) = classifySdkFailure {
            if (image == null) model.generateContent(prompt)
            else model.generateContent(content { image(image); text(prompt) })
        }
        var answeredBy = config.cloudModel
        val response = try {
            run(modelFor(sdkMode, option))
        } catch (failure: io.kombify.speechkit.domain.ExecutionFailure) {
            // Newest cloud models can be overloaded (503) or not yet served to a project; the same
            // request then goes to the established model of the same destination, and the result
            // names the model that actually answered. Device-only, authorization and safety
            // failures are final.
            val retryable = failure.kind in setOf(
                io.kombify.speechkit.domain.ExecutionFailureKind.TRANSIENT,
                io.kombify.speechkit.domain.ExecutionFailureKind.OTHER,
                io.kombify.speechkit.domain.ExecutionFailureKind.POLICY_DENIED,
            )
            if (!retryable || mode == HybridInferenceMode.ONLY_ON_DEVICE || config.cloudModel == FALLBACK_CLOUD_MODEL) throw failure
            VoiceLog.w(VoiceLog.NET, "cloud model  failed (); retrying with ")
            answeredBy = FALLBACK_CLOUD_MODEL
            run(fallbackModelFor(sdkMode, option))
        }
        val location = when (response.inferenceSource) {
            InferenceSource.ON_DEVICE -> InferenceLocation.DEVICE
            InferenceSource.IN_CLOUD -> InferenceLocation.FIREBASE_CLOUD
            else -> error("Unknown Firebase inference source")
        }
        check(mode != HybridInferenceMode.ONLY_ON_DEVICE || location == InferenceLocation.DEVICE)
        check(mode != HybridInferenceMode.ONLY_IN_CLOUD || location == InferenceLocation.FIREBASE_CLOUD)
        val resolvedModel = if (location == InferenceLocation.DEVICE) {
            deviceModelNameOrNull().orEmpty()
        } else {
            answeredBy
        }
        return HybridGeneration(checkNotNull(response.text) { "Model returned no text" }, location, resolvedModel)
    }

    companion object {
        private const val MAX_PROMPT_CHARS = 16000
        /** Established Firebase cloud model used when the configured (newest) model cannot answer. */
        const val FALLBACK_CLOUD_MODEL = "gemini-3.5-flash-lite"
    }
}
