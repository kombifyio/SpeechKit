# Privacy Policy — kombify SpeechKit

**Effective date:** 2026-03-30
**Last updated:** 2026-12-09

kombify SpeechKit ("SpeechKit", "the App") is a speech-to-text framework with a desktop host application and an Android companion app. This privacy policy explains what data SpeechKit processes, where it is stored, and what choices you have.

## 1. Data We Process

### Audio Recordings

SpeechKit captures microphone audio when you activate recording via hotkey or button press. Audio is:

- processed in real time for voice activity detection (VAD) and transcription
- saved locally as WAV files while `save_audio` is enabled (the default)
- automatically deleted after the configured retention period (default: 7 days);
  the retention and the `max_audio_storage_mb` cap keep applying to recordings
  saved earlier after you turn `save_audio` off

Audio is **never** uploaded to kombify servers. When you use cloud STT or TTS providers, audio segments are sent directly to the provider you configured (see Section 3).

### Meeting Recordings

Meetings are the one case where SpeechKit records people other than you, so they
are handled more strictly than dictation:

- **Meeting audio is never saved**, whatever `save_audio` is set to. A meeting
  keeps what was said, not the sound of anyone saying it. This is enforced in
  the capture pipeline rather than by a setting, so it cannot be switched off.
- A meeting records two separate sources: your microphone and your computer's
  own audio output, which is what the other participants are heard through. It
  captures whatever is playing on your machine while a meeting runs.
- Meeting transcripts and notes are kept until you delete them. Set
  `store.meeting_retention_days` to discard finished meetings automatically
  after that many days; individual meetings can be pinned to keep them anyway.

Recording other people may require their knowledge or consent where you live.
SpeechKit does not judge that for you.

### Transcriptions

Transcribed text is stored locally in a SQLite database next to the application. Transcriptions include:

- the transcribed text
- language, provider name, model name
- duration and processing latency
- timestamp

Dictation and Assist transcripts and Voice Agent conversations are kept until
you delete them, one by one from the Library or all at once with the privacy
erasure. Set `store.transcript_retention_days` to discard them, with their
audio, automatically after that many days; pinned transcripts are kept.

### Clipboard and Selected Text

Dictation and Assist insert text by pasting it through the system clipboard by
default. When SpeechKit writes a transcript to the clipboard it asks the system
not to keep it: on Windows it is excluded from clipboard history (Win+V),
cloud clipboard sync and clipboard monitors; on macOS it is marked concealed,
transient and current-host-only (no Universal Clipboard). Clipboard managers
that ignore these flags can still record it. SpeechKit restores your previous
clipboard text after pasting, or clears the transcript if there was nothing to
restore, including when the paste fails.

Assist copies the text selected in the foreground app and sends it, with the
window title, to the Assist provider you configured. Set `[assist]
capture_selection = false` to stop that. SpeechKit never sends the copy
shortcut to terminals, remote-desktop clients or VM consoles.

### Wake-Word Clips

Wake-word clips are written locally only when you enable
`local_capture_enabled`. Uploading them to a SpeechKit Server is a separate
opt-in (`upload_enabled`). The uploader follows the network scope: it never
runs in `device_only`, reaches only private addresses in `local_network`,
requires HTTPS off the local network, follows no redirects, and by default
(`upload_only_labeled = true`) sends only clips you labelled. Local clips are
removed after `local_retention_days` (default 30) or beyond `local_max_files`
(default 500). The "STT phrase" wake-word backend listens through the on-device
Whisper model only; without a local speech model it does not start.

### Configuration and Credentials

- Application settings are stored in a local `config.toml` file
- Provider API keys (e.g., Hugging Face, OpenAI) are stored in the Windows Credential Manager (desktop) or SharedPreferences (Android)
- SpeechKit does not transmit your credentials to kombify or any third party other than the provider you configured

## 2. Data We Do Not Collect

The SpeechKit desktop host and public OSS Android app do not send the following
to kombify:

- usage analytics or telemetry
- crash reports
- device identifiers or fingerprints
- location data
- contact lists or personal files
- advertising identifiers

Android can keep a crash report in the app's local files. That local report is
not automatically uploaded. The public OSS Android app has no company Sentry SDK
configuration. Audio, text and AI requests leave the device only through a
connection you configure and a policy that permits it.

### Managed Firebase test-app diagnostics

The managed SpeechKit test app distributed through Firebase has a separate
technical crash-reporting setting, enabled by default for that distribution.
Its settings identify **kombify Sentry** as the recipient and let you turn
reporting off or on. This permission is separate from your selected AI provider.
The dedicated Sentry project removes IP addresses and automatically inferred
geographic fields before storing reports. The service necessarily receives the
network connection when reporting is enabled.
The public OSS app and ordinary local builds do not enable company reporting.

Reports go to kombify's `speechkit-android` project in Sentry's EU region. They
contain exception types and source-code frames, the app version and source
revision, Android API level, a bounded device-model label, and new diagnostic
event/trace identifiers. They exclude exception messages, keyboard input,
clipboard content, audio, transcripts, screenshots, view hierarchies, logs,
request contents, credentials and account or persistent device identifiers.
The network service receives the connection information necessary for HTTPS.

Device-only execution blocks reporting even while the saved diagnostic setting
is on. Turning reporting off, or switching to device-only, cancels active
requests and discards queued reports. There is no disk queue or later upload of
crashes captured while reporting was disallowed; offline delivery is best effort.
Repeated occurrences of the same failure are limited per hour. A failed setting
save is shown as an error rather than confirmation that the choice was saved.

The managed Android app sends these reports through its built-in reporter.
Reporting starts with the first version that includes it.

Apart from the managed test-app diagnostics described above, the desktop's
automatic network request is its update check: by default it contacts the release host every few hours to look for a
new version and sends no audio, text or identifiers beyond what any HTTPS
request exposes. Turn automatic checks off with `[telemetry] update_check =
false` (an explicit "check now" in Settings still works) or turn updates off
with `[update] enabled = false`. Administrators can enforce both with the
`Telemetry\UpdateCheck` and `Update\Enabled` Group Policy values. In the
`local_network` and `device_only` network scopes update checks run only with
`allow_setup_traffic = true` (see `docs/privacy/network-scope.md`).

### What leaves the device during setup

Besides the update check above, installing and setting up the desktop app can
make these requests. None carries audio, transcripts, notes or credentials; each
exposes only what any HTTPS download exposes (your IP address and the file asked
for).

| What | Where it goes | When | How to turn it off |
|------|---------------|------|--------------------|
| Update check | the release host, or your own mirror when `[update] manifest_url` / the `Update\ManifestURL` policy is set | every few hours while the app runs | `[telemetry] update_check = false`, `[update] enabled = false`, or the `Telemetry\UpdateCheck` and `Update\Enabled` Group Policy values |
| Local speech and language models (Whisper, Gemma GGUF files) | Hugging Face (`huggingface.co`: `ggerganov/whisper.cpp`, `ggml-org`, `bartowski`) | only when you choose a model that is not on the machine yet; every file is checked against a pinned SHA-256 before use | pick a model that is already installed; in the `local_network` and `device_only` network scopes model downloads stay blocked unless `allow_setup_traffic = true` (see `docs/privacy/network-scope.md`); `Providers\EnforceLocalOnly` caps the scope at `local_network`, so the same rule applies on managed machines. An administrator can turn these downloads off entirely with `[models] source = "bundled"` / the `Models\Source` policy (only files already on the machine are used), or point them at an internal mirror with an https URL (same pinned SHA-256; the public hosts are then not contacted) |
| Wake-word models | the kombify wake-word file host (`speechkit.kombify.io`); a few ship inside the installer and need no download | only when you pick a phrase or refresh the shared models | leave wake-word off, the network-scope rule above, or `Models\Source` (`bundled` or a mirror) |
| Ollama models (`gemma4:e4b`) | the Ollama registry, fetched by your own Ollama installation, not by SpeechKit | only when you ask SpeechKit to pull the model | do not use the Ollama provider; the `Providers\Allowed` policy lists which providers may run |
| Microsoft Edge WebView2 runtime | nothing: the installer carries the offline runtime and installs it locally | at install | not applicable |

The installers themselves do not call out. A machine without internet access can
install, run Dictation with a model copied onto it, and never contact any host;
see `docs/server/local-only-guarantee.md` and `docs/compliance/ENTERPRISE-DEPLOYMENT.md`
for the air-gap setup. A complete list of the components that ship with the app,
and the pinned sources of the downloadable models, is in `THIRD-PARTY-NOTICES.md`.

The public SpeechKit website is separate from the local apps. The default OSS
website build also has analytics disabled. The Kombify-hosted SaaS website may
capture privacy-safe PostHog product metrics only after explicit analytics
consent, using an anonymous marketing identifier and the EU proxy
`https://e.kombify.io`; it does not use Session Replay.

## 3. Third-Party Cloud Providers

When you enable cloud providers for speech-to-text (STT), text-to-speech (TTS), or AI assistance (LLM), audio or text data is transmitted to the respective provider. SpeechKit supports:

| Provider | Data Sent | Provider Privacy Policy |
|----------|-----------|------------------------|
| Hugging Face | Audio (STT), Text (LLM/TTS) | https://huggingface.co/privacy |
| OpenAI | Audio (STT), Text (LLM/TTS) | https://openai.com/privacy |
| Deepgram | Audio (STT/TTS), Audio (Voice Agent) | https://deepgram.com/privacy |
| AssemblyAI | Audio (STT), Audio (Voice Agent) | https://www.assemblyai.com/legal/privacy-policy |
| Groq | Audio (STT), Text (LLM) | https://groq.com/privacy-policy |
| Google Cloud / Gemini (opt-in BYOK, your own credentials) | Audio (STT/TTS), Audio (Voice Agent) | https://policies.google.com/privacy |
| xAI Grok (opt-in BYOK, your own credentials; nothing is sent to xAI until you enable it) | Audio (STT, Voice Agent), Text (TTS, LLM) | https://x.ai/legal/privacy-policy |

You choose which providers to enable. When all cloud providers are disabled, SpeechKit operates entirely offline using local models.

On managed Windows machines the Group Policy `Providers\EnforceLocalOnly`
caps the network scope at `local_network` and pins speech-to-text to the
on-device model for the life of the process; users cannot change it in Settings.

**Voice Agent mode** streams audio in real time to the configured provider (e.g., OpenAI Realtime, Deepgram, or opt-in Google Gemini Live or xAI Grok Voice) via WebSocket. This audio stream is processed by the provider according to their privacy policy.

### Model training by providers

Whether a provider may use the audio or text it receives to train or improve
its own models is decided by that provider's terms and by the settings of the
account the request runs under. With your own provider credentials, your
account and its settings apply. In kombify-hosted SpeechKit, requests run
under kombify's provider accounts. SpeechKit can send a training opt-out only
where a provider accepts one on the request:

- **AssemblyAI.** Its Terms of Service (version of 8 December 2026, sections
  4.3(b)(iii) and 4.6) allow it to use submitted audio and transcripts, and
  de-identified data derived from them, to train its models unless the
  account has opted out of its Model Improvement Program. The opt-out is an
  account setting that no request can carry, and it covers only requests
  made after it is set. AssemblyAI's documentation says it does not train
  on data sent to its EU servers; SpeechKit sends requests there only when the
  request carries a verified EU data profile. AssemblyAI records every Voice
  Agent session (audio, timeline and metadata), and its documentation does
  not say whether the opt-out covers these recordings.
- **Deepgram.** Every Deepgram request that carries customer audio or text —
  speech-to-text (batch, streaming and Flux, including the wake-word check),
  text-to-speech, Voice Agent sessions and text summarization — carries
  Deepgram's training opt-out, `mip_opt_out=true`, as a query parameter (for
  the Voice Agent API, as a field of its Settings message). The opt-out keeps
  the request out of Deepgram's Model Improvement Partnership Program and
  limits retention to the time needed to answer the request. It is always on
  for Deepgram and is not controlled by the `no_store` provider option.
  Requests that carry no customer content (account and model listings, token
  minting, health checks) do not carry it. Opt-out requests are billed at
  list price, without the programme discount.

## 4. Local Storage

All application data is stored locally:

| Data | Location (Windows) | Location (Android) |
|------|--------------------|--------------------|
| Configuration | `config.toml` next to SpeechKit.exe | SharedPreferences |
| Transcriptions | `%LOCALAPPDATA%/SpeechKit/feedback.db` | Room database (app-internal) |
| Audio files (dictation only) | `%LOCALAPPDATA%/SpeechKit/audio/` | App-internal storage |
| Meeting transcripts and notes | `%LOCALAPPDATA%/SpeechKit/feedback.db` | — |
| Credentials | Windows Credential Manager | SharedPreferences |
| Logs (off by default; `[logging] level`) | Application log directory | Logcat |

User content (database, recordings, snapshots, wake-word clips) lives in Local AppData, never in the roaming profile, so roaming profiles, FSLogix and UE-V do not copy it to a file server. Releases before this change kept it in `%APPDATA%/SpeechKit`; on start SpeechKit moves it to `%LOCALAPPDATA%/SpeechKit` once, when no other instance holds the database, and leaves a `data-moved.txt` note in the old folder. `[store] data_root` pins another local folder (network paths are refused). At start the client also reports whether the volume under that folder is BitLocker protected (`bitlocker` in `GET /features`: `protected`, `unprotected` or `unknown`); it only reports, it does not enforce.

You can delete all local data by uninstalling SpeechKit or manually removing these directories.
The privacy erasure (`POST /api/v1/privacy/delete`, see
`docs/compliance/dsgvo-subject-rights.md`) removes the database content, audio,
meeting screenshots, local wake-word training clips, the app log, the WebView
profile and the vocabulary dictionary in `config.toml`, and compacts the
database so deleted text does not linger in free pages. Clips already uploaded
to a wake-word service stay with that destination; erasure cannot reach them,
and the response names them as `uploaded_wakeword_clips`. The audit log, a
metadata-only compliance record, is kept until its own retention expires.
Files the user exported stay where the user saved them. The active app log
rotates after a day, and rotated app logs are deleted after 14 days.

## 5. Android Permissions

The Android app requests the following permissions:

- **RECORD_AUDIO**: Required for speech recognition
- **INTERNET**: Required for cloud provider communication (when enabled)
- **FOREGROUND_SERVICE_MICROPHONE**: Required for background recording during keyboard use

No permissions are used for purposes other than stated above.

## 6. Children

SpeechKit is not directed at children under 16. We do not knowingly collect data from children.

## 7. Changes to This Policy

We may update this policy when SpeechKit adds new features. Changes will be noted in the CHANGELOG and this document will be updated with a new "Last updated" date.

## 8. Contact

For privacy-related questions, open an issue at the SpeechKit repository or contact the kombify team at the address listed in the repository's SECURITY.md file.
