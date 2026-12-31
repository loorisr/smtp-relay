# smtp-relay

Lightweight SMTP relay **with a queue**, written in Go. It accepts mail from your applications on port 2500, stores it on disk, and forwards it to an upstream SMTP server (Gmail, OVH, Mailjet...). If that server is unavailable, mail goes through a [backup server](#backup-servers) if you have one, or waits in the queue and is retried automatically.

- **Small:** a single static binary in a `scratch` image, about 4 MB to download and 13 MB on disk, for `linux/amd64` and `linux/arm64`.
- **Safe:** mail is on disk before the application gets its `250` reply, so a crash does not lose it.
- **Locked down:** runs as non-root, read-only and without any capability.

It uses the same port and main variables as [msmtpd-docker](https://github.com/loorisr/msmtpd-docker) and [OpenSMTPD-docker](https://github.com/loorisr/OpenSMTPD-docker): see [Coming from another image](#coming-from-another-image).

> [!WARNING]
> The relay accepts mail without authentication. Never publish port 2500 on the Internet, and see [Security](#security) for the limits of `ALLOWED_NETWORKS`.

## Quick start

Store the password in a file readable by UID 1000, the user the image runs as:

```sh
printf '%s' 'your-password' > smtp_password.txt
chmod 400 smtp_password.txt
sudo chown 1000:1000 smtp_password.txt
```

```yaml
# compose.yaml
services:
  smtp-relay:
    image: ghcr.io/loorisr/smtp-relay:latest
    container_name: smtp-relay
    restart: unless-stopped
    read_only: true
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]
    ports:
      # Only for this machine. To open it to the local network: "2500:2500".
      - "127.0.0.1:2500:2500"
    volumes:
      - queue:/data
    secrets:
      - smtp_password
    environment:
      TZ: Europe/Paris
      SMTP_HOST: smtp.example.com
      SMTP_PORT: 587
      SMTP_TLS: "on"
      SMTP_AUTH: "on"
      SMTP_USER: user@example.com
      SMTP_PASSWORD_FILE: /run/secrets/smtp_password
      SMTP_FROM: user@example.com
      # BOUNCE_TO: admin@example.com
      # Tried when the first server fails, with its own SMTP_2_PORT, SMTP_2_AUTH...
      # SMTP_2_HOST: smtp.backup.example

volumes:
  queue:

secrets:
  smtp_password:
    file: ./smtp_password.txt
```

```sh
docker compose up -d
```

Applications can then send mail without TLS or credentials, via `smtp-relay:2500` on the same Docker network or `localhost:2500` on the host.

## Environment variables

An empty variable counts as not set. `on` / `off` settings also accept `true` / `false`. The container refuses to start if a value is invalid.

### Upstream server

| Variable | Default | Description |
| --- | --- | --- |
| `SMTP_HOST` | (required) | Upstream SMTP server |
| `SMTP_PORT` | `587`, or `465` with direct TLS | Upstream SMTP server port |
| `SMTP_TLS` | `on` | `on` / `off`. Use TLS; delivery is postponed rather than falling back to plain text |
| `SMTP_STARTTLS` | `on` | `on` / `off`. With TLS, use STARTTLS (`on`) or connect directly in TLS (`off`, usually port 465) |
| `SMTP_TLS_CHECKCERT` | `on` | `on` / `off`. Verify the TLS certificate |
| `SMTP_AUTH` | `off` | `on` / `off` / `plain` / `login`. Log in to the upstream server; `on` picks the method. Requires `SMTP_TLS=on` |
| `SMTP_USER` | | Username |
| `SMTP_PASSWORD` | | Password |
| `SMTP_DOMAIN` | `localhost` | Name announced to clients and to the upstream server |

`SMTP_USER_FILE` and `SMTP_PASSWORD_FILE` read the value from a file, such as a Docker secret. A variable and its `_FILE` counterpart cannot both be set.

If the upstream certificate comes from a private authority, mount the certificate of that authority and set `SSL_CERT_FILE` to its path.

### Backup servers

To add servers to try when the first one fails, use the same variables with a number, starting at 2: `SMTP_2_HOST`, `SMTP_2_PORT`, `SMTP_2_USER`, `SMTP_2_PASSWORD_FILE`, then `SMTP_3_HOST`... There is no limit.

```yaml
SMTP_HOST: smtp.example.com
SMTP_AUTH: "on"
SMTP_USER: user@example.com
SMTP_PASSWORD_FILE: /run/secrets/smtp_password

SMTP_2_HOST: smtp.backup.example
SMTP_2_AUTH: "on"
SMTP_2_USER: other-user
SMTP_2_PASSWORD_FILE: /run/secrets/smtp_2_password
```

Declare the second password under `secrets:` like the first one, in the service and at the end of the file.

All the variables of the [table above](#upstream-server) can be numbered, except `SMTP_DOMAIN`, which is common to all servers. Each server has its own settings: those not set take their default value, not the value of the first server.

Each delivery tries the servers in order, until one accepts the mail:

| Response of a server | What happens |
| --- | --- |
| Unreachable, not ready within a minute, TLS error, login refused | The next server is tried at once. For 5 minutes, this server is only tried after the others |
| `4xx` error, sending limit reached, connection lost | The next server is tried at once, only for the recipients concerned |
| `5xx` error from the first server | Failed: the mail itself is refused, so it is not offered to the backup servers |
| `5xx` error from a backup server | The next server is tried. The mail stays in the queue until the first server gives its answer |
| No server accepted the mail | Retried later, see [Queue](#queue) |

- **Every server must accept your sender addresses.** Also add the backup servers to the SPF and DKIM records of your domain, otherwise their mail may end up in spam.
- If a connection is lost just after the mail was sent, the first server may have accepted it without the relay knowing: that mail can then arrive twice.
- Some providers report a reached sending limit with a `5xx` code. The relay recognizes those of Gmail and Google Workspace (`5.4.5`, and `5.7.1` depending on the text), and any `5.4.5` from another provider. Other `5xx` errors count as a refusal of the mail.
- The logs show which server took each mail (`upstream=`).

### Sender and headers

| Variable | Default | Description |
| --- | --- | --- |
| `SMTP_FROM` | | Envelope sender, used when the application does not give one |
| `SMTP_ALLOW_FROM_OVERRIDE` | `on` | `off`: `SMTP_FROM` always replaces the envelope sender of the application |
| `SMTP_FROM_FULL_NAME` | | Name to show when the relay sets the `From` header |
| `SMTP_SET_FROM_HEADER` | `auto` | `auto`: add a missing `From` header, `on`: always replace it, `off`: never change it |
| `SMTP_SET_DATE_HEADER` | `auto` | `auto`: add a missing `Date` header, `off`: never change it |
| `SMTP_REMOVE_BCC_HEADERS` | `on` | `on` / `off`. Remove the `Bcc` header |
| `SMTP_UNDISCLOSED_RECIPIENTS` | `off` | `on` / `off`. Replace `To`, `Cc` and `Bcc` with `To: undisclosed-recipients:;` |
| `SMTP_DSN_NOTIFY` | `off` | `off`, `never`, or a list of `failure`, `delay`, `success`. Delivery notifications to request; ignored if the upstream server does not support them |
| `SMTP_DSN_RETURN` | `off` | `off` / `headers` / `full`. Part of the mail to return in these notifications |

By default, applications choose their sender freely. To force it, for example because the upstream server only accepts your own address:

```yaml
SMTP_FROM: your-email@example.com
SMTP_ALLOW_FROM_OVERRIDE: "off" # forces the envelope sender
SMTP_SET_FROM_HEADER: "on"      # forces the From header
```

The relay also adds a `Received` header, which is used to detect mail loops. It does not contain the address of the application.

### Relay

| Variable | Default | Description |
| --- | --- | --- |
| `LISTEN_PORT` | `2500` | Port to listen on |
| `ALLOWED_NETWORKS` | private and local networks | Addresses or CIDR blocks allowed to use the relay, separated by commas |
| `MAX_MESSAGE_SIZE` | `25M` | Maximum size of a mail |
| `QUEUE_MAX_AGE` | `72h` | How long to retry before giving up |
| `QUEUE_WORKERS` | `2` | Number of simultaneous deliveries |
| `BOUNCE_TO` | | Address to notify when a mail cannot be delivered |
| `DATA_DIR` | `/data` | Directory of the queue |
| `LOG_LEVEL` | `info` | `debug` / `info` / `warn` / `error` |
| `TZ` | `UTC` | Time zone (e.g. `Europe/Paris`) |

## Queue

A `250` reply means that the mail is in the queue, not that it has been delivered. Delivery errors do not reach the application: they appear in the container logs, in `queue list` and, if `BOUNCE_TO` is set, in a mail to that address.

| Situation | Result |
| --- | --- |
| Upstream server unreachable, `4xx` error, login refused, sending limit reached (on every server, if there are [backup servers](#backup-servers)) | Retried after 1 minute, then 2, 4... up to every hour |
| `5xx` error from the server (from the first one, if there are backup servers) | Failed, only for the recipients concerned |
| Still not delivered after `QUEUE_MAX_AGE` | Failed |

Failed mail is kept for 7 days. To inspect the queue, retry or delete mail:

```sh
docker exec smtp-relay /smtp-relay queue list
docker exec smtp-relay /smtp-relay queue retry ID    # or "all" for the whole queue
docker exec smtp-relay /smtp-relay queue delete ID
```

- Keep `/data` on a volume, otherwise queued mail is lost when the container is recreated. With a host directory, first run `chown 1000:1000` on it.
- If the relay is killed right after a delivery, before it could record the result, that mail is sent twice.
- The queue is a single file, `/data/queue.db`. It does not shrink, but free space in it is reused.
- The healthcheck only verifies that the relay runs: the container stays `healthy` while the upstream servers are down.

## Security

- Runs as UID 1000 by default; use `user:` in compose to choose another one. `/data` must be writable by that user.
- Runs read-only and needs no capability. The image contains no shell, only the program and the CA certificates.
- Clients outside `ALLOWED_NETWORKS` are refused. **This is not enough to expose the port on the Internet:** depending on the network setup, Docker can show outside connections with the private address of its gateway.
- The connection from applications to the relay is not encrypted: keep it on the same machine or on a trusted network.
- A secret passed directly as a variable is readable with `docker inspect`; use the `_FILE` variants to avoid this.
- Queued mail is stored unencrypted in `/data`.

## Coming from another image

| | msmtpd-docker | OpenSMTPD-docker | smtp-relay |
| --- | --- | --- | --- |
| Queue | no | yes | yes |
| Upstream server down | error, the application must retry | queued, first retry after about 7 minutes | queued, first retry after 1 minute |
| Runs without root | yes | no | yes |
| Adds a missing `From` header | yes | no | yes |
| Maturity | based on msmtp | based on OpenSMTPD | new program |

What to check in your configuration:

- **msmtpd-docker:** `SMTP_TLS` is `off` by default there and `on` here. Add `SMTP_TLS=off` if your upstream server has no TLS.
- **OpenSMTPD-docker:** `SMTP_FROM` always replaces the envelope sender there. Add `SMTP_ALLOW_FROM_OVERRIDE=off` to keep that behavior. Its queue cannot be imported: let it empty before switching.
- **Both:** add a volume on `/data`. Only `SMTP_USER` and `SMTP_PASSWORD` have a `_FILE` variant. CRAM-MD5 and SCRAM authentication are not supported.
- **crazymax/msmtpd:** `PUID` and `PGID` are ignored, use `user:` instead. Substitution patterns such as `%U` are not supported in `SMTP_FROM`. TLS is on by default, and the default port is 587 instead of 25.

## Image tags

| Tag | Content |
| --- | --- |
| `latest`, `main` | Latest build of the `main` branch, rebuilt weekly with the latest Go fixes |
| `X.Y.Z`, `X.Y` | Build of the git tag `vX.Y.Z` |
| `<commit sha>` | Latest build of that commit |

An image is only published if the tests pass on both platforms and [Trivy](https://trivy.dev/) finds no fixable high or critical vulnerability.

## Development

Run the tests, then the relay on your machine:

```sh
go test -race ./...
SMTP_HOST=localhost SMTP_PORT=1025 SMTP_TLS=off DATA_DIR=. go run .
```

Build and test the image (requires Docker and Python 3):

```sh
docker build -t smtp-relay:test .
bash tests/smoke.sh smtp-relay:test
```

## License

AGPL-3.0: see [LICENSE](LICENSE).
