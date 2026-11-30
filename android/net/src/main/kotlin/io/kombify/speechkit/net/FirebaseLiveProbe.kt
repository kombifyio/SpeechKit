package io.kombify.speechkit.net

import android.content.Context
import com.google.firebase.ai.type.LiveGenerationConfig
import com.google.firebase.ai.type.ResponseModality
import com.google.firebase.ai.type.SpeechConfig
import com.google.firebase.ai.type.Voice
import io.kombify.speechkit.domain.ConnectionProfile
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.withContext

/**
 * Connection check for the Voice Agent through Firebase AI Logic: opens one Live session with the
 * profile's model and voice and closes it again without sending audio. Proves that the project,
 * App Check, the model id and the network path accept a session; it does not hold a conversation.
 */
@OptIn(com.google.firebase.ai.type.PublicPreviewAPI::class)
object FirebaseLiveProbe {
    /** Returns the connect latency in milliseconds; throws the SDK's failure otherwise. */
    suspend fun connect(context: Context, profile: ConnectionProfile.Firebase): Long = withContext(Dispatchers.IO) {
        StoredConnectionSelection(context).requireCurrent(profile)
        NetworkUseGuard.checkAllowed()
        val config = LiveGenerationConfig.Builder()
            .setResponseModality(ResponseModality.AUDIO)
            .setSpeechConfig(SpeechConfig(Voice(profile.voice)))
            .build()
        val ai = FirebaseAiServices.get(context, FirebaseAiProject(profile.applicationId, profile.projectId, profile.apiKey, true, profile.debugAppCheck))
        val started = android.os.SystemClock.elapsedRealtime()
        val session = ai.liveModel(profile.liveModel, config).connect()
        val latency = android.os.SystemClock.elapsedRealtime() - started
        withContext(NonCancellable) { runCatching { session.close() } }
        latency
    }
}
