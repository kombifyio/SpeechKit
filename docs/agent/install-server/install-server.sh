#!/usr/bin/env sh
# SpeechKit Server installer for Linux with Docker.
#
#   curl -fsSL https://speechkit.cc/install-server.sh | sudo sh
#
# Self-contained: it needs no clone and no other file. Run it again to update:
# what is already set up stays, and only the options of the new command change.
set -eu

REPOSITORY="https://github.com/kombifyio/SpeechKit"
DEFAULT_IMAGE="ghcr.io/kombifyio/speechkit-server:latest"
CONFIG_BACKUP=".config.toml.before-update"

# Empty means: not asked for now, so the installed value or the default counts.
INSTALL_DIR="/opt/speechkit"
IMAGE="${SPEECHKIT_SERVER_IMAGE:-}"
SOURCE="${SPEECHKIT_SERVER_SOURCE:-}"
PORT="${SPEECHKIT_SERVER_PORT:-}"
PUBLIC_URL="${SPEECHKIT_PUBLIC_URL:-}"
BIND_ADDR=""
ASSISTANT="false"
START_STACK="true"

# Every variable that lets the server reach a hosted provider. Mirrors
# config.CloudCredentialEnvNames. The installer never copies one from your
# shell; the local-only journey reads the list with --print-cloud-credential-env.
CLOUD_CREDENTIAL_ENV="GOOGLE_AI_API_KEY SPEECHKIT_GOOGLE_STT_API_KEY GOOGLE_CLOUD_STT_API_KEY GOOGLE_STT_API_KEY SPEECHKIT_GOOGLE_STT_CREDENTIALS_JSON GOOGLE_APPLICATION_CREDENTIALS OPENAI_API_KEY GROQ_API_KEY DEEPGRAM_API_KEY ASSEMBLYAI_API_KEY HF_TOKEN OPENROUTER_API_KEY CLOUDFLARE_AI_GATEWAY_AUTH_TOKEN CLOUDFLARE_API_TOKEN AZURE_AI_API_KEY XAI_API_KEY"

usage() {
  cat <<'EOF'
Usage: install-server.sh [options]

Installs the SpeechKit Server with local speech recognition: no account, no
provider key. Run it again to update; your settings and data stay.

Options:
  --assistant        Add a local language model and speech output (about 9 GB
                     more to download, 8 GB of free memory).
  --dir PATH         Install directory. Default: /opt/speechkit
  --port PORT        Port on this machine. Default: 8080
  --public-url URL   Address of your HTTPS reverse proxy.
  --public-bind      Listen on all interfaces. Use behind HTTPS only.
  --image IMAGE      Use this server image.
  --no-up            Write the files, start nothing.
  -h, --help         Show this help.

Examples:
  curl -fsSL https://speechkit.cc/install-server.sh | sudo sh
  curl -fsSL https://speechkit.cc/install-server.sh | sudo sh -s -- --assistant
EOF
}

say() { printf '%s\n' "$*"; }
fail() {
  printf 'SpeechKit: %s\n' "$*" >&2
  exit 1
}

parse_options() {
  while [ "$#" -gt 0 ]; do
    case "$1" in
      --dir | --port | --public-url | --image)
        [ "$#" -ge 2 ] && [ -n "$2" ] || fail "$1 needs a value."
        case "$1" in
          --dir) INSTALL_DIR=$2 ;;
          --port) PORT=$2 ;;
          --public-url) PUBLIC_URL=$2 ;;
          --image) IMAGE=$2 ;;
        esac
        shift 2
        ;;
      --assistant) ASSISTANT="true"; shift ;;
      --public-bind) BIND_ADDR="0.0.0.0"; shift ;;
      --no-up) START_STACK="false"; shift ;;
      --print-cloud-credential-env)
        for name in $CLOUD_CREDENTIAL_ENV; do say "$name"; done
        exit 0
        ;;
      -h | --help) usage; exit 0 ;;
      *)
        usage >&2
        fail "unknown option $1"
        ;;
    esac
  done
  PUBLIC_URL=${PUBLIC_URL%/}
  case "$PORT" in
    *[!0-9]*) fail "--port needs a number." ;;
  esac
}

# The setup page is open only while nobody but this machine can reach the
# server. Saving anything on it needs the token.
address_is_local() {
  [ "$BIND_ADDR" = "127.0.0.1" ] || return 1
  case "$PUBLIC_URL" in
    http://localhost | http://localhost:* | http://127.0.0.1 | http://127.0.0.1:*) return 0 ;;
  esac
  return 1
}

# Phonon-2.5, the speech model inside the server image, needs an x86-64-v3
# processor (AVX2, FMA, BMI1, BMI2, F16C, MOVBE, LZCNT): the same rule as
# phonon.CPUSupported in the server. SPEECHKIT_INSTALL_STT=phonon|whisper
# overrides the detection.
bundled_stt_supported() {
  case "${SPEECHKIT_INSTALL_STT:-auto}" in
    phonon) return 0 ;;
    whisper) return 1 ;;
  esac
  flags=$(grep -m1 -E '^flags[[:space:]]*:' /proc/cpuinfo 2>/dev/null || true)
  for flag in avx2 fma bmi1 bmi2 f16c movbe abm; do
    case " $flags " in
      *" $flag "*) ;;
      *) return 1 ;;
    esac
  done
}

check_machine() {
  case "$(uname -s)-$(uname -m)" in
    Linux-x86_64 | Linux-amd64) ;;
    *) fail "the server needs Linux on a 64-bit Intel or AMD processor; this is $(uname -s) $(uname -m)." ;;
  esac
  mkdir -p "$INSTALL_DIR" 2>/dev/null && [ -w "$INSTALL_DIR" ] ||
    fail "cannot write to $INSTALL_DIR. Run the command with sudo, or choose a folder with --dir."
  [ "$START_STACK" = "true" ] || return 0
  docker info >/dev/null 2>&1 || explain_docker
  docker compose version >/dev/null 2>&1 ||
    fail "the Docker Compose plugin is missing. Install it from https://docs.docker.com/compose/install/linux/ and run this command again."
}

explain_docker() {
  if [ "$(id -u)" = "0" ] && [ -S "/run/user/${SUDO_UID:-none}/docker.sock" ]; then
    fail "your Docker runs without root under the account $SUDO_USER, and sudo cannot reach it. Run the command without sudo and choose a folder of your own: curl -fsSL https://speechkit.cc/install-server.sh | sh -s -- --dir ~/speechkit"
  fi
  command -v docker >/dev/null 2>&1 ||
    fail "Docker is missing. Install it from https://docs.docker.com/engine/install/ and run this command again."
  if [ "$(id -u)" = "0" ]; then
    fail "Docker does not answer. Start it with: systemctl start docker"
  fi
  fail "Docker does not answer. Start it, or run this command with sudo if your account may not use Docker."
}

generate_token() {
  od -An -N32 -tx1 /dev/urandom | tr -d ' \n'
}

env_has() {
  [ -f "$INSTALL_DIR/.env" ] && grep -q "^$1=" "$INSTALL_DIR/.env"
}

env_value() {
  [ -f "$INSTALL_DIR/.env" ] || return 0
  sed -n "s/^$1=//p" "$INSTALL_DIR/.env" | tail -n 1 | sed "s/^\"\(.*\)\"\$/\1/; s/^'\(.*\)'\$/\1/"
}

# Sets one line of .env and leaves the others, such as provider keys the
# operator added, as they are.
set_env() {
  if env_has "$1" && [ "$(env_value "$1")" = "$2" ]; then
    return 0
  fi
  tmp="$INSTALL_DIR/.env.tmp"
  { grep -v "^$1=" "$INSTALL_DIR/.env" || true; } >"$tmp"
  printf '%s=%s\n' "$1" "$2" >>"$tmp"
  mv "$tmp" "$INSTALL_DIR/.env"
}

# Sets a line only when .env does not have it yet.
default_env() {
  env_has "$1" || set_env "$1" "$2"
}

# An installation keeps the mounts of its server, whatever wrote them: its
# data and its configuration file are behind them. VOLUMES holds the lines for
# the new docker-compose.yml, KEPT_CONFIG says whether a config.toml is mounted.
read_installation() {
  restore_config
  compose_file="$INSTALL_DIR/docker-compose.yml"
  VOLUMES=""
  if [ -f "$compose_file" ]; then
    VOLUMES=$(awk '
      /^  speechkit-server:/ { server = 1; next }
      server && /^( ? ?)[^ #]/ { exit }
      server && /^    volumes:/ { volumes = 1; next }
      server && /^    [^ #-]/ { volumes = 0 }
      server && volumes && !/^ *(#.*)?$/ { print }
    ' "$compose_file")
    [ -n "$VOLUMES" ] ||
      fail "the volumes of speechkit-server in $compose_file could not be read, so nothing was changed. Your data is behind them."
  else
    if [ -f "$INSTALL_DIR/config.toml" ]; then
      VOLUMES="      - ./config.toml:/etc/speechkit/config.toml:ro"
    fi
    if [ -d "$INSTALL_DIR/data" ]; then
      VOLUMES="${VOLUMES:+$VOLUMES
}      - ./data:/var/lib/speechkit/models"
    fi
  fi
  if [ -z "$VOLUMES" ]; then
    VOLUMES="      - speechkit-data:/var/lib/speechkit/data
      - speechkit-models:/var/lib/speechkit/models"
  fi
  KEPT_CONFIG="false"
  case "$VOLUMES" in
    *:/etc/speechkit/config.toml*) KEPT_CONFIG="true" ;;
  esac
}

# The [server] public_url of a mounted config.toml counts before the variable.
config_public_url() {
  [ "$KEPT_CONFIG" = "true" ] && [ -f "$INSTALL_DIR/config.toml" ] || return 0
  sed -n 's/^public_url *= *"\(.*\)".*/\1/p' "$INSTALL_DIR/config.toml" | head -n 1
}

# Writes PUBLIC_URL into config.toml. The new file is complete before it takes
# the place of the old one, so an interruption leaves one of the two, and it
# keeps owner and mode, which the server needs to read it.
replace_config_url() {
  # A link stays a link: the file behind it is replaced.
  config=$(readlink -f "$INSTALL_DIR/config.toml")
  backup="$INSTALL_DIR/$CONFIG_BACKUP"
  tmp="$config.tmp"
  cp -p "$config" "$tmp" && awk -v url="$PUBLIC_URL" '
    !done && /^public_url *=/ { print "public_url = \"" url "\""; done = 1; next }
    { print }
  ' "$config" >"$tmp" || {
    rm -f "$tmp"
    fail "$config could not be changed; the reason is above. It is as it was."
  }
  if [ "$(stat -c %u:%g:%a "$tmp")" = "$(stat -c %u:%g:%a "$config")" ] && mv -f "$tmp" "$config" 2>/dev/null; then
    return 0
  fi
  # A file that is mounted on its own, or belongs to somebody else, can only be
  # written in place. The backup is there for as long as that takes.
  cp -p "$config" "$backup.tmp" && mv -f "$backup.tmp" "$backup" || {
    rm -f "$tmp" "$backup.tmp"
    fail "$config could not be saved first; the reason is above. It is as it was."
  }
  trap 'restore_config; rm -f "$tmp"; exit 1' HUP INT TERM
  if ! cat "$tmp" >"$config"; then
    restore_config
    rm -f "$tmp"
    fail "$config could not be written; the reason is above. It is as it was."
  fi
  trap - HUP INT TERM
  rm -f "$backup" "$tmp"
}

# A backup that is still there belongs to a write that did not finish.
restore_config() {
  [ -f "$INSTALL_DIR/$CONFIG_BACKUP" ] || return 0
  cat "$INSTALL_DIR/$CONFIG_BACKUP" >"$INSTALL_DIR/config.toml" ||
    fail "$INSTALL_DIR/config.toml is not complete. Copy $INSTALL_DIR/$CONFIG_BACKUP over it."
  rm -f "$INSTALL_DIR/$CONFIG_BACKUP"
}

has_cloud_key() {
  for name in $CLOUD_CREDENTIAL_ENV; do
    [ -z "$(env_value "$name")" ] || return 0
  done
  return 1
}

# The address and port the installed docker-compose.yml publishes the server on,
# as they are written there. Without an address Docker listens on all of them.
published_address() {
  sed -n "s/^ *- *[\"']\{0,1\}\([^\"' ]*\):8080[\"']\{0,1\} *\(#.*\)\{0,1\}\$/\1/p" "$INSTALL_DIR/docker-compose.yml" |
    sed -n '1{s/^\([0-9][0-9]*\)$/0.0.0.0:\1/;s/^\(\${[^}]*}\)$/0.0.0.0:\1/;p;}'
}

# Says when an address somebody wrote into docker-compose.yml by hand is not
# the one from now on. What stands there as a variable came from .env.
tell_address_change() {
  before=$(published_address | sed "s/\${SPEECHKIT_SERVER_PORT[^}]*}\$/$PORT/")
  case "$before" in
    "" | *'$'* | "$BIND_ADDR:$PORT") return 0 ;;
  esac
  say "The server listened on $before before and listens on $BIND_ADDR:$PORT now; --public-bind opens it to other machines, --port sets the port."
}

# What the command asks for now counts first, then what is installed, then the
# default.
write_env() {
  umask 077
  [ -f "$INSTALL_DIR/.env" ] || : >"$INSTALL_DIR/.env"
  chmod 600 "$INSTALL_DIR/.env"

  TOKEN="${SPEECHKIT_SERVER_TOKEN:-$(env_value SPEECHKIT_SERVER_TOKEN)}"
  [ -n "$TOKEN" ] || TOKEN=$(generate_token)
  [ -n "$IMAGE" ] || IMAGE=$(env_value SPEECHKIT_SERVER_IMAGE)
  [ -n "$IMAGE" ] || IMAGE=$DEFAULT_IMAGE

  address_asked="$BIND_ADDR$PUBLIC_URL"
  old_port=$(env_value SPEECHKIT_SERVER_PORT)
  if [ -z "$old_port" ] && [ -f "$INSTALL_DIR/docker-compose.yml" ]; then
    old_port=$(published_address | sed -n 's/^.*:\([0-9][0-9]*\)$/\1/p')
  fi
  old_port=${old_port:-8080}
  PORT=${PORT:-$old_port}
  [ -n "$BIND_ADDR" ] || BIND_ADDR=$(env_value SPEECHKIT_BIND_ADDR)
  BIND_ADDR=${BIND_ADDR:-127.0.0.1}

  old_url=$(config_public_url)
  [ -n "$old_url" ] || old_url=$(env_value SPEECHKIT_PUBLIC_URL)
  # The address this script made up itself follows the port.
  [ "$old_url" != "http://localhost:$old_port" ] || old_url=""
  PUBLIC_URL=${PUBLIC_URL:-${old_url:-http://localhost:$PORT}}
  if [ -n "$(config_public_url)" ] && [ "$(config_public_url)" != "$PUBLIC_URL" ]; then
    replace_config_url
  fi

  page="false"
  if address_is_local; then page="true"; fi
  if [ -n "$address_asked" ]; then
    set_env SPEECHKIT_SERVER_OPERATOR_UI_PUBLIC "$page"
    set_env SPEECHKIT_SERVER_SETTINGS_WRITE "$page"
  fi
  default_env SPEECHKIT_SERVER_OPERATOR_UI_PUBLIC "$page"
  default_env SPEECHKIT_SERVER_SETTINGS_WRITE "$page"

  set_env SPEECHKIT_SERVER_TOKEN "$TOKEN"
  set_env SPEECHKIT_SERVER_IMAGE "$IMAGE"
  set_env SPEECHKIT_BIND_ADDR "$BIND_ADDR"
  set_env SPEECHKIT_SERVER_PORT "$PORT"
  set_env SPEECHKIT_PUBLIC_URL "$PUBLIC_URL"

  # A mounted config.toml says itself how callers sign in, and a provider key
  # there keeps its provider.
  if [ "$KEPT_CONFIG" = "false" ]; then
    default_env SPEECHKIT_SERVER_AUTH_MODE bearer
    default_env SPEECHKIT_SERVER_BEARER_ROLE admin
  fi
  local_models="true"
  if [ "$KEPT_CONFIG" = "true" ] && has_cloud_key; then local_models="false"; fi
  default_env SPEECHKIT_SELFHOSTED_DEFAULTS "$local_models"

  profiles=$(env_value COMPOSE_PROFILES)
  if ! env_has COMPOSE_PROFILES && [ "$local_models" = "true" ] && ! bundled_stt_supported; then
    profiles="whisper"
    default_env SPEECHKIT_SELFHOSTED_STT_URL "http://speechkit-whisper:8080"
  fi
  if [ "$ASSISTANT" = "true" ]; then
    case ",$profiles," in
      *,assistant,*) ;;
      *) profiles="${profiles:+$profiles,}assistant" ;;
    esac
    set_env SPEECHKIT_SELFHOSTED_DEFAULTS true
    [ -n "$(env_value SPEECHKIT_SELFHOSTED_LLM_BASE_URL)" ] || set_env SPEECHKIT_SELFHOSTED_LLM_BASE_URL "http://speechkit-llm:8080/v1"
    [ -n "$(env_value SPEECHKIT_SELFHOSTED_TTS_URL)" ] || set_env SPEECHKIT_SELFHOSTED_TTS_URL "http://speechkit-tts:8880"
  fi
  set_env COMPOSE_PROFILES "$profiles"
  case ",$profiles," in
    *,assistant,*) ASSISTANT="true" ;;
  esac
}

write_compose() {
  compose_file="$INSTALL_DIR/docker-compose.yml"
  if [ -f "$compose_file" ] && ! grep -q "^# Written by install-server.sh" "$compose_file"; then
    cp "$compose_file" "$compose_file.old"
    say "Your data and configuration stay. The previous docker-compose.yml is kept as docker-compose.yml.old."
  fi
  [ ! -f "$compose_file" ] || tell_address_change
  {
    cat <<'EOF'
# Written by install-server.sh; running it again replaces this file. Put your
# own changes into docker-compose.override.yml and your provider keys into .env.
# The volumes of speechkit-server stay as they are here.
services:
  speechkit-server:
    image: ${SPEECHKIT_SERVER_IMAGE}
    pull_policy: missing
    env_file:
      - .env
    volumes:
EOF
    printf '%s\n' "$VOLUMES"
    cat <<'EOF'
    ports:
      - "${SPEECHKIT_BIND_ADDR}:${SPEECHKIT_SERVER_PORT}:8080"
    restart: unless-stopped

  # Speech recognition for a processor without AVX2; every other one uses the
  # model inside the server image.
  speechkit-whisper-model:
    profiles: ["whisper"]
    image: ${SPEECHKIT_SERVER_IMAGE}
    pull_policy: missing
    user: "0:0"
    entrypoint: ["sh", "-c"]
    command:
      - >-
        set -e;
        sum='1be3a9b2063867b937e64e2ec7483364a79917e157fa98c5d94b5c1fffea987b';
        echo "$$sum  /models/ggml-small.bin" | sha256sum -c - 2>/dev/null && exit 0;
        curl -fL --retry 5 -o /models/ggml-small.part
        https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-small.bin;
        echo "$$sum  /models/ggml-small.part" | sha256sum -c -;
        mv /models/ggml-small.part /models/ggml-small.bin
    healthcheck:
      disable: true
    volumes:
      - speechkit-models:/models

  speechkit-whisper:
    profiles: ["whisper"]
    image: ghcr.io/ggml-org/whisper.cpp@sha256:fd7ca21c83126b08f610d02a50f68878a66388a4b96e90e2637ced84397013b5
    entrypoint: ["/app/build/bin/whisper-server"]
    command: ["--host", "0.0.0.0", "--port", "8080", "--model", "/models/ggml-small.bin", "--inference-path", "/v1/audio/transcriptions"]
    depends_on:
      speechkit-whisper-model:
        condition: service_completed_successfully
    volumes:
      - speechkit-models:/models:ro
    restart: unless-stopped

  # Language model for Assist and Voice Agent. It downloads its model into the
  # volume on the first start.
  speechkit-llm:
    profiles: ["assistant"]
    image: ghcr.io/ggml-org/llama.cpp:server@sha256:51eedc876589a6ac3f0d99b62aa37a538250801c3045e9fdf344cd3c3bdd63fe
    command: ["--host", "0.0.0.0", "--port", "8080", "--no-mmproj", "-hf", "ggml-org/gemma-4-E2B-it-GGUF:Q8_0"]
    environment:
      LLAMA_CACHE: /models
      HF_HOME: /models
    volumes:
      - speechkit-llm:/models
    restart: unless-stopped

  # Speech output.
  speechkit-tts:
    profiles: ["assistant"]
    image: ghcr.io/remsky/kokoro-fastapi-cpu:v0.9.0@sha256:ee3111d6a2c903ed62f3b4fa19543c6901205ed39fce3c177e895b34a8386b9c
    restart: unless-stopped

volumes:
  speechkit-data:
  speechkit-models:
  speechkit-llm:
EOF
    # A kept mount may name a volume of its own.
    printf '%s\n' "$VOLUMES" |
      sed -n 's/^ *- *"\{0,1\}\([A-Za-z0-9][A-Za-z0-9_.-]*\):\/.*/\1/p' |
      while read -r volume; do
        case "$volume" in
          speechkit-data | speechkit-models | speechkit-llm) ;;
          *) printf '  %s:\n' "$volume" ;;
        esac
      done
  } >"$compose_file.tmp"
  mv "$compose_file.tmp" "$compose_file"
}

# Everything Docker reads from standard input would be taken from the script
# itself when it is piped into sh.
compose() {
  (cd "$INSTALL_DIR" && docker compose "$@" </dev/null)
}

# Finds the commit of the published source. The main branch gets one commit for
# every version whose source is published. The newest release does not name it:
# a release of the desktop programs can point to an older source.
find_source() {
  SOURCE_COMMIT=$(curl -fsSL "$REPOSITORY.git/info/refs?service=git-upload-pack" 2>/dev/null |
    tr -d '\000' | sed -n 's|^....\([0-9a-f]\{40\}\) refs/heads/main$|\1|p')
  [ -n "$SOURCE_COMMIT" ]
}

build_server_image() {
  if [ -n "$SOURCE" ]; then
    set -- "$SOURCE"
  elif find_source; then
    set -- --build-arg "SOURCE_SHA=$SOURCE_COMMIT" "$REPOSITORY.git#$SOURCE_COMMIT"
  else
    say "SpeechKit: the public source cannot be read; github.com does not answer." >&2
    return 1
  fi
  say "No ready image to download, so this machine builds it from the public source. This takes 5 to 15 minutes."
  docker build --file deploy/docker/Dockerfile.server --target speechkit-server-selfhosted --tag "$IMAGE" "$@" </dev/null
}

get_server_image() {
  say "Getting the SpeechKit server image."
  if docker pull "$IMAGE" </dev/null 2>/dev/null; then
    return 0
  fi
  if [ "$IMAGE" != "$DEFAULT_IMAGE" ]; then
    docker image inspect "$IMAGE" >/dev/null 2>&1 || fail "the image $IMAGE cannot be pulled and is not on this machine."
    return 0
  fi
  if build_server_image; then
    return 0
  fi
  docker image inspect "$IMAGE" >/dev/null 2>&1 ||
    fail "the server could not be built; the reason is above. Run the same command again to continue."
  say "The update did not work; the version already on this machine is started."
}

# The server runs under its own account. Files an earlier installer wrote for
# root only are opened for it; what it can use already is left alone.
open_kept_files() {
  case "$VOLUMES" in
    *"- ./"* | *"- /"*) ;;
    *) return 0 ;;
  esac
  if [ -f "$INSTALL_DIR/config.toml" ] &&
    ! in_server '! [ -e /etc/speechkit/config.toml ] || [ -r /etc/speechkit/config.toml ]'; then
    chmod a+r "$INSTALL_DIR/config.toml"
  fi
  in_server '[ -w /var/lib/speechkit/models ]' ||
    in_server 'chown -R speechkit:speechkit /var/lib/speechkit/models' --user 0:0 ||
    fail "the server may not write to its data folder; the reason is above."
}

# Runs one command with the image and the mounts of the server.
in_server() {
  script=$1
  shift
  compose --progress quiet run --rm --no-deps -T "$@" --entrypoint sh speechkit-server -c "$script" >/dev/null
}

wait_until_ready() {
  say "Waiting until the server is ready."
  limit=300
  if [ "$ASSISTANT" = "true" ]; then
    say "The first start downloads the language model (5 GB)."
    limit=3600
  fi
  waited=0
  until compose exec -T speechkit-server curl -fsS -o /dev/null http://localhost:8080/readyz 2>/dev/null &&
    assistant_ready; do
    if [ "$waited" -ge "$limit" ]; then
      compose logs --tail 20 >&2 || true
      fail "the server is not ready yet. Look at it with: cd $INSTALL_DIR && docker compose logs -f"
    fi
    sleep 3
    waited=$((waited + 3))
  done
}

assistant_ready() {
  [ "$ASSISTANT" = "true" ] || return 0
  compose exec -T speechkit-server curl -fsS -o /dev/null http://speechkit-llm:8080/health 2>/dev/null &&
    compose exec -T speechkit-server curl -fsS -o /dev/null http://speechkit-tts:8880/health 2>/dev/null
}

print_next_step() {
  say ""
  say "SpeechKit is ready."
  say ""
  if [ "$(env_value SPEECHKIT_SERVER_OPERATOR_UI_PUBLIC)" = "true" ]; then
    # SSH_CONNECTION: client address, client port, server address, server port.
    host=$(printf '%s' "${SSH_CONNECTION:-}" | cut -d' ' -f3)
    [ -n "$host" ] || host=$(hostname -I 2>/dev/null | cut -d' ' -f1)
    [ -n "$host" ] || host=$(hostname)
    # The part after # stays in the browser: it signs the page in, and the
    # page takes nothing without it.
    if [ -t 1 ]; then
      say "Open:   http://localhost:$PORT/setup#token=$TOKEN"
    else
      say "Open:   http://localhost:$PORT/setup"
    fi
    say "From another computer, run this there first and keep it open:"
    say "        ssh -N -L $PORT:localhost:$PORT ${SUDO_USER:-$(id -un)}@$host"
    say "        (a browser allows the microphone only on localhost or HTTPS)"
  else
    say "Address: $PUBLIC_URL"
    say "The setup page is closed because the server can be reached from outside."
  fi
  say ""
  if [ -t 1 ]; then
    say "Token:  $TOKEN"
  else
    say "Token:  in $INSTALL_DIR/.env (SPEECHKIT_SERVER_TOKEN)"
  fi
}

main() {
  parse_options "$@"
  check_machine
  read_installation
  write_env
  write_compose
  if [ "$START_STACK" != "true" ]; then
    say "Files are in $INSTALL_DIR. Run the same command without --no-up to start the server."
    return 0
  fi
  get_server_image
  open_kept_files
  compose up -d || fail "the server did not start; the reason is above. If port $PORT is in use, add --port with another number."
  wait_until_ready
  print_next_step
}

# Called on the last line, so an interrupted download runs nothing.
main "$@"
