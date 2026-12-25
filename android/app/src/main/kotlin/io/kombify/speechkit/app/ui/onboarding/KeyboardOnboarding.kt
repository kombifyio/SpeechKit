package io.kombify.speechkit.app.ui.onboarding

import android.Manifest
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.net.Uri
import android.provider.Settings
import android.view.ViewTreeObserver
import android.view.inputmethod.InputMethodManager
import androidx.activity.compose.LocalActivity
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.animation.core.animateFloatAsState
import androidx.compose.animation.core.tween
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.rounded.AutoAwesome
import androidx.compose.material.icons.rounded.CheckCircle
import androidx.compose.material.icons.rounded.ChevronRight
import androidx.compose.material.icons.rounded.Cloud
import androidx.compose.material.icons.rounded.GraphicEq
import androidx.compose.material.icons.rounded.Lock
import androidx.compose.material.icons.rounded.Mic
import androidx.compose.material.icons.rounded.RadioButtonUnchecked
import androidx.compose.material3.Button
import androidx.compose.material3.Card
import androidx.compose.material3.CardDefaults
import androidx.compose.material3.ElevatedCard
import androidx.compose.material3.Icon
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalLifecycleOwner
import androidx.compose.ui.platform.LocalView
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import androidx.core.content.ContextCompat
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.LifecycleEventObserver
import io.kombify.speechkit.R
import io.kombify.speechkit.app.keyboard.KeyboardStripPreferences
import io.kombify.speechkit.ime.MicPermissionRefusal

private const val TOTAL_ONBOARDING_STEPS = 5

/**
 * Full 5-step guided onboarding wizard for SpeechKit Android:
 * 1. Welcome & modes (native On-Device + Short-tap / Long-press Local ↔ Cloud)
 * 2. Activate & select SpeechKit Keyboard (live window-focus + resume tracking)
 * 3. Microphone permission (direct system prompt, skippable)
 * 4. Local & hosted cloud connection choice (auto-reflects Companion/Cloud state)
 * 5. Customize keyboard bar & try SpeechKit Keyboard live
 */
@Composable
fun SpeechKitOnboardingFlow(
    initialStep: Int = 0,
    isKeyboardEnabled: Boolean,
    isCloudConnected: Boolean,
    onConnectCloud: () -> Unit,
    onComplete: () -> Unit,
    modifier: Modifier = Modifier,
) {
    val context = LocalContext.current
    var step by remember(initialStep) { mutableIntStateOf(initialStep.coerceIn(0, TOTAL_ONBOARDING_STEPS - 1)) }
    val targetProgress = (step + 1).toFloat() / TOTAL_ONBOARDING_STEPS.toFloat()
    val animatedProgress by animateFloatAsState(
        targetValue = targetProgress,
        animationSpec = tween(durationMillis = 260),
        label = "onboarding progress",
    )

    Column(
        modifier = modifier
            .fillMaxSize()
            .verticalScroll(rememberScrollState())
            .padding(16.dp),
        verticalArrangement = Arrangement.spacedBy(16.dp),
    ) {
        // Step progress header
        Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.SpaceBetween,
            ) {
                Text(
                    text = stringResource(R.string.onboarding_step_progress, step + 1, TOTAL_ONBOARDING_STEPS),
                    style = MaterialTheme.typography.labelMedium,
                    color = MaterialTheme.colorScheme.primary,
                    fontWeight = FontWeight.Medium,
                )
                TextButton(onClick = onComplete) {
                    Text(stringResource(R.string.onboarding_skip))
                }
            }
            LinearProgressIndicator(
                progress = { animatedProgress },
                modifier = Modifier
                    .fillMaxWidth()
                    .height(6.dp)
                    .clip(RoundedCornerShape(3.dp)),
            )
        }

        when (step) {
            0 -> WelcomeStep(onNext = { step = 1 })
            1 -> {
                KeyboardOnboardingWizard(
                    isKeyboardEnabled = isKeyboardEnabled,
                    isKeyboardSelected = KeyboardSetupChecker.isKeyboardSelected(context),
                    onComplete = { step = 2 },
                    onBack = { step = 0 },
                )
            }
            2 -> MicrophonePermissionStep(
                onBack = { step = 1 },
                onNext = { step = 3 },
            )
            3 -> ConnectionModeStep(
                isCloudConnected = isCloudConnected,
                onConnectCloud = onConnectCloud,
                onBack = { step = 2 },
                onNext = { step = 4 },
            )
            else -> CustomizeAndTryStep(
                onBack = { step = 3 },
                onFinish = onComplete,
            )
        }
    }
}

@Composable
private fun WelcomeStep(onNext: () -> Unit) {
    Column(verticalArrangement = Arrangement.spacedBy(12.dp)) {
        Text(
            text = stringResource(R.string.onboarding_welcome),
            style = MaterialTheme.typography.headlineMedium,
            fontWeight = FontWeight.Bold,
        )
        Text(
            text = stringResource(R.string.onboarding_intro),
            style = MaterialTheme.typography.bodyLarge,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )

        Spacer(Modifier.height(4.dp))

        OnboardingModeCard(
            title = stringResource(R.string.mode_dictate),
            description = stringResource(R.string.onboarding_dictate_body),
            requirement = stringResource(R.string.onboarding_dictate_requirement),
            icon = Icons.Rounded.Mic,
        )
        OnboardingModeCard(
            title = stringResource(R.string.mode_assist),
            description = stringResource(R.string.onboarding_assist_body),
            requirement = stringResource(R.string.onboarding_assist_requirement),
            icon = Icons.Rounded.AutoAwesome,
        )
        OnboardingModeCard(
            title = stringResource(R.string.mode_voice_agent),
            description = stringResource(R.string.onboarding_voice_agent_body),
            requirement = stringResource(R.string.onboarding_voice_agent_requirement),
            icon = Icons.Rounded.GraphicEq,
        )

        Text(
            text = stringResource(R.string.onboarding_modes_note),
            style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )

        Spacer(Modifier.height(4.dp))

        Button(
            onClick = onNext,
            modifier = Modifier.fillMaxWidth(),
        ) {
            Text(stringResource(R.string.onboarding_setup_keyboard))
        }
    }
}

@Composable
private fun OnboardingModeCard(
    title: String,
    description: String,
    requirement: String,
    icon: ImageVector,
) {
    Card(
        modifier = Modifier.fillMaxWidth(),
        colors = CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.surfaceContainerHigh),
    ) {
        Column(modifier = Modifier.padding(16.dp)) {
            Row(
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(12.dp),
            ) {
                Box(
                    modifier = Modifier
                        .size(40.dp)
                        .clip(RoundedCornerShape(10.dp))
                        .background(MaterialTheme.colorScheme.primaryContainer),
                    contentAlignment = Alignment.Center,
                ) {
                    Icon(
                        imageVector = icon,
                        contentDescription = null,
                        tint = MaterialTheme.colorScheme.onPrimaryContainer,
                        modifier = Modifier.size(22.dp),
                    )
                }
                Text(title, style = MaterialTheme.typography.titleMedium, fontWeight = FontWeight.Bold)
            }
            Spacer(Modifier.height(8.dp))
            Text(description, style = MaterialTheme.typography.bodySmall)
            Spacer(Modifier.height(4.dp))
            Text(
                text = requirement,
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.primary,
            )
        }
    }
}

/**
 * Onboarding wizard step for activating and selecting the SpeechKit typing keyboard.
 *
 * Tracks both [Lifecycle.Event.ON_RESUME] (returning from Android Settings)
 * and [ViewTreeObserver.OnWindowFocusChangeListener] (returning from the
 * system `showInputMethodPicker()` dialog, which does not fire `ON_RESUME`).
 */
@Composable
fun KeyboardOnboardingWizard(
    isKeyboardEnabled: Boolean,
    isKeyboardSelected: Boolean,
    onComplete: () -> Unit,
    onBack: (() -> Unit)? = null,
    modifier: Modifier = Modifier,
) {
    val context = LocalContext.current
    val view = LocalView.current

    var liveKeyboardEnabled by remember { mutableStateOf(isKeyboardEnabled || KeyboardSetupChecker.isKeyboardEnabled(context)) }
    var liveKeyboardSelected by remember { mutableStateOf(isKeyboardSelected || KeyboardSetupChecker.isKeyboardSelected(context)) }
    val liveSetupComplete = KeyboardSetupChecker.isSetupComplete(liveKeyboardEnabled, liveKeyboardSelected)

    fun refreshState() {
        liveKeyboardEnabled = KeyboardSetupChecker.isKeyboardEnabled(context)
        liveKeyboardSelected = KeyboardSetupChecker.isKeyboardSelected(context)
    }

    val lifecycleOwner = LocalLifecycleOwner.current
    DisposableEffect(lifecycleOwner, view) {
        val lifecycleObserver = LifecycleEventObserver { _, event ->
            if (event == Lifecycle.Event.ON_RESUME) refreshState()
        }
        val focusListener = ViewTreeObserver.OnWindowFocusChangeListener { hasFocus ->
            if (hasFocus) refreshState()
        }
        lifecycleOwner.lifecycle.addObserver(lifecycleObserver)
        view.viewTreeObserver.addOnWindowFocusChangeListener(focusListener)
        onDispose {
            lifecycleOwner.lifecycle.removeObserver(lifecycleObserver)
            if (view.viewTreeObserver.isAlive) {
                view.viewTreeObserver.removeOnWindowFocusChangeListener(focusListener)
            }
        }
    }

    Column(
        modifier = modifier.fillMaxWidth(),
        verticalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        Text(
            text = stringResource(R.string.keyboard_onboarding_title),
            style = MaterialTheme.typography.headlineSmall,
            fontWeight = FontWeight.Bold,
        )

        Text(
            text = stringResource(R.string.keyboard_onboarding_intro),
            style = MaterialTheme.typography.bodyMedium,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )

        Spacer(modifier = Modifier.height(4.dp))

        OnboardingStep(
            stepNumber = 1,
            title = stringResource(R.string.keyboard_onboarding_step1_title),
            description = stringResource(R.string.keyboard_onboarding_step1_body),
            isCompleted = liveKeyboardEnabled,
            isActive = !liveKeyboardEnabled,
            buttonText = stringResource(R.string.keyboard_onboarding_step1_action),
            onAction = {
                context.startActivity(Intent(Settings.ACTION_INPUT_METHOD_SETTINGS).apply {
                    flags = Intent.FLAG_ACTIVITY_NEW_TASK
                })
            },
        )

        OnboardingStep(
            stepNumber = 2,
            title = stringResource(R.string.keyboard_onboarding_step2_title),
            description = stringResource(R.string.keyboard_onboarding_step2_body),
            isCompleted = liveKeyboardSelected,
            isActive = liveKeyboardEnabled && !liveKeyboardSelected,
            buttonText = stringResource(R.string.keyboard_onboarding_step2_action),
            onAction = {
                val imm = context.getSystemService(Context.INPUT_METHOD_SERVICE) as InputMethodManager
                imm.showInputMethodPicker()
            },
        )

        Spacer(modifier = Modifier.height(8.dp))

        Row(
            modifier = Modifier.fillMaxWidth(),
            horizontalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            if (onBack != null) {
                OutlinedButton(
                    onClick = onBack,
                    modifier = Modifier.weight(1f),
                ) {
                    Text(stringResource(R.string.keyboard_onboarding_back))
                }
            }
            if (liveSetupComplete) {
                Button(
                    onClick = onComplete,
                    modifier = Modifier.weight(1f),
                ) {
                    Text(stringResource(R.string.keyboard_onboarding_done))
                }
            } else {
                OutlinedButton(
                    onClick = onComplete,
                    modifier = Modifier.weight(1f),
                ) {
                    Text(stringResource(R.string.keyboard_onboarding_later))
                }
            }
        }
    }
}

@Composable
private fun MicrophonePermissionStep(
    onBack: () -> Unit,
    onNext: () -> Unit,
) {
    val context = LocalContext.current
    val activity = LocalActivity.current
    var micGranted by remember { mutableStateOf(hasMicPermission(context)) }
    var micBlocked by remember { mutableStateOf(false) }
    val launcher = rememberLauncherForActivityResult(ActivityResultContracts.RequestPermission()) { granted ->
        micGranted = granted || hasMicPermission(context)
        // Android shows no prompt any more after a second refusal; only the app's
        // settings page can still allow it.
        micBlocked = activity != null && MicPermissionRefusal.record(activity, micGranted)
    }

    val lifecycleOwner = LocalLifecycleOwner.current
    DisposableEffect(lifecycleOwner) {
        val observer = LifecycleEventObserver { _, event ->
            if (event == Lifecycle.Event.ON_RESUME) {
                micGranted = hasMicPermission(context)
            }
        }
        lifecycleOwner.lifecycle.addObserver(observer)
        onDispose { lifecycleOwner.lifecycle.removeObserver(observer) }
    }

    Column(verticalArrangement = Arrangement.spacedBy(12.dp)) {
        Text(
            text = stringResource(R.string.onboarding_mic_title),
            style = MaterialTheme.typography.headlineSmall,
            fontWeight = FontWeight.Bold,
        )
        Text(
            text = stringResource(R.string.onboarding_mic_body),
            style = MaterialTheme.typography.bodyMedium,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )

        Card(
            modifier = Modifier.fillMaxWidth(),
            colors = CardDefaults.cardColors(
                containerColor = if (micGranted) MaterialTheme.colorScheme.primaryContainer.copy(alpha = 0.35f)
                else MaterialTheme.colorScheme.surfaceContainerHigh,
            ),
        ) {
            Row(
                modifier = Modifier.padding(16.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(12.dp),
            ) {
                Icon(
                    imageVector = if (micGranted) Icons.Rounded.CheckCircle else Icons.Rounded.Mic,
                    contentDescription = null,
                    tint = MaterialTheme.colorScheme.primary,
                    modifier = Modifier.size(28.dp),
                )
                Column(modifier = Modifier.weight(1f)) {
                    Text(
                        text = if (micGranted) stringResource(R.string.onboarding_mic_granted)
                        else stringResource(R.string.onboarding_mic_title),
                        style = MaterialTheme.typography.titleSmall,
                        fontWeight = FontWeight.Medium,
                    )
                }
            }
            if (!micGranted) {
                Button(
                    onClick = {
                        if (micBlocked) {
                            context.startActivity(
                                Intent(
                                    Settings.ACTION_APPLICATION_DETAILS_SETTINGS,
                                    Uri.fromParts("package", context.packageName, null),
                                ),
                            )
                        } else {
                            activity?.let(MicPermissionRefusal::asking)
                            launcher.launch(Manifest.permission.RECORD_AUDIO)
                        }
                    },
                    modifier = Modifier
                        .fillMaxWidth()
                        .padding(start = 16.dp, end = 16.dp, bottom = 16.dp),
                ) {
                    Text(
                        stringResource(
                            if (micBlocked) R.string.onboarding_mic_settings else R.string.onboarding_mic_action,
                        ),
                    )
                }
            }
        }

        Spacer(Modifier.height(8.dp))

        Row(
            modifier = Modifier.fillMaxWidth(),
            horizontalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            OutlinedButton(onClick = onBack, modifier = Modifier.weight(1f)) {
                Text(stringResource(R.string.keyboard_onboarding_back))
            }
            Button(onClick = onNext, modifier = Modifier.weight(1f)) {
                Text(stringResource(R.string.onboarding_next))
            }
        }
    }
}

@Composable
private fun ConnectionModeStep(
    isCloudConnected: Boolean,
    onConnectCloud: () -> Unit,
    onBack: () -> Unit,
    onNext: () -> Unit,
) {
    Column(verticalArrangement = Arrangement.spacedBy(12.dp)) {
        Text(
            text = stringResource(R.string.onboarding_connection_title),
            style = MaterialTheme.typography.headlineSmall,
            fontWeight = FontWeight.Bold,
        )
        Text(
            text = stringResource(R.string.onboarding_connection_body),
            style = MaterialTheme.typography.bodyMedium,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )

        Card(
            modifier = Modifier.fillMaxWidth(),
            colors = CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.primaryContainer.copy(alpha = 0.25f)),
        ) {
            Row(
                modifier = Modifier.padding(16.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(12.dp),
            ) {
                Icon(
                    imageVector = Icons.Rounded.Lock,
                    contentDescription = null,
                    tint = MaterialTheme.colorScheme.primary,
                )
                Column(modifier = Modifier.weight(1f)) {
                    Text(
                        text = stringResource(R.string.onboarding_connection_local_title),
                        style = MaterialTheme.typography.titleSmall,
                        fontWeight = FontWeight.SemiBold,
                    )
                    Text(
                        text = stringResource(R.string.onboarding_connection_local_body),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
                Icon(
                    imageVector = Icons.Rounded.CheckCircle,
                    contentDescription = null,
                    tint = MaterialTheme.colorScheme.primary,
                )
            }
        }

        Card(
            modifier = Modifier.fillMaxWidth(),
            colors = CardDefaults.cardColors(
                containerColor = if (isCloudConnected) MaterialTheme.colorScheme.primaryContainer.copy(alpha = 0.35f)
                else MaterialTheme.colorScheme.surfaceContainerHigh,
            ),
        ) {
            Column(
                modifier = Modifier.padding(16.dp),
                verticalArrangement = Arrangement.spacedBy(10.dp),
            ) {
                Row(
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(12.dp),
                ) {
                    Icon(
                        imageVector = Icons.Rounded.Cloud,
                        contentDescription = null,
                        tint = MaterialTheme.colorScheme.primary,
                    )
                    Column(modifier = Modifier.weight(1f)) {
                        Text(
                            text = stringResource(R.string.onboarding_connection_cloud_title),
                            style = MaterialTheme.typography.titleSmall,
                            fontWeight = FontWeight.SemiBold,
                        )
                        Text(
                            text = if (isCloudConnected) stringResource(R.string.onboarding_connection_cloud_connected)
                            else stringResource(R.string.onboarding_connection_cloud_body),
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                    if (isCloudConnected) {
                        Icon(
                            imageVector = Icons.Rounded.CheckCircle,
                            contentDescription = null,
                            tint = MaterialTheme.colorScheme.primary,
                        )
                    }
                }
                if (!isCloudConnected) {
                    OutlinedButton(
                        onClick = onConnectCloud,
                        modifier = Modifier.fillMaxWidth(),
                    ) {
                        Text(stringResource(R.string.onboarding_connection_cloud_connect))
                    }
                }
            }
        }

        Spacer(Modifier.height(8.dp))

        Row(
            modifier = Modifier.fillMaxWidth(),
            horizontalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            OutlinedButton(onClick = onBack, modifier = Modifier.weight(1f)) {
                Text(stringResource(R.string.keyboard_onboarding_back))
            }
            Button(onClick = onNext, modifier = Modifier.weight(1f)) {
                Text(stringResource(R.string.onboarding_next))
            }
        }
    }
}

@Composable
private fun CustomizeAndTryStep(
    onBack: () -> Unit,
    onFinish: () -> Unit,
) {
    val context = LocalContext.current
    val actions = remember { KeyboardStripPreferences.availableActions() }
    var sampleText by remember { mutableStateOf("") }

    Column(verticalArrangement = Arrangement.spacedBy(12.dp)) {
        Text(
            text = stringResource(R.string.onboarding_bar_title),
            style = MaterialTheme.typography.headlineSmall,
            fontWeight = FontWeight.Bold,
        )
        Text(
            text = stringResource(R.string.onboarding_bar_body),
            style = MaterialTheme.typography.bodyMedium,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )

        Card(
            modifier = Modifier.fillMaxWidth(),
            colors = CardDefaults.cardColors(containerColor = MaterialTheme.colorScheme.surfaceContainerHigh),
        ) {
            Column(
                modifier = Modifier.padding(16.dp),
                verticalArrangement = Arrangement.spacedBy(6.dp),
            ) {
                actions.forEach { action ->
                    var pinned by remember(action) {
                        mutableStateOf(KeyboardStripPreferences.isPinned(context, action))
                    }
                    Row(
                        modifier = Modifier.fillMaxWidth(),
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.spacedBy(12.dp),
                    ) {
                        Icon(
                            painter = painterResource(action.iconRes),
                            contentDescription = null,
                            tint = MaterialTheme.colorScheme.onSurfaceVariant,
                            modifier = Modifier.size(20.dp),
                        )
                        Text(
                            text = stringResource(action.labelRes),
                            style = MaterialTheme.typography.bodyMedium,
                            modifier = Modifier.weight(1f),
                        )
                        Switch(
                            checked = pinned,
                            onCheckedChange = { enabled ->
                                pinned = enabled
                                KeyboardStripPreferences.setPinned(context, action, enabled)
                            },
                        )
                    }
                }
            }
        }

        OutlinedTextField(
            value = sampleText,
            onValueChange = { sampleText = it },
            label = { Text(stringResource(R.string.onboarding_try_label)) },
            placeholder = { Text(stringResource(R.string.onboarding_try_placeholder)) },
            modifier = Modifier.fillMaxWidth(),
            minLines = 2,
        )

        Spacer(Modifier.height(4.dp))

        Row(
            modifier = Modifier.fillMaxWidth(),
            horizontalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            OutlinedButton(onClick = onBack, modifier = Modifier.weight(1f)) {
                Text(stringResource(R.string.keyboard_onboarding_back))
            }
            Button(onClick = onFinish, modifier = Modifier.weight(1f)) {
                Text(stringResource(R.string.onboarding_finish))
            }
        }
    }
}

/**
 * Getting Started checklist card for HomeTab: derives every step from real
 * device/product state so users can verify setup or replay the wizard anytime.
 */
@Composable
fun GettingStartedCard(
    keyboardComplete: Boolean,
    micGranted: Boolean,
    connectionReady: Boolean,
    hasFirstUse: Boolean,
    onOpenStep: (Int) -> Unit,
    onDismiss: () -> Unit,
    modifier: Modifier = Modifier,
) {
    val steps = listOf(
        Triple(stringResource(R.string.getting_started_step_keyboard), keyboardComplete, 1),
        Triple(stringResource(R.string.getting_started_step_mic), micGranted, 2),
        Triple(stringResource(R.string.getting_started_step_connection), connectionReady, 3),
        Triple(stringResource(R.string.getting_started_step_first_use), hasFirstUse, 4),
    )
    val completed = steps.count { it.second }
    val progress by animateFloatAsState(
        targetValue = completed.toFloat() / steps.size.toFloat(),
        animationSpec = tween(durationMillis = 260),
        label = "getting started progress",
    )
    val nextIncompleteStep = steps.firstOrNull { !it.second }?.third ?: 0

    ElevatedCard(modifier = modifier.fillMaxWidth()) {
        Column(
            modifier = Modifier.padding(16.dp),
            verticalArrangement = Arrangement.spacedBy(10.dp),
        ) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.SpaceBetween,
            ) {
                Column {
                    Text(
                        text = stringResource(R.string.getting_started_title),
                        style = MaterialTheme.typography.titleMedium,
                        fontWeight = FontWeight.SemiBold,
                    )
                    Text(
                        text = stringResource(R.string.getting_started_progress, completed, steps.size),
                        style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
                TextButton(onClick = onDismiss) {
                    Text(stringResource(R.string.getting_started_dismiss))
                }
            }

            LinearProgressIndicator(
                progress = { progress },
                modifier = Modifier
                    .fillMaxWidth()
                    .height(6.dp)
                    .clip(RoundedCornerShape(3.dp)),
            )

            steps.forEach { (title, done, wizardStep) ->
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .clip(RoundedCornerShape(8.dp))
                        .clickable { onOpenStep(wizardStep) }
                        .padding(vertical = 6.dp, horizontal = 4.dp),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(10.dp),
                ) {
                    Icon(
                        imageVector = if (done) Icons.Rounded.CheckCircle else Icons.Rounded.RadioButtonUnchecked,
                        contentDescription = null,
                        tint = if (done) MaterialTheme.colorScheme.primary else MaterialTheme.colorScheme.onSurfaceVariant,
                        modifier = Modifier.size(20.dp),
                    )
                    Text(
                        text = title,
                        style = MaterialTheme.typography.bodyMedium,
                        color = if (done) MaterialTheme.colorScheme.onSurfaceVariant else MaterialTheme.colorScheme.onSurface,
                        modifier = Modifier.weight(1f),
                    )
                    Icon(
                        imageVector = Icons.Rounded.ChevronRight,
                        contentDescription = null,
                        tint = MaterialTheme.colorScheme.onSurfaceVariant,
                        modifier = Modifier.size(18.dp),
                    )
                }
            }

            Button(
                onClick = { onOpenStep(nextIncompleteStep) },
                modifier = Modifier.fillMaxWidth(),
            ) {
                Text(stringResource(R.string.getting_started_open_wizard))
            }
        }
    }
}

private fun hasMicPermission(context: Context): Boolean =
    ContextCompat.checkSelfPermission(context, Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_GRANTED

@Composable
private fun OnboardingStep(
    stepNumber: Int,
    title: String,
    description: String,
    isCompleted: Boolean,
    isActive: Boolean,
    buttonText: String,
    onAction: () -> Unit,
) {
    Card(
        modifier = Modifier.fillMaxWidth(),
        colors = CardDefaults.cardColors(
            containerColor = when {
                isCompleted -> MaterialTheme.colorScheme.primaryContainer.copy(alpha = 0.3f)
                isActive -> MaterialTheme.colorScheme.surfaceContainerHigh
                else -> MaterialTheme.colorScheme.surfaceVariant.copy(alpha = 0.5f)
            },
        ),
    ) {
        Column(
            modifier = Modifier.padding(16.dp),
        ) {
            Row(
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(12.dp),
            ) {
                if (isCompleted) {
                    Icon(
                        imageVector = Icons.Rounded.CheckCircle,
                        contentDescription = null,
                        tint = MaterialTheme.colorScheme.primary,
                        modifier = Modifier.size(22.dp),
                    )
                } else {
                    Text(
                        text = "$stepNumber",
                        style = MaterialTheme.typography.titleMedium,
                        fontWeight = FontWeight.Bold,
                        color = MaterialTheme.colorScheme.onSurface,
                    )
                }

                Column(modifier = Modifier.weight(1f)) {
                    Text(
                        text = title,
                        style = MaterialTheme.typography.titleSmall,
                        fontWeight = FontWeight.Medium,
                    )
                    Text(
                        text = description,
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }

            if (isActive && !isCompleted) {
                Spacer(modifier = Modifier.height(12.dp))
                Button(onClick = onAction) {
                    Text(buttonText)
                }
            }
        }
    }
}

/**
 * Checks whether SpeechKit's own typing keyboard is enabled and in use.
 *
 * Detects the HeliBoard fork's [LatinIME], which this APK ships under its own
 * application id. The same APK also registers a voice-only IME
 * (`SpeechKitVoiceImeService`) for hopping over from a third-party keyboard;
 * that is not a typing keyboard, and treating it as one sent testers to a
 * panel with no keys. Standalone HeliBoard (`helium314.keyboard/...`) is still
 * rejected: it is a different application.
 */
object KeyboardSetupChecker {
    private const val LATIN_IME_CLASS = "helium314.keyboard.latin.LatinIME"

    internal fun isSpeechKitIme(ownPackage: String, id: String?): Boolean {
        val flattened = id ?: return false
        val separator = flattened.indexOf('/')
        if (separator <= 0 || separator == flattened.length - 1) return false
        if (flattened.substring(0, separator) != ownPackage) return false
        val className = flattened.substring(separator + 1)
        val qualified = if (className.startsWith(".")) ownPackage + className else className
        return qualified == LATIN_IME_CLASS
    }

    fun enabledInputMethodIds(context: Context): List<String> = try {
        val imm = context.getSystemService(Context.INPUT_METHOD_SERVICE) as InputMethodManager
        imm.enabledInputMethodList.map { it.id }
    } catch (e: Exception) {
        emptyList()
    }

    fun selectedInputMethodId(context: Context): String? = try {
        Settings.Secure.getString(
            context.contentResolver,
            Settings.Secure.DEFAULT_INPUT_METHOD,
        )
    } catch (e: Exception) {
        null
    }

    fun isKeyboardEnabled(context: Context): Boolean =
        enabledInputMethodIds(context).any { isSpeechKitIme(context.packageName, it) }

    fun isKeyboardSelected(context: Context): Boolean =
        isSpeechKitIme(context.packageName, selectedInputMethodId(context))

    fun isSetupComplete(
        ownPackage: String,
        enabledInputMethodIds: Iterable<String>,
        selectedInputMethodId: String?,
    ): Boolean = enabledInputMethodIds.any { isSpeechKitIme(ownPackage, it) } &&
        isSpeechKitIme(ownPackage, selectedInputMethodId)

    fun isSetupComplete(enabled: Boolean, selected: Boolean): Boolean = enabled && selected

    fun isSetupComplete(context: Context): Boolean = isSetupComplete(
        context.packageName,
        enabledInputMethodIds(context),
        selectedInputMethodId(context),
    )
}
