# Modd Hosting controller

Build and test:

```sh
./build.sh test
VERSION=1.0.0 COMMIT=abc123 BUILD_DATE=2026-07-30T00:00:00Z ./build.sh
```

Always use `./build.sh`. It disables CGO and verifies that the result does not
depend on a build-host dynamic loader. If an existing binary reports
`cannot execute: required file not found`, run `./build.sh check`; then rebuild
it.

Install the binary, `config.example.toml`, and systemd unit.
Create the token with `openssl rand -hex 32`, restrict secret files to root,
configure the local root and intermediate CA files under `[certificates]`,
and expose the HTTP listener only to a Caddy proxy. Caddy must provide an HTTPS
certificate trusted by the WHMCS host. Confirm the image's mounts against
`docs/container-runtime.md` before provisioning.

For image pulls, set `docker.image_repository` to the Docker Hub
`namespace/repository`. `POST /v1/image/pull` with an empty `version` finds the
most recently pushed `v*` tag. A non-empty value pulls that exact tag. Before
downloading either tag, the controller runs the equivalent of `docker image
prune -a`. This removes images across all repositories on the Docker host that
have no associated container. A prune failure stops the pull. The endpoint
returns `202` immediately. `GET /v1/image/pull` reports its in-memory
pending, completed, or failed state. Private tag discovery reuses the Docker
CLI username and password or access token configured by `docker login`.
Image pulls time out after `docker.pull_timeout`, which defaults to 30 minutes
when omitted.

The example binds to `127.0.0.1`. For containerized Caddy, use host networking
or bind the controller to a firewall-restricted address on Caddy's network.

Run the release candidate lifecycle test against a disposable host with
passwordless sudo:

```sh
./e2e/run-remote.sh moddadmin@192.168.252.10 /path/to/ssh-key ./controller
```

The test installs the candidate, builds a tiny scratch image, and verifies
provisioning, host ownership, the container UID/GID, termination, and purge.
It also replaces unhealthy provisioning, resume, and upgrade candidates without
waiting for health failure, and aborts pending deployments with suspend or terminate.
Set `CONTROLLER_PATH`, `API_URL`, `TOKEN_PATH`, `SITE_ROOT`, `IMAGE_VERSION`,
or `SERVICE_ID` when the test host differs from the playbook layout.

Back up `/var/lib/modd-hosting/services` and
`/var/lib/modd-hosting/tombstones`; site data follows the ZFS pool's normal
snapshot and replication policy.

## Browser status monitoring

The WHMCS server creates a one-hour browser token with
`POST /v1/services/{id}/monitor-token`, authenticated by the controller bearer
credential and a JSON body containing the WHMCS HTTPS `origin`. The browser
then connects to `wss://controller/v1/services/{id}/status/ws` with two
`Sec-WebSocket-Protocol` values: `modd-monitor` and that token. Its automatic
`Origin` header must match the token.

The socket sends a full `status` snapshot immediately, then only when the
repository, Docker, or Caddy view changes. It polls once per second, has no
history, and closes normally after sending the final `deleted` snapshot. See
`openapi.yaml` for the handshake and snapshot schemas.

WHMCS can supply optional `matomo_id` on Provision/Deploy and Resume. The controller
persists and reuses it for container environment delivery; omission preserves it
and 0 clears it. See [container runtime](docs/container-runtime.md#matomo-site-id).

## Bandwidth reporting

Configure the optional `[bandwidth]` section in `config.example.toml` with the
WHMCS timezone, a host path to the Caddy log, and a persistent SQLite path.
`modd-host-playbook` configures the writer and paths when bandwidth is enabled.
For a standalone install, add a global Caddy logger with
`include http.log.access.modd_bandwidth`. Write to a private shared `.log` file
and use Caddy's filter encoder wrapping JSON with `time_format rfc3339_nano`.
Retain `ts`, `logger`, `request.host`, `bytes_read`, and `size` and remove
client addresses, URIs, headers, and TLS details. Set `roll_minutes 0`,
`roll_size 16MiB`, `roll_uncompressed`, `roll_keep 128`, and `roll_keep_for 72h`.
Use a dedicated directory since the controller removes consumed rotations.

The controller adds this logging to its generated proxy routes and collects
the log every minute. `GET /v1/usage/bandwidth` returns today's totals and
month-to-date totals by service and hostname. The SQLite database stores
365 completed local days plus today. History starts when collection is enabled.
Back up the database with the controller state. A detected log gap makes that
month unavailable for import. Collector errors appear in the controller log.

Enable **Update Usage Statistics** in WHMCS to import the month-to-date
download total for the live domain, `www`, and staging. Use a product with
overage billing disabled when piloting usage reporting.
