# SpeechKit Hybrid

SpeechKit Hybrid is the Android entry of SpeechKit to #BuildHybridAI 2026. It is a voice keyboard for every Android app
that lets you choose, per tap, whether Gemini runs on your phone or in the cloud, powered by Firebase AI Logic hybrid
inference. The project page is [SpeechKit Hybrid on Devpost](https://devpost.com/software/speechkit-hybrid).

## Why

Most of what people write on a phone goes into someone else's app: a chat, a ticket, an email, a note. Voice and AI
help most exactly there: dictate a thought, then shorten it, fix it or make it polite before sending. Most AI
keyboards make one hidden decision for the user: everything goes to the cloud.

A message to a doctor and a shopping list do not deserve the same data path. A train tunnel should not cost the
recording. A feature called private should never fall back to a server because a model was missing. Firebase AI
Logic's hybrid inference makes the better design possible with one SDK, and SpeechKit puts the choice on the key.

## What it does

- **Write by voice in any app.** The keyboard's shortcut strip offers dictation, Voice Agent, summarize, rewrite and
  correct. Text actions show a preview before insertion and check that the original text field is still active.
- **Four execution policies.** Cloud First, Local First, Local Only and Cloud Only map one-to-one to Firebase AI
  Logic's `PREFER_IN_CLOUD`, `PREFER_ON_DEVICE`, `ONLY_ON_DEVICE` and `ONLY_IN_CLOUD`.
- **Tap or hold per action.** A tap uses the saved policy. Holding the key for 650 ms arms the opposite destination
  for that action only, with a progress ring, a lock or cloud symbol and haptic feedback. The saved preference does
  not change.
- **Every result says where it ran.** SpeechKit reads the SDK-reported inference source and model for each result.
- **Local Only stays local.** A missing or downloading on-device model returns an availability result, never a
  cloud request.
- **Local speech that survives a bad connection.** One bounded recording can be handed to compatible on-device
  recognizers (installed Phonon or Parakeet models, Google ML Kit speech) before a transcript is committed.
- **Three setup choices.** Fully local, own API keys or endpoints, or a kombify account, with dynamic provider and
  model selection.
- **Safe agents.** Local note tools store a note and its receipt atomically. An interrupted remote action keeps its
  unknown state and is never replayed silently.

## How Firebase AI Logic is used

The `hybrid` module creates one `GenerativeModel` per inference mode through the official Firebase AI Logic Android
SDK, with an `OnDeviceConfig` for the Gemini Nano preview category and a cloud Gemini model. Each request maps the
policy to an `InferenceMode`, calls `generateContent` and reads `response.inferenceSource`. Strict modes are checked
against the reported source, so an `ONLY_ON_DEVICE` request answered by the cloud is rejected. The on-device
extension provides `checkStatus()`, explicit `download()` with progress and `getModelName()` for the readiness UI.

Firebase App Check protects the cloud path: Play Integrity in release builds and a registered debug provider in
development and judging builds. Device and cloud use separate named Firebase apps with automatic data collection
disabled. Cloud voice uses the Firebase Live API and cloud audio transcription. On-device voice uses separate local
recognition adapters behind one `LocalSpeechAdapter` contract.

| Code | Purpose |
| --- | --- |
| [`HybridAi.kt`](../../android/hybrid/src/main/kotlin/io/kombify/speechkit/hybrid/HybridAi.kt) | Inference modes, inference source, on-device status, download and model name |
| [`FirebaseAiServices.kt`](../../android/net/src/main/kotlin/io/kombify/speechkit/net/FirebaseAiServices.kt) | Firebase app setup and App Check |
| [`FirebaseVoiceAgentDriver.kt`](../../android/net/src/main/kotlin/io/kombify/speechkit/net/FirebaseVoiceAgentDriver.kt) | Firebase Live voice agent |
| [`FirebaseAudioTranscriber.kt`](../../android/net/src/main/kotlin/io/kombify/speechkit/net/FirebaseAudioTranscriber.kt) | Cloud audio transcription |

The Android code is split into reusable modules: `domain` (connection profiles, execution policy), `core` (local
speech contract, bounded audio), `net` (controllers, routing, Firebase and remote adapters), `hybrid` (Firebase
on-device text, ML Kit speech and agent, local tools) and the app, keyboard and assistant hosts. The
[feature reference](hybrid-features.md) and the [build guide](build-hybrid-ai-2026.md) describe them in detail.

## Existing project and hackathon work

SpeechKit existed before the hackathon as an open-source speech framework. Its HeliBoard-based Android keyboard,
dictation controllers, downloadable local recognizers, remote voice protocol, Room storage and the Opal voice visual
are the foundation.

The hybrid work started on November 24, 2026: the Firebase AI Logic integration (four inference modes, on-device
status, download and model name, App Check), the Firebase Live and cloud audio adapters, connection setup with three
choices and dynamic provider and model selection, tap-and-hold destination gestures, keyboard text actions with
preview, compact Opal in the shortcut strip, the shared local speech adapter contract with ML Kit, local note tools
with receipts, and remote-action reconciliation.

## Judge build and testing

The judge build is published as
[`SpeechKit-Hybrid-judge.apk`](https://github.com/kombifyio/SpeechKit/releases/tag/buildhybridai-2026-judge). It is
free and stays available through the judging period.

1. Sideload the APK on an Android 14 or newer phone. Android 16 on a Pixel 9 or Pixel 10 class device is recommended
   for on-device Gemini Nano.
2. Open SpeechKit, complete setup with **Local use** or **Own keys**, and open the **Hybrid AI** screen.
3. The **On-device AI (Gemini Nano)** card shows the readiness reported by Firebase AI Logic. Tap **Check model**. If
   it reports "Available to download", tap **Download model**. Nothing is downloaded silently.
4. Under **Processing location**, choose **Device only** or **Prefer device**. For the cloud path, enable **Allow
   network destinations** and **Use configured Firebase cloud project**. Enter a short note and run **Summarize** or
   **Rewrite**. The result is labelled **On device** or **Firebase cloud**.
5. Choose **Device only** with the model unavailable or in airplane mode. The app reports that no allowed model is
   available; it does not send a cloud request.
6. Enable the SpeechKit keyboard in Android settings, open any text field and use the shortcut strip. A tap uses the
   saved policy; a 650 ms hold uses the other destination once.

Cloud requests are protected by Firebase App Check. The judging build uses the App Check debug provider, which writes
a local debug token to logcat on first launch. Send it through the Devpost project page to have it registered;
on-device features work without it. The build and this repository contain no production keys or secrets.

On-device Gemini Nano availability depends on the device's AICore model provisioning and preview enrollment. On
several physical test devices the SDK reported the model as unavailable; the app shows that state instead of falling
back.

## License

The SpeechKit framework is [Apache-2.0](../../LICENSE). The reference Android app links GPL-3.0 HeliBoard; see the
[Android GPL notice](../../android/GPL-NOTICE.md).
