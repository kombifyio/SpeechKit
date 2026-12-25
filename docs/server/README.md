# SpeechKit Server

The SpeechKit Server is the network deployment form of the SpeechKit Framework.
It exposes Dictation, Assist, and Voice Agent over HTTP/WebSocket while using
the same mode contracts as the Windows app and embeddable Go API.

SpeechKit ships as framework modules, not as a hosted service:

| Module | Use it when | Surface |
|---|---|---|
| Local-first Go backend | You embed SpeechKit into a Go product or internal tool | Go API, mode contracts, provider catalog |
| Self-host Server | You expose SpeechKit to your own remote clients | Linux HTTP/WebSocket service |
| Agent tools | You want coding agents to inspect, validate, scaffold, or operate SpeechKit | MCP server and CLI |
| Windows Client | You want the desktop app, local tests, or a server-connected workstation | Public installer and portable release assets |

## Deployment contract

There is one published server image:

| Image | Modes exposed | Build stage | Public contract |
|---|---|---|---|
| `ghcr.io/kombifyio/speechkit-server` | Dictation REST + Assist REST + Voice Agent WS | `--target speechkit-server-selfhosted` | Central Framework server under one URL |

The server is intentionally a thin adapter around the reusable Framework
kernel. The Windows Client remains a UI/client; the Go packages remain the
reusable implementation surface; the server only exposes that surface over
HTTP and WebSocket.

The server:

- Is Linux-only (`//go:build linux`).
- Builds from `deploy/docker/Dockerfile.server`.
- Reads `/etc/speechkit/config.toml` (copy `deploy/config/server.example.toml`).
- Takes secrets from environment variables whose names are referenced from config.
- Exposes the same auth, health, readiness, and API conventions for all modes.
- Exposes Words/Replacements, Native Templates, Customization Packs, and active template selection so products can combine global defaults with scoped org/user/session rules.
- Hands homelab clients a `speechkit.pairing.v1` payload and QR from `/setup`; LAN DNS-SD never carries the token.

## Quick start

```bash
curl -fsSL https://speechkit.cc/install-server.sh | sudo sh
```

You need Linux on a 64-bit Intel or AMD processor and Docker with the Compose
plugin. No account and no provider key: the speech model is inside the image.
When the script is done it prints the address of the setup page and, for a
server in another place, the ssh command that brings it to your browser. The
options are in [Installer](#installer).

Your first sentence without a browser, from a WAV file:

```bash
TOKEN=$(sudo sed -n 's/^SPEECHKIT_SERVER_TOKEN=//p' /opt/speechkit/.env)
curl -fsS -H "Authorization: Bearer $TOKEN" \
  -F audio=@sentence.wav http://localhost:8080/v1/dictation/transcribe
```

With your own Compose project, or an image you build yourself:

```bash
export SPEECHKIT_SERVER_TOKEN="$(openssl rand -hex 32)"
docker compose -f deploy/docker/docker-compose.oss.yml up -d

# speechkit-server-selfhosted carries the speech model; the target
# speechkit-server is the same server without one.
docker build -f deploy/docker/Dockerfile.server \
  --target speechkit-server-selfhosted -t speechkit-server:dev .

curl -fsS http://localhost:8080/readyz
curl -fsS -H "Authorization: Bearer $SPEECHKIT_SERVER_TOKEN" \
  http://localhost:8080/v1/deployment/status | jq '.auth, .providers'
```

When the registry refuses the image, Compose builds the newest public source;
`SOURCE_SHA` names another commit. `IMAGE_TAG` names another image than `latest`. The port is on `127.0.0.1`
unless you set `SPEECHKIT_BIND_ADDR`; `SPEECHKIT_SERVER_PORT` changes the port.
`SPEECHKIT_CONFIG_FILE=./config/config.toml` runs your own configuration file.

### Your own provider keys

Add a key to `/opt/speechkit/.env` and run `docker compose up -d` there. One key
switches the server from the built-in speech model to the providers you
configure:

```bash
HF_TOKEN=...            # Hugging Face STT
OPENAI_API_KEY=...      # OpenAI STT/LLM/TTS
DEEPGRAM_API_KEY=...    # Deepgram STT + diarization
ASSEMBLYAI_API_KEY=...  # AssemblyAI STT + diarization/identification
# AssemblyAI streaming diarization defaults to wss://streaming.assemblyai.com/v3/ws.
# Override providers.assemblyai.streaming_base_url for regional or self-hosted data zones.
# Opt-in BYOK only (never a default; also enable [providers.google]):
# GOOGLE_AI_API_KEY=...              # Gemini Live Voice Agent
# SPEECHKIT_GOOGLE_STT_API_KEY=...   # Google STT batch/REST for Dictation
# GOOGLE_APPLICATION_CREDENTIALS=/run/secrets/google-stt-service-account.json  # Google STT v2 streaming transcription
# or set SPEECHKIT_GOOGLE_STT_CREDENTIALS_JSON through your secret manager
# or opt into ADC discovery (the attached runtime account on Cloud Run):
# SPEECHKIT_GOOGLE_STT_CREDENTIALS=ambient
```

A fresh browser-facing local server can use SQLite only; use the agent/browser
reference files at `docs/agent/install-server/docker-compose.example.yml` and
`docs/agent/install-server/config.browser.example.toml` when an agent should
generate a complete install plan.

Secrets can be injected by any operator-managed secret system. The Framework
has no opinion on the secret manager, only on where values are read
(`os.Getenv(<name from config>)`). The example values above are local
development placeholders only; production Compose runs must provide real
secrets explicitly.

For the common web integration profile — Dictation through Hugging Face,
Assist through a configured local or OpenAI-compatible LLM, Voice Agent through
OpenAI Realtime, and TTS disabled — set `HF_TOKEN`, `OPENAI_API_KEY`, and
`[tts].enabled = false`. Provider selection is explicit.

Google is an **opt-in BYOK** provider: Google Cloud STT
(`stt.google.latest-long`, `stt.google.latest-long-diarization`), Google Cloud
TTS (`tts.google.studio-o-de`), and Gemini Live
(`realtime.google.gemini-native-audio`,
`realtime.google.gemini-live-translate`; `[voice_agent].provider = "gemini"`)
run only when the operator enables `[providers.google]` with their own
credentials. SpeechKit never selects Google by default. `GOOGLE_AI_API_KEY` is
for Gemini Live and does not make Google STT a required provider. Google STT
uses the dedicated `SPEECHKIT_GOOGLE_STT_API_KEY` for batch/REST; Google STT v2
streaming transcription and Chirp 3 batch recognition require service-account/ADC
auth via `GOOGLE_APPLICATION_CREDENTIALS`,
`SPEECHKIT_GOOGLE_STT_CREDENTIALS_JSON`, or the explicit process setting
`SPEECHKIT_GOOGLE_STT_CREDENTIALS=ambient`. Google v2 streaming does not diarize.

Ambient mode enables Google's Application Default Credentials discovery. On
Cloud Run, remove the inline JSON and credential-file settings to use the
attached runtime service account through the metadata server. Grant that account
`roles/speech.client` on the Speech-to-Text project. Inline JSON still takes
precedence over file credentials, and ADC discovery follows Google's normal
order (including local ADC files before metadata). Invalid explicit credentials
fail instead of falling back to the runtime account. Unset, empty, or unknown
mode values do not enable ambient discovery; a project ID or API key alone does
not enable it. Credential readiness reports configuration, not successful IAM
authorization. Verify transcription after deploying the runtime account change.

`/readyz` reports mode readiness for load balancers and ignores non-blocking
optional provider probes. `/readyz/strict` keeps the diagnostic all-components
view and may return 503 when an optional provider such as `stt.google` fails.

## Headless deployment contract

Headless installs are configured by `config.toml` plus environment variables.
At process startup, SpeechKit reads TOML and any persisted
`server-settings.json`, then applies deployment env overrides last. This gives
Compose, Kubernetes, Render, Coolify, and other deployers the final say for
runtime credentials without storing secret values in JSON.

| Env var | Effect |
|---|---|
| `SPEECHKIT_GOOGLE_STT_CREDENTIALS` | Set exactly `ambient` to opt into ADC discovery for Google STT v2, including Cloud Run runtime credentials. Read from the process environment; disabled by default. Explicit JSON/file credentials keep precedence. |
| `SPEECHKIT_GOOGLE_STT_CREDENTIALS_JSON` | Inline Google credential JSON for STT v2; takes precedence over ADC. Keep the value in your secret manager. |
| `GOOGLE_APPLICATION_CREDENTIALS` | Path to a Google credential file for STT v2 ADC. Remove this and inline JSON when switching to the Cloud Run runtime account. |
| `SPEECHKIT_SERVER_ANONYMOUS_AI_ORIGIN` | Gateway origin for bounded public guide reasoning; overrides `[server].anonymous_ai_origin`. Required for public conversations, with no default. Accepts HTTPS or explicit loopback HTTP for isolated development; paths, queries and fragments are rejected. SpeechKit appends `/v1/ai/anonymous/responses`. |
| `SPEECHKIT_SERVER_TOKEN` | Canonical bearer token value for server auth. When set, it overrides a stale persisted `bearer_token_env` that points somewhere else. |
| `SPEECHKIT_SERVER_BEARER_TOKEN_ENV` | Optional custom env var name for the bearer token, for example `DEPLOYMENT_SERVER_TOKEN`. |
| `SPEECHKIT_SERVER_AUTH_MODE` | Optional startup override: `none`, `bearer`, `edge_hmac`, or `bearer_or_edge`. |
| `SPEECHKIT_SERVER_EDGE_AUTH_SECRET_ENV` | Optional custom env var name for the edge-HMAC shared secret. |
| `SPEECHKIT_SERVER_BEARER_ROLE` | Optional role for bearer-token callers, for example `admin` in a single-operator deployment. |
| `SPEECHKIT_SERVER_OIDC_JWKS_URL`, `SPEECHKIT_SERVER_OIDC_ISSUER`, `SPEECHKIT_SERVER_OIDC_AUDIENCE`, `SPEECHKIT_SERVER_OIDC_ALLOWED_TENANTS`, `SPEECHKIT_SERVER_OIDC_ORG_CLAIM` | `[server.oidc]` from the environment for `auth_mode = "oidc"` / `"bearer_or_oidc"`. The issuer may be a `{tenantid}` template (Microsoft Entra), in which case `ALLOWED_TENANTS` (comma-separated tenant ids, or `*`) is required. |
| `SPEECHKIT_PUBLIC_URL` | Canonical public HTTP base used to generate browser-reachable Voice Agent `ws_url` values. |

Authenticated public modes fail startup if the required env credential values
are empty. `auth_mode = "none"` remains limited to local loopback/dev use.

Deployers can confirm what the running process loaded through:

```bash
curl -fsS \
  -H "Authorization: Bearer $SPEECHKIT_SERVER_TOKEN" \
  http://localhost:8080/v1/deployment/status
```

This endpoint is auth-protected and redacted. It accepts the service bearer
credential, local admin auth, or an edge-HMAC identity with role `admin`; normal
edge user identities are rejected. It returns env var names and booleans such
as `auth.bearer_token_set` and `providers.google.api_key.configured`, but never
token or provider key values. The compatibility path
`/api/v1/deployment/status` returns the same payload.

## Installer

`scripts/install-server.sh` is the script behind the quick start. It needs
nothing else from this repository. It pulls
`ghcr.io/kombifyio/speechkit-server:latest`; when the registry refuses the
image it builds the newest public source on your machine. It writes
`docker-compose.yml` and `.env` to `/opt/speechkit`, keeps data and models in
Docker volumes, and waits until the server is ready.

| Option | What it does |
|---|---|
| `--assistant` | Adds a local language model (llama.cpp, Gemma 4 E2B) and speech output (Kokoro) for Assist and Voice Agent. |
| `--dir PATH` | Installs into another folder. |
| `--port PORT` | Uses another port. |
| `--public-url URL` | The address of your HTTPS reverse proxy. Closes the setup page. |
| `--public-bind` | Listens on all interfaces. Closes the setup page. |
| `--image IMAGE` | Uses this image. |
| `--no-up` | Writes the files and starts nothing. |

Run it again to update: the data, the configuration file, the port and every
value in `.env` stay; only an option you pass now changes its value. An older
installation keeps its folders. Your
own Compose changes belong into `docker-compose.override.yml`. On a processor
without AVX2 it adds a whisper.cpp container, because the built-in speech model
needs AVX2.

Automation path: for a fresh local server that an agent should call
immediately, set `SPEECHKIT_SERVER_TOKEN` in the environment before first
start. Otherwise finish the first-run setup through `/v1/server/settings`
before creating Dictation, Assist, or Voice Agent sessions.

## API contract

The complete v1 HTTP and WebSocket surface is documented in
[`docs/server/openapi.v1.yaml`](./openapi.v1.yaml) (OpenAPI 3.1).
Render it with any OpenAPI viewer or generate a typed client with
`openapi-generator`. The canonical browser-facing API prefix is `/api/v1`; the
original `/v1` paths remain available for compatibility.

This is the **server** spec. The similarly named
[`docs/api/openapi.v1.yaml`](../api/openapi.v1.yaml) ("SpeechKit Local Control
API") describes the separate desktop-host control plane; see
[`docs/api/README.md`](../api/README.md). The TypeScript client types in
`clients/typescript/packages/client/src/generated/openapi.ts` are generated from
this file (`pnpm run gen:types` in that package; CI fails on drift).

OpenAI-audio clients such as Open WebUI can use `POST /v1/audio/transcriptions`
and `POST /v1/audio/speech` directly. See
[`local-only-stack.md`](./local-only-stack.md) for these routes and for the
keyless whisper.cpp, Kokoro and Ollama container set.

Customization is built around first-class `/words`, `/replacements`,
`/lexicons`, `/rulesets`, `/customization/templates`, and Customization Pack
contracts. The template catalog routes let a server act as a live development
catalog for the same curated packs that can later be vendored into the
framework. Dictionary-shaped responses are migration projections for old local
data and should not be used for new integrations. See
[`../words-and-replacements-standard.md`](../words-and-replacements-standard.md).

Customization catalog endpoints:

- `GET /v1/customization/templates`
- `GET /v1/customization/templates/{templateId}/pack`

## Modes

| Mode | Transport | Entry path | Status |
|---|---|---|---|
| Dictation | HTTP POST | `/api/v1/dictation/transcribe` | ships |
| Dictation streaming | HTTP + WS | `/api/v1/dictation/stream/sessions` + `/ws` | ships; needs a streaming-capable STT provider (e.g. Deepgram), see `asyncapi.dictation-stream.v1.yaml` |
| Assist | HTTP POST | `/api/v1/assist/process` | ships |
| Voice Agent | HTTP + WS | `/api/v1/voiceagent/sessions` + `/ws` | ships |
| Voice Agent LiveKit token | HTTP GET | `/api/v1/voiceagent/sessions/{id}/livekit-token` | optional when `[server.livekit]` is enabled |
| Voice Agent budget renewal | HTTP POST | `/api/v1/voiceagent/sessions/{id}/renew` | hosted (`require_voice_budget`) only |
| Personas API | HTTP CRUD | `/api/v1/personas`, `/api/v1/roles`, `/api/v1/sequences` | ships |
| Health | HTTP GET | `/healthz`, `/readyz` | ships |
| Deployment status | HTTP GET/HEAD | `/api/v1/deployment/status` | auth-protected, redacted |
| Test UI | HTTP GET | `/` | browser smoke-test surface |

The mode set is decided at startup from `[server].modes` in `config.toml` or
the `--modes=` CLI flag. Empty means all three modes. Voice Agent remains a
mode of this server, not a separate image or deployment tier.

Use `voiceagent` as the canonical URL/query/config spelling for server mode
filters and one-shot evidence. The catalog keeps accepting compatibility
aliases such as `voice_agent`, but docs, tests, and functional results use
`voiceagent`.

Voice Agent session capacity is configured under `[voice_agent.limits]`:

```toml
[voice_agent.limits]
max_global_sessions = 100
max_per_identity_sessions = 3
max_prepared_per_identity_sessions = 4
```

The older `[server].max_voiceagent_sessions` and
`[server].max_sessions_per_user` keys remain supported. When a new
`[voice_agent.limits]` value is set to a positive number, it takes precedence
over the legacy server key. `GET /v1/voiceagent/sessions` returns a `metrics`
object with current total, active, pending, per-identity, and configured limit
values so operators can compare live usage with capacity.

For Voice Agent, `max_per_identity_sessions` limits concurrently running
conversations, atomically claimed before provider connection. Prepared tickets
and pre-dialed WebSockets waiting for `start` use a separate
`max_prepared_per_identity_sessions` allowance (default 4 when unset or
nonpositive). The fifth preparation returns HTTP 409
`per_user_limit_exceeded`; a start exceeding the active cap sends that code
on the WebSocket and closes the session without connecting a provider.
Pending metrics include attached standby sockets; active metrics count
conversations admitted to provider connection. The global cap still counts
all preparations and conversations. Ticket/standby expiry, authorization,
Voice-minute reservations and usage settlement remain in force.
Deleting a running conversation requests shutdown; its capacity remains held
until the provider has closed and session teardown completes.

With an isolated shared test account against a running server, run
`sk-e2e --server <url> --scenarios voiceagent --voiceagent-prepared-limit 4`
with its access token in `SPEECHKIT_SERVER_TOKEN`. The journey holds four
preparations (two sockets pre-dialed), rejects the fifth and deletes all
created sessions. It sends no audio or provider-start frame.

Budget capacity from the heaviest enabled Voice Agent provider, not only the
SpeechKit manager record. Native realtime cloud sessions are mostly network
and audio-buffer state in this process; cascaded/self-hosted sessions also hold
STT, agent LLM, and optional TTS pipeline state. Keep
`max_global_sessions` below the number of simultaneous provider sessions your
deployment can sustain with headroom for `/readyz` and admin traffic.

## Provider support

| Mode | Self-hosted/local | OpenAI | Deepgram / AssemblyAI | Groq | Google (opt-in BYOK) |
|---|---|---|---|---|---|
| Dictation | `whisper.cpp` sidecar or local desktop STT | Whisper API | Native STT APIs | Whisper-compatible Groq STT | Google Cloud STT when selected |
| Assist | local LLM sidecar / Ollama-style endpoint | Chat Completions / Responses models | AssemblyAI LLM Gateway | Groq chat models | — |
| Voice Agent | cascaded self-hosted provider for server smoke/dev; no fully local native realtime audio provider in v1 | OpenAI Realtime when `[voice_agent].provider = "openai"` | Deepgram or AssemblyAI native Voice Agent | not a native realtime Voice Agent provider | Gemini Live when `[voice_agent].provider = "gemini"`; xAI Grok Voice (opt-in BYOK, `[providers.xai]`, `XAI_API_KEY`) when `[voice_agent].provider = "xai"` |

Missing-key behavior is explicit: HTTP session creation for Voice Agent still
returns a session and ticket while the provider is degraded, so clients can
surface a precise provider error on WebSocket start. `/readyz` reports the
selected provider as degraded, and the WebSocket emits a
`provider_connect_failed` style error when the required key, such as
`OPENAI_API_KEY`, `DEEPGRAM_API_KEY`, `ASSEMBLYAI_API_KEY`, or (opt-in)
`GOOGLE_AI_API_KEY` for Gemini Live or `XAI_API_KEY` for Grok Voice, is absent.

### In-session provider failover (D-2026-12-09-02)

A person who speaks is never refused, so a native session (Gemini Live, OpenAI
Realtime, GPT-Live, Grok Voice, AssemblyAI) that fails at connect, stays silent
for six seconds there, or fails mid-turn on receive (a rejected voice id, a
`1007` close, a dropped socket) does not end: the session continues on Deepgram
in the same session. A Deepgram session continues on OpenAI Realtime, unless it
runs on the person's own model or endpoint.
The server keeps the socket and the caller's audio, replays the turn in flight
to Deepgram (skipping a turn the failed provider already answered), and answers
over Deepgram. The client stays connected and receives a plain `state` frame
naming the provider and media transport that now serve it rather than an error;
only a failure of the failover provider too ends the session as before.

Deepgram receives a config it speaks: this deployment's own Deepgram key and,
for a voice id from another provider (Gemini's `Kore`), the voice of the session
locale from Deepgram's own catalogue. A LiveKit media session whose successor
cannot carry that transport ends its LiveKit media and continues over the
WebSocket audio path, so no audio is written into the failed provider's leg.

## Voice Agent workflows

Voice Agent behavior is authored through the shared behavior catalog:

- `personas` define stable identities, voices, locales, default roles, and
  optional `default_sequence` values.
- `roles` define durable behavior prompts, thinking, VAD, and tool policy.
- `sequences` define ordered workflow steps with instructions, exit criteria,
  optional required tools, and `max_turns`.

The built-in desktop personas (`brainstorming_companion`, `humor_companion`,
`support_companion`) are seeded into the same catalog as personas, roles, and
default sequences. Local installs use `[voice_agent].agent_profile_id` plus the
optional `[voice_agent].agent_sequence_id`; server clients use `persona_id` and
`sequence_id` in the WebSocket `start` frame. If no explicit sequence is sent,
the selected persona's `default_sequence` is used.

At WebSocket startup, the first client text frame must be `start`. It may carry
`persona_id`, `role_id`, `sequence_id`, and `media_transport`. The
`media_transport` default is `websocket`, preserving the original binary PCM
audio frames. `media_transport: "livekit"` keeps the WebSocket as the control
channel and moves microphone/model audio through LiveKit tracks. In v1 that
LiveKit audio path is limited to native realtime PCM providers, Gemini and
OpenAI; cascaded providers stay on WebSocket audio until explicit transcoding
is added. When a sequence is active, the server resolves step 0, connects the
provider with the composed prompt, and emits `sequence_step` with
`status="entered"`.

| `media_transport` | Control frames | Client audio | Model audio | Provider support |
|---|---|---|---|---|
| `websocket` (default) | JSON over SpeechKit WS | binary PCM frames on SpeechKit WS | binary PCM frames on SpeechKit WS | Gemini, Deepgram, AssemblyAI, OpenAI, cascaded providers |
| `livekit` | JSON over SpeechKit WS | LiveKit track | LiveKit track | LiveKit-enabled native realtime providers |

Clients can advance the workflow by sending:

```json
{"type":"advance_step","reason":"host"}
```

The server emits `sequence_step` frames for `completed`, `entered`, and
`sequence_completed`. If a step defines `max_turns`, the server advances after
that many completed user turns. Provider tool calls are emitted as `tool_call`;
clients answer with `tool_response`. Provider implementations can update live
instructions natively; otherwise the adapter injects a host-instruction update
as text.

## LiveKit media tokens

SpeechKit can mint LiveKit join tokens and optionally use LiveKit as the Voice
Agent media transport. Configure `[server.livekit]` with `url`, `api_key_env`,
`api_secret_env`, `token_ttl_sec`, and `room_prefix`. When enabled,
`POST /v1/voiceagent/sessions` includes a `livekit` object with `url`, `room`,
`token`, `token_expires_at`, and `participant_identity`. Clients connect media
directly to the configured LiveKit target using that token while keeping
SpeechKit as the authenticated policy boundary.

The WebSocket remains required for all Voice Agent sessions. Send
`{"type":"start","media_transport":"livekit"}` after the upgrade to opt into
LiveKit media. If omitted, audio continues over WebSocket binary frames.
Under LiveKit media, WebSocket binary audio is rejected for the session.

`GET /v1/voiceagent/sessions/{id}/livekit-token` refreshes the token for the
session owner or an admin. The endpoint never returns LiveKit API secrets.

Hosted sessions end when their Voice budget reservation expires. The session
creation response reports this deadline as `budget_expires_at`, separate from
`expires_at`, which is the WebSocket ticket deadline. A hosted reservation may
last up to four hours, limited by the available Voice minutes and the current
billing period. The server can enforce a separate maximum session duration;
renewal does not extend it. Registered-agent and direct-endpoint sessions also
have a delegated authorization deadline. A direct-endpoint session cannot extend
it. A registered-agent session extends it when the edge re-issues its
delegation with the renewal (see below).

Before the current budget deadline, a client can send
`POST /v1/voiceagent/sessions/{id}/renew` with a current access token. The edge
reserves new minutes for that token's subject; the server adopts a later grant
only for a live session of the same owner, settles the previous reservation and
moves the deadline. A grant the server rejects does not extend the session.
If the response is lost, the client cannot tell whether the grant was adopted;
it must not assume a new deadline or automatically replay the request.

For a registered-agent session the renewal also carries the re-issued
delegation: a new capability lease, delegated credential and credential expiry,
signed by the edge for the agent target, agent endpoint and chat (AI session)
the session was created for (`X-Edge-Voice-Agent-*`, with the chat in its own
proof `X-Edge-Voice-Agent-Chat` / `X-Edge-Voice-Agent-Chat-Hmac`, plus the
consent headers). A session minted without a signed chat keeps its mint
delegation: a renewal then extends its budget and platform-mode binding only. The edge takes that
identity from its own record of the live session, never from the renewing
client. The server swaps the delegation, as one unit and together with the
budget and the platform-mode binding, only when it names the same target,
endpoint and chat, carries an owned-instance handle exactly when the session
has one, and ends strictly later than the current delegation; every later turn
presents the new credential and lease, and the session deadline follows it. A
renewal without a valid re-issued delegation is refused with
`409 voice_budget_not_renewable`; the session keeps its current delegation and
ends at its current deadline. Renewals of one session run one at a time, and a
session whose deadline has passed is never renewed. If the budget was adopted
but the swap still failed (the deadline passed meanwhile), the answer is
`503 voice_renewal_incomplete` and the session settles that reservation itself.
At creation the request's `ai_session_id` must equal the signed chat. Create
and renewal responses of a registered-agent session with a signed chat carry
`session_expires_at`, the earlier of the budget and the delegation deadline; a
client schedules its renewal before that time, not only before
`budget_expires_at`. A session minted without a signed chat (an edge that does
not sign it yet) carries no `session_expires_at`: its delegation is not renewed
and it ends at its mint deadline.

## Authentication

Built-in auth is configured via `[server].auth_mode`:

- `bearer_or_edge` (production default) — accepts either a static
  service bearer token or trusted edge-proxy auth.
- `bearer` — single static token from
  `$SPEECHKIT_SERVER_TOKEN`.
- `edge_hmac` — trusts HMAC-signed headers from an authenticated edge.
- `oidc` / `bearer_or_oidc` — validates Bearer JWTs from an external identity
  provider through `[server.oidc]` (JWKS, issuer, audience). For a
  multi-tenant provider such as Microsoft Entra the issuer is the per-tenant
  template `https://login.microsoftonline.com/{tenantid}/v2.0` plus
  `allowed_tenants`; a template without tenants fails startup.
- `none` — local development only. Do not expose a `none` deployment publicly.

`/healthz` is always public liveness. The operator HTML (`/`, `/assistant`,
`/setup`) is **not** public unless `SPEECHKIT_SERVER_OPERATOR_UI_PUBLIC=true`
(homelab onboarding). A hosted or internet-facing deployment keeps that flag
off and serves product traffic only through its authenticated API origin.
`/readyz` can stay public for probes unless
`SPEECHKIT_SERVER_DETAILED_READINESS_PUBLIC=false`.

`/setup` opens without signing in only during the first-run bootstrap window and
only while `SPEECHKIT_SERVER_OPERATOR_UI_PUBLIC` permits the public UI. Saving
always needs the server token, also then: the installer prints
`/setup#token=<token>`, and the page takes the token from there. The operator
pages and `/v1/server/*` answer only under the server's own addresses: an IP
address, `localhost`, a LAN name, or the host in `SPEECHKIT_PUBLIC_URL`. Another
`Host` or `Origin` receives `403 foreign_origin`. Once a server
token or completed onboarding state exists, `/setup` is an admin UI and
requires an authenticated identity with `role = "admin"` from either
`bearer_role = "admin"` or a trusted edge HMAC header `X-Edge-Role: admin`.
Browser requests without valid admin credentials receive an HTML sign-in-required
page; API requests still receive the JSON `unauthenticated` envelope. Voice
Agent WebSocket upgrades at
`/v1/voiceagent/sessions/{id}/ws` and
`/api/v1/voiceagent/sessions/{id}/ws` — and streaming Dictation upgrades at
`/v1/dictation/stream/sessions/{id}/ws` and its `/api/v1` twin — bypass
bearer/edge auth because the
handler validates the short-lived session ticket itself. Browser clients should
open `ws_url` with the returned `ws_subprotocol` (`ticket.<value>`). The bearer token is for HTTP
requests and does not belong in the browser WebSocket handshake. When auth is enabled, all other
`/api/v1/*` and compatibility `/v1/*` calls require credentials.
The setup page can generate a server API token during onboarding. The generated
value is shown once, loaded into the running server process, and omitted from
`server-settings.json`; persist it in the deployment environment as
`SPEECHKIT_SERVER_TOKEN` so it survives restarts. Clients then send:

```http
Authorization: Bearer <token>
```

Desktop clients should use `[server_connection].auth_mode = "bearer"` against
the operator-managed SpeechKit origin, with the token resolved from
`SPEECHKIT_SERVER_TOKEN`. If a separate edge or custom server is used later,
that edge should translate its own auth into SpeechKit's trusted `X-Edge-*`
HMAC identity headers before forwarding to the origin.

For `edge_hmac`, the edge forwards the caller identity in `X-Edge-User-Id`,
`X-Edge-Org-Id`, `X-Edge-Plan` and optional `X-Edge-Role`, and signs it as an
envelope bound to the request:

| Header | Meaning |
| --- | --- |
| `X-Edge-Auth-Key-Id` | Id of the signing key: `EDGE_AUTH_KEY_ID` (default `primary`) for `EDGE_AUTH_SECRET`, `EDGE_AUTH_KEY_ID_NEXT` (default `next`) for the rotation secret `EDGE_AUTH_SECRET_NEXT` |
| `X-Edge-Auth-Ts` | Signing time in Unix seconds |
| `X-Edge-Auth-Nonce` | Unique value per request, at most 128 characters |
| `X-Edge-Auth-Signed-Path` | Escaped path plus query exactly as the server receives it |
| `X-Edge-Auth-Signature` | `v2=` + base64url (unpadded) HMAC-SHA256 of the payload below |

```
speechkit.edge_auth.v2 \n key_id \n METHOD \n signed_path \n user_id \n org_id \n plan \n role \n ts \n nonce
```

(`role` may be empty; its line stays in the payload.) The server rejects an
unknown key id, a timestamp more than 5 minutes from server time, a signed
path or method other than the request's, and any nonce it has already
accepted inside that window. The nonce memory is per server process, so
replicas behind one edge need sticky routing or a single instance for the
replay guarantee.

A nonce that ends in `.b1.` and the unpadded base64url SHA-256 of the raw body
also covers the body, up to 1 MiB; another body is rejected without using up the
nonce. Any other nonce leaves the body uncovered.
`middleware.SignEdgeEnvelope` is the reference signer.

The earlier `X-Edge-Auth-Hmac` signature bound no key id, request or nonce
and is no longer accepted; edge signers must send the envelope.

### Edge-resolved user voice preferences

An edge that manages per-user voice preferences (the Gateway's account voice
settings document `speechkit.voice_prefs.v3`) may inject them on the requests
it signs:

| Header | Meaning |
| --- | --- |
| `x-speechkit-pref-va-persona` | Default Voice Agent persona id |
| `x-speechkit-pref-stt-model` | Dictation catalog profile id, e.g. `stt.deepgram.nova-3` |
| `x-speechkit-pref-tts-model` | TTS catalog profile id |
| `x-speechkit-pref-tts-voice` | voice name inside the TTS model |
| `x-speechkit-pref-va-model` | Voice Agent catalog profile id, e.g. `realtime.builtin.pipeline` |
| `x-speechkit-pref-vocabulary` | transcription vocabulary set ref: `operator-terms` or `customization.vocabulary_ref` keeps the operator vocabulary, another template id activates that template, `none` turns the operator vocabulary off, empty keeps the default (Dictation, Assist, Voice Agent listen leg) |
| `x-speechkit-pref-scope` | `<category>:<device>` the edge resolved the settings for |
| `x-speechkit-pref-language` | the account's language (`speech.language`, BCP-47; absent for `auto`), the session locale when `start.locale` is empty |
| `x-speechkit-pref-ts` | Unix-seconds timestamp of the preference signature |
| `x-speechkit-pref-v2-signature` | `v2=<hex>` HMAC covering the preference set |

The preference headers carry their own versioned signature with the same
shared secret, independent of the identity envelope. The edge signs

```
v2 \n user_id \n org_id \n ts \n "" \n "" \n "" \n va-persona \n
stt-model \n tts-model \n tts-voice \n va-model \n vocabulary \n scope \n language
```

(lines 5 to 7 held the retired v1 provider headers and always sign as empty
strings; absent values sign as empty strings; when the caller has no stored
preferences, no pref header is sent at all). The v1 set
(`x-speechkit-pref-stt-primary`, `-stt-secondary`, `-va-provider`,
`-va-locale` and `x-speechkit-pref-signature`) is retired and ignored. The
server honours the preference headers only when the request's identity was
established via a verified edge envelope (`edge_hmac`, or the edge half of
`bearer_or_edge`) AND the v2 signature verifies against that identity within
the same 5-minute window as `X-Edge-Auth-Ts`. A missing or invalid preference
signature degrades to "no preference" — it never fails the request, because
preferences are an overlay, not an authorization input. Values are catalog
ids, persona, voice and language names only — never keys or credentials.

Server-side precedence per request: explicit request override (batch or
streaming `provider_profile_id`, Voice Agent `start.provider` / `persona_id` /
`locale`) → injected preference header → the server's `[model_selection]` primary →
the routing fallback order. Preferences are best-effort: an unknown or
unconfigured provider or persona falls back to the next step instead of
failing the request, and responses report the provider actually used. For
WebSocket surfaces (streaming Dictation, Voice Agent) the preferences are
captured at session-mint time — the ticket-authenticated upgrade itself never
carries edge headers.

## Public URL and WebSocket origins

Set `[server].public_url` when the server is behind a reverse proxy or mounted
under a prefix such as `/api`. Voice Agent session creation uses it to generate
the returned `ws_url`; otherwise SpeechKit derives the URL from the sanitized
request host and ignores `X-Forwarded-Host`.

Container/browser deployments should set `SPEECHKIT_PUBLIC_URL` to the
browser-reachable HTTP base, for example `http://localhost:8080` in Docker
Desktop. If it is not set and the request reaches the server through a Docker-internal host such as
`speechkit-server:8080`, the returned `ws_url` may be unusable from the
browser; either set the public URL or proxy the WebSocket through your backend.

Voice Agent tickets default to 90 seconds. They are single-use and are not
refreshed in v1; if a microphone permission dialog or user delay lets a ticket
expire, create a new session and use the new `ws_url` plus `ws_subprotocol`.

Browser WebSocket clients must send an `Origin` that exactly matches
`[server].cors_allowed_origins`, or the server rejects the upgrade with `403`.
Native clients that send no `Origin` are allowed when they present the session
ticket subprotocol (`Sec-WebSocket-Protocol: ticket.<v>`) — the ticket, not the
Origin, is their credential and is verified immediately after. Ticketless
requests without an `Origin` are denied unless `SPEECHKIT_ALLOW_EMPTY_ORIGIN=1`
opts them in (development only). Use `["*"]` only for explicit local no-auth
OSS/dev mode; authenticated server modes reject wildcard CORS during startup.

Only loopback callers and proxies listed in `[server].trusted_proxy_cidrs` may
influence security-sensitive behavior through `X-Forwarded-*` headers. This
applies to admin-session cookie `Secure` flags and generated WebSocket URL
schemes. Set this list to the CIDR ranges of the reverse proxy or ingress that
terminates TLS in front of SpeechKit.

The browser admin session starts only at an explicit login POST
(`/v1/admin/session` with Basic credentials, or `/v1/server/admin/session`
with a JSON body) from the server's own origin; saving a new admin password
through `PATCH /v1/server/settings` also starts one for the caller. Each of
these sets the HttpOnly
`speechkit_admin_session` cookie and the JS-readable `speechkit_admin_csrf`
cookie that the setup and test pages echo as `X-CSRF-Token`. HTTP Basic
credentials on any other request authenticate that request only and never set
a cookie, so API and CLI clients keep using Basic without a session. A
state-changing request that relies on the session cookie or on Basic
credentials is refused with `403 cross_origin_request` when the browser marks
it as cross-origin (`Sec-Fetch-Site`, or an `Origin` that does not match the
`Host`); clients that send neither header are unaffected. Plain-HTTP LAN and
`http://localhost:8080` setups work unchanged, since the setup page runs on
the same origin it calls. Browsers send no `Sec-Fetch-Site` to plain-HTTP LAN
origins, so a reverse proxy that rewrites `Host` needs `[server].public_url`:
its origin counts as the server's own.

Server resource limits default to bounded production values: `read_header_timeout_sec = 15`,
`read_timeout_sec = 120`, `idle_timeout_sec = 120`, `max_header_bytes = 1048576`,
and `max_decoded_audio_seconds = 600`. Zero values fall back to these defaults;
negative values are rejected at startup. `WriteTimeout` intentionally remains
unset so long-lived Voice Agent WebSockets are not cut off. Behind a load
balancer that keeps routing to an instance briefly after its shutdown signal
(Render), `shutdown_grace_sec` (0 to 15, default 0) keeps the server answering
that long before it drains; 8 s plus the 20 s drain stays under Render's 30 s
shutdown limit.

If setup auth is switched to self-managed, SpeechKit does not generate a token
or change the current server auth mode; the deployment owner must provide
external auth, a bearer env var, or an explicit local-only `auth_mode = "none"`.
After bootstrap, settings writes through `/v1/server/settings` require an
admin identity; read-only settings snapshots remain redacted unless the request
is authenticated. Hosted deployments may additionally set
`SPEECHKIT_SERVER_SETTINGS_WRITE=false`; those instances are configured through
their deployment control plane and reject runtime settings changes even for an
authenticated operator.

## LAN discovery (mDNS)

Homelab installs can announce themselves on the local network so LAN devices
— voice satellites, the desktop app, Android — find the server without typing
an address. Opt-in (default OFF; a public deployment has no business
multicasting its presence):

```toml
[server.discovery]
enabled = true
# instance_name = "wohnzimmer"          # default: host name
# advertise_url = "http://192.168.1.20:8080"  # default: public_base_url, then http://<hostname>:<port>
```

The server then answers DNS-SD queries for `_speechkit._tcp` with a TXT record
carrying `url=<advertise_url>`, `modes=<enabled modes>`, and `version=`.
Discovery only removes the need to type an address: authentication
(`auth_mode`, bearer/OIDC) applies unchanged, and the TXT record never carries
credentials. Implementation: `app/internal/server/discovery`. The Android app
browses the same service type from Settings and fills the server URL; it
never takes a token from TXT. The Windows Settings Server Target card
browses the same service type.

While LAN device pairing is open (`[server.pairing] device_requests`) the
TXT record also carries `pair=1`: a LAN device such as a room satellite can
then ask for its own revocable token, show a code and wait for the operator's
`speechkit-server pairing approve <code>` instead of receiving the shared
bearer. See [pairing.md](pairing.md) "LAN device pairing".

Find those servers from a machine on the same LAN:

```bash
speechkitctl discover
speechkitctl discover --json
```

`advertise_port` (default: the `listen_addr` port) sets the announced port,
for a listener that the host publishes on a different port. The TXT record
also carries `id=dev_<43 base64url characters>`, the server's stable,
non-secret instance id from `server-instance-id` in the state directory (the
directory of the server settings file, default `/var/lib/speechkit/data`).
Clients ignore a malformed `id`.

### Announce-only mode (container bridge networks)

Multicast from a container in a bridge network never reaches the LAN. Run a
second container from the same image in the host network that only announces;
it binds nothing but mDNS (UDP 5353, shared with a system responder through
`SO_REUSEPORT`), makes no other network call and needs no configuration file,
store, provider key or token:

```bash
docker run -d --network host --user 2000:2000 --cap-drop ALL   --entrypoint /app/speechkit-server speechkit-server:dev   --discovery-only --discovery-port 8080   --discovery-modes dictation,assist,voiceagent   [--discovery-instance wohnzimmer] [--discovery-url http://192.168.1.20:8080]
```

| Flag | Default |
|---|---|
| `--discovery-port` | `advertise_port`, else the `listen_addr` port, else 8080 |
| `--discovery-modes` | `dictation,assist,voiceagent` |
| `--discovery-instance` | host name |
| `--discovery-url` | `http://<primary LAN IPv4>:<port>` |
| `--config` | optional; the flags override `[server.discovery]` |

The primary LAN IPv4 is the address of the default-route interface; loopback,
link-local, `172.17.0.0/16` and container or VM bridge interfaces (`docker*`,
`br-*`, `veth*`, `virbr*` and similar) are never used, and host name
resolution is not consulted. The A record names only that address. The
announcer re-reads the address every 30 seconds and re-announces after a
change. Mount the server's state directory to announce its `id=`; the
announcer then also writes `discovery-announcement.json` there, which the
server reads to report its LAN URL. The health probe for the same container
makes no network call:

```bash
/app/speechkit-server --discovery-only --probe   # exit 0 while the announcer runs
```

The responder runs as UID 2000 with no capabilities: UDP 5353 is above the
privileged port range, so binding it needs no `CAP_NET_BIND_SERVICE`.

## Account link (`[server.cloud_link]`)

A self-hosted server can link itself to a person's account on an OAuth 2.0
identity provider that offers the device authorization grant (RFC 8628), and
then check in with that account's device registry. Off by default; while off,
or while `[privacy] network_scope` is `local_network` or `device_only` (also
under Full Local or a local-only machine policy), nothing calls out.

```toml
[server.cloud_link]
enabled = true
issuer = "https://id.example.com/"        # its /.well-known/openid-configuration is read
client_id = "<public device-code client>"
audience = "https://api.example.com"
gateway_url = "https://api.example.com"   # registry base URL
# scope = "openid profile email offline_access"   # default
# display_name = "wohnzimmer"             # default: [server.discovery] instance_name, then host name
```

Every value except `scope` and `display_name` is required; a missing one
fails with the key to set. Link from a shell in the server container:

```bash
speechkit-server cloud-link start  --config /etc/speechkit/config.toml   # prints URL and code, waits for approval
speechkit-server cloud-link status --config /etc/speechkit/config.toml [--json]
speechkit-server cloud-link unlink --config /etc/speechkit/config.toml
```

The same operations are admin-only HTTP endpoints (the `/setup` admin session
with its CSRF header, or a bearer with `bearer_role = "admin"`):
`GET /v1/server/cloud-link`, `POST /v1/server/cloud-link/start`,
`POST /v1/server/cloud-link/unlink`.

After approval the server keeps only the refresh token, in
`cloud-link-credential.json` (mode 0600) in the state directory, replaced
atomically on every rotation. The running server checks in with
`PUT <gateway_url>/v1/connect/edge-devices/<instance id>` and the access
token, at the interval the registry returns (`poll_after_seconds`, default
60 seconds):

```json
{
  "schema": "kombify.edge_device.checkin.v1",
  "kind": "speechkit-server",
  "board": "speechkit-server-linux-amd64",
  "firmware_version": "<server version>",
  "display_name": "<instance name>",
  "local_ip": "192.168.1.20",
  "reported": {
    "lan_url": "http://192.168.1.20:8080",
    "modes": ["assist", "dictation", "voiceagent"],
    "stt": "<dictate primary profile>",
    "tts": "<tts primary profile>",
    "llm": "<assist primary profile>",
    "execution": "local"
  }
}
```

`local_ip` and `lan_url` come from `advertise_url`, else from the
announce-only container's `discovery-announcement.json`, else (outside a
container) from the server's own primary LAN address; without one they are
omitted. Unlink deletes the registry entry
(`DELETE <gateway_url>/v1/connect/edge-devices/<instance id>`), revokes the
refresh token where the issuer names a revocation endpoint, and deletes the
credential file even when a remote step fails. A refresh token the provider
no longer accepts marks the link `relink_required`.

### Governed remediation & diagnostics

A check-in response may carry one `pending_remediation`
(`remediation_id`, `action`, `requested_at`, `expires_at`): the owner's
governed channel to a server that cannot be reached otherwise (pull only —
the Gateway never calls the server). The action vocabulary is closed to
`collect_diagnostics`, `resync_settings`, `restart_assistant_service` and
`reboot_safe`; anything else, and any expired or malformed `expires_at`, fails
closed without executing and never runs a shell command. `collect_diagnostics`
reports sanitised runtime facts (version, architecture, enabled modes,
whether a LAN URL is configured — never secrets, tokens or addresses) and
`resync_settings` refreshes the reported state; `restart_assistant_service`
and `reboot_safe` fail closed in `speechkit-server`, which neither restarts
its own unit nor reboots the host OS in-process. The terminal outcome is
acknowledged on the next check-in as `remediation_result` (`remediation_id`,
`succeeded`/`failed`, a bounded `result_code` and a single-line
`result_summary` of at most 512 UTF-16 code units, sanitised of control
characters); the acknowledgement is retained across transient failures (5xx,
network errors, 408/429) until the Gateway accepts it, dropped on non-retryable
4xx so check-ins never wedge, deduplicated per `remediation_id` (bounded and
in-flight guarded, scoped to the current link, cleared on unlink), and exposed
locally as `last_remediation` in the cloud-link status.

## Relation to the Framework kernel

Every substantive operation delegates to the shared Framework packages:

| Server handler | Delegates to |
|---|---|
| Dictation transcribe | Shared router and STT implementation packages |
| Assist process | Shared Assist pipeline |
| Voice Agent session | Shared Voice Agent live-session implementation |
| Persona compose | TOML seeds + store-backed overrides + `voiceagent.LiveConfig` |

This keeps the architecture DRY: public Go packages define the reusable
framework surface, non-importable implementation packages build the mode
runtime once, the server adapts it to HTTP/WebSocket, and the Windows Client
ships as a release asset for desktop workflows.

## Directory layout

```text
app/cmd/speechkit-server/     # Linux entry point (//go:build linux)
app/cmd/speechkit-mcp/        # Agent MCP server for docs, validation, management
app/cmd/speechkit-cli/        # CLI diagnostics and scaffolding
app/internal/server/          # Server bootstrap, auth, handlers, health
internal/{ai,assist,...}/ # Shared implementation used by server and examples
pkg/speechkit/            # Public SDK imports for host applications
deploy/docker/            # Dockerfile and self-host compose example
deploy/config/            # Reference config.toml
docs/server/              # This document + API reference
```
