package io.kombify.speechkit.ime

import android.Manifest
import android.app.Activity
import android.app.AlertDialog
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.content.res.Configuration
import android.net.Uri
import android.os.Bundle
import android.os.SystemClock
import android.provider.Settings
import androidx.activity.ComponentActivity
import androidx.activity.result.contract.ActivityResultContracts
import androidx.annotation.StringRes
import androidx.core.app.ActivityCompat
import androidx.core.content.ContextCompat
import kotlinx.coroutines.flow.MutableSharedFlow
import kotlinx.coroutines.flow.SharedFlow

/**
 * In-process relay for the trampoline's answer. A SharedFlow (not a result
 * callback) because requester and requestee live in different components: the
 * IME service asks, the activity answers, and neither holds a reference to
 * the other.
 */
object MicPermissionEvents {
    private val _results = MutableSharedFlow<Boolean>(extraBufferCapacity = 1)
    val results: SharedFlow<Boolean> = _results

    fun publish(granted: Boolean) {
        _results.tryEmit(granted)
    }
}

/**
 * Remembers that Android stopped asking for the microphone after a refusal.
 * Android tells an app so only in answer to a request, so without this every
 * tap would explain the microphone first and lead to the settings second.
 *
 * A question that was only closed, with Back or a tap outside, gets the same
 * answer as a lasting refusal, but Android asks again after it. A lasting
 * refusal differs in one of two ways: it follows an earlier refusal, or it
 * comes back at once because Android showed no question.
 */
object MicPermissionRefusal {
    private const val PREFS = "speechkit_microphone"
    private const val KEY_LASTING = "refused_for_good"

    /** Nobody reads and closes Android's question in this time. */
    private const val NO_QUESTION_MS = 600L

    private var askedAt: Long? = null
    private var refusedBefore = false

    fun isLasting(context: Context): Boolean =
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE).getBoolean(KEY_LASTING, false)

    /** Call this right before the request whose answer goes to [record]. */
    fun asking(activity: Activity) {
        askedAt = SystemClock.elapsedRealtime()
        refusedBefore = asksAgainAfterRefusal(activity)
    }

    /** Keeps the answer to a request; true when only the app's settings page can still allow it. */
    fun record(activity: Activity, granted: Boolean): Boolean {
        val noQuestion = askedAt?.let { SystemClock.elapsedRealtime() - it < NO_QUESTION_MS } == true
        val lasting = !granted && !asksAgainAfterRefusal(activity) && (refusedBefore || noQuestion)
        askedAt = null
        refusedBefore = false
        activity.getSharedPreferences(PREFS, Context.MODE_PRIVATE).edit().putBoolean(KEY_LASTING, lasting).apply()
        return lasting
    }

    private fun asksAgainAfterRefusal(activity: Activity): Boolean =
        ActivityCompat.shouldShowRequestPermissionRationale(activity, Manifest.permission.RECORD_AUDIO)
}

/**
 * Translucent trampoline that requests RECORD_AUDIO on behalf of the IME
 * window (services cannot show the runtime-permission dialog). It says what
 * the microphone is for before Android asks, because a keyboard enabled in the
 * system settings never went through the app's own setup, and it opens the
 * app's settings page once Android does not ask any more.
 * `excludeFromRecents` + empty task affinity in the manifest keep it invisible
 * in recents, and it is gone the moment the person answered or left.
 */
class MicPermissionTrampolineActivity : ComponentActivity() {

    /** Android's own dialog is open; its answer arrives in [launcher]. */
    private var asking = false
    private var dialog: AlertDialog? = null

    private val launcher = registerForActivityResult(
        ActivityResultContracts.RequestPermission(),
    ) { granted ->
        asking = false
        if (!MicPermissionRefusal.record(this, granted)) {
            answer(granted)
        } else {
            // Android shows no prompt any more after a second refusal; only the
            // app's settings page can still allow it.
            explain(R.string.speechkit_ime_mic_settings) {
                startActivity(
                    Intent(
                        Settings.ACTION_APPLICATION_DETAILS_SETTINGS,
                        Uri.fromParts("package", packageName, null),
                    ).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK),
                )
                answer(false)
            }
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        val granted = ContextCompat.checkSelfPermission(
            this, Manifest.permission.RECORD_AUDIO,
        ) == PackageManager.PERMISSION_GRANTED
        if (granted) {
            answer(true)
            return
        }
        asking = savedInstanceState?.getBoolean(STATE_ASKING) == true
        if (asking) return
        if (MicPermissionRefusal.isLasting(this)) {
            // Android answers at once and shows nothing, so the only dialog is
            // the one that opens the settings. If it does ask again, because
            // the permission was reset there, its own question comes up.
            ask()
        } else {
            explain(R.string.speechkit_ime_mic_allow) { ask() }
        }
    }

    private fun ask() {
        asking = true
        MicPermissionRefusal.asking(this)
        launcher.launch(Manifest.permission.RECORD_AUDIO)
    }

    override fun onSaveInstanceState(outState: Bundle) {
        super.onSaveInstanceState(outState)
        outState.putBoolean(STATE_ASKING, asking)
    }

    override fun onStop() {
        super.onStop()
        if (!asking && !isChangingConfigurations && !isFinishing) answer(false)
    }

    override fun onDestroy() {
        dialog?.dismiss()
        super.onDestroy()
    }

    private fun explain(@StringRes action: Int, onAction: () -> Unit) {
        val night = resources.configuration.uiMode and Configuration.UI_MODE_NIGHT_MASK ==
            Configuration.UI_MODE_NIGHT_YES
        val theme = if (night) {
            android.R.style.Theme_DeviceDefault_Dialog_Alert
        } else {
            android.R.style.Theme_DeviceDefault_Light_Dialog_Alert
        }
        dialog = AlertDialog.Builder(this, theme)
            .setTitle(R.string.speechkit_ime_mic_title)
            .setMessage(R.string.speechkit_ime_mic_body)
            .setPositiveButton(action) { _, _ -> onAction() }
            .setNegativeButton(android.R.string.cancel) { _, _ -> answer(false) }
            .setOnCancelListener { answer(false) }
            .show()
    }

    private fun answer(granted: Boolean) {
        MicPermissionEvents.publish(granted)
        finish()
    }

    companion object {
        private const val STATE_ASKING = "asking"

        fun launch(context: Context) {
            context.startActivity(
                Intent(context, MicPermissionTrampolineActivity::class.java)
                    .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK),
            )
        }
    }
}
