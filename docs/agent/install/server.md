# SpeechKit Server Install

```sh
curl -fsSL https://speechkit.cc/install-server.sh | sudo sh
```

Needs Linux on a 64-bit Intel or AMD processor and Docker with the Compose
plugin. It does not need a git clone, an account or a provider key: the speech
model is inside the server image. The script pulls
`ghcr.io/kombifyio/speechkit-server:latest`; when the registry refuses the
image it builds the newest public source, which takes 5 to 15 minutes.

Options:

```text
--assistant        local language model and speech output for Assist and Voice Agent
--dir PATH         install directory, default /opt/speechkit
--port PORT        port on this machine, default 8080
--public-url URL   address of the HTTPS reverse proxy
--public-bind      listen on all interfaces
--image IMAGE      use this image
--no-up            write the files, start nothing
--help
```

Run the script again to update. The data, the configuration file, the port and
every value in `.env` stay; only an option passed now changes its value. Own Compose changes belong into `docker-compose.override.yml`.

The script waits until the server is ready and prints the address of the setup
page. A browser gives the microphone only on `localhost` or HTTPS, so for a
server in another place open the ssh tunnel it prints:

```sh
ssh -N -L 8080:localhost:8080 user@server
```

First sentence without a browser:

```sh
TOKEN=$(sudo sed -n 's/^SPEECHKIT_SERVER_TOKEN=//p' /opt/speechkit/.env)
curl -fsS -H "Authorization: Bearer $TOKEN" \
  -F audio=@sentence.wav http://localhost:8080/v1/dictation/transcribe
```

By default the generated Compose stack binds the server to `127.0.0.1:8080`.
Use `--public-bind` only when the host is intentionally exposed through a TLS
reverse proxy and bearer auth remains enabled.

Browser-facing reference files:

- `https://speechkit.cc/install-server/docker-compose.example.yml`
- `https://speechkit.cc/install-server/config.browser.example.toml`

For a browser app running on the host against a server in Docker Compose, set
`SPEECHKIT_PUBLIC_URL=http://localhost:8080`. Voice Agent session creation
returns a `ws_url` based on this public origin, not the Docker-internal service
name. WebSocket upgrades use `ws_url` plus `ws_subprotocol`.

Fresh local installs use SQLite by default at the configured data volume.
Postgres is optional for dev stacks and production operators that want a
separate database; provide `SPEECHKIT_POSTGRES_DSN` or `POSTGRES_DSN` only when
you intentionally add a Postgres service.

After install:

```sh
cd /opt/speechkit
docker compose ps
curl -fsS http://localhost:8080/healthz
curl -fsS http://localhost:8080/readyz
```

The script prints the setup page as `/setup#token=<token>`. Until the first setup
is complete the page opens without signing in, but saving always needs the token.
It answers only on `localhost`, an IP address, a LAN name or the host in
`SPEECHKIT_PUBLIC_URL`. With `--public-bind` or
a public URL it is closed; finish the setup through the API with the token.

Give the setup page an administrator:

```sh
ADMIN_PASSWORD="$(openssl rand -base64 32)"
curl -fsS -X PATCH http://localhost:8080/v1/server/settings \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d "{
    \"onboarding_complete\": true,
    \"admin_auth\": {
      \"enabled\": true,
      \"username\": \"admin\",
      \"password\": \"${ADMIN_PASSWORD}\"
    },
    \"server_auth\": {
      \"mode\": \"managed_bearer\",
      \"bearer_token_env\": \"SPEECHKIT_SERVER_TOKEN\",
      \"generate_token\": true
    }
  }"
```

Store the returned generated bearer token in the deployment environment as
`SPEECHKIT_SERVER_TOKEN`, then restart the stack. Store the generated admin
password in the operator's password manager; the server writes only a bcrypt
hash.

Bearer token:

```sh
grep '^SPEECHKIT_SERVER_TOKEN=' /opt/speechkit/.env
```
