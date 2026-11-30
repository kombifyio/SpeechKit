package io.kombify.speechkit.app.hybrid

import android.content.Context
import io.kombify.speechkit.R
import io.kombify.speechkit.domain.ExecutionFailure
import io.kombify.speechkit.domain.ExecutionFailureKind
import io.kombify.speechkit.hybrid.DeviceReadiness
import java.util.Locale

internal fun Context.hybridErrorMessage(
    error: Throwable,
    fallbackRes: Int = R.string.hybrid_failed,
): String {
    val failure = generateSequence(error) { it.cause }
        .take(6)
        .filterIsInstance<ExecutionFailure>()
        .firstOrNull()
    val res = when (failure?.kind) {
        ExecutionFailureKind.UNAVAILABLE -> R.string.hybrid_error_unavailable
        ExecutionFailureKind.AUTHORIZATION -> R.string.hybrid_error_authorization
        ExecutionFailureKind.POLICY_DENIED -> R.string.hybrid_error_policy_denied
        ExecutionFailureKind.SAFETY -> R.string.hybrid_error_safety
        ExecutionFailureKind.TRANSIENT -> R.string.hybrid_error_transient
        ExecutionFailureKind.INTERRUPTED -> R.string.hybrid_error_interrupted
        ExecutionFailureKind.OTHER, null -> fallbackRes
    }
    return getString(res)
}

internal fun Context.readinessLabel(readiness: DeviceReadiness?): String = when (readiness) {
    null -> getString(R.string.hybrid_readiness_checking)
    DeviceReadiness.AVAILABLE -> getString(R.string.hybrid_readiness_available)
    DeviceReadiness.DOWNLOADABLE -> getString(R.string.hybrid_readiness_downloadable)
    DeviceReadiness.DOWNLOADING -> getString(R.string.hybrid_readiness_downloading)
    DeviceReadiness.UNAVAILABLE -> getString(R.string.hybrid_readiness_unavailable)
    DeviceReadiness.UNKNOWN -> getString(R.string.hybrid_readiness_unknown)
}

internal fun formatLatency(latencyMs: Long): String = when {
    latencyMs <= 0L -> ""
    latencyMs < 1_000L -> "${latencyMs} ms"
    else -> String.format(Locale.US, "%.1f s", latencyMs / 1000.0)
}
