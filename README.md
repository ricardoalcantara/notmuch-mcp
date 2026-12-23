# smtp-send-mcp

An [MCP](https://modelcontextprotocol.io) server that lets an AI agent send email through any SMTP server, such as [Proton Mail Bridge](https://proton.me/mail/bridge). It only sends: it cannot read or search a mailbox.

Sending takes two steps, so that a person sees every email first:

1. **`prepare_email`** validates the email, sends nothing, and returns a complete preview with an id.
2. **`send_email`** takes only that id and sends exactly what was previewed. The id works once and expires after 30 minutes.

## What approval does and does not guarantee

The server guarantees that what is sent is what was previewed. It **cannot verify that a person approved it**: the agent calls both tools, and the server only sees the calls. The tool description tells the agent to wait for explicit approval, but a description is not a control.

For a real guarantee, configure your MCP client to **ask for confirmation on every `send_email` call**, and never add that tool to an "always allow" list.

## Tools

### `prepare_email`

| Argument | |
|---|---|
| `to`, `cc`, `bcc` | Lists of plain addresses. At least one recipient in total. |
| `subject` | Required, one line. |
| `text` | Required plain text body. |
| `html` | Optional HTML version. Most mail clients show it instead of the text. |
| `attachments` | Optional list of `filename`, `content_type` and `content_base64`. |

It returns `id`, `expires_at` and `preview`: sender, every recipient, subject, text, HTML source, and the name, type, size and SHA-256 of each attachment. Bcc recipients are in the preview, but never in the message.

The sender is fixed by the configuration. Attachments travel inside the call; the server never reads files that the agent names.

### `send_email`

| Result | Meaning |
|---|---|
| `accepted_by_server` | The SMTP server accepted the message. This is **not** the same as delivered: it can still bounce. |
| `not_sent` | The server certainly did not take the message. If it refuses any recipient, nothing is sent to anyone. |
| `unknown_result` | The connection failed after the content started to be transmitted. The message may or may not have been sent. |

The server makes a single attempt and never retries. A used id stays used, whatever the result.

## Configuration

Everything is set by environment variables. Secrets are read from files, once, when the server starts.

| Variable | Default | |
|---|---|---|
| `SMTP_HOST` | required | |
| `SMTP_PORT` | required | |
| `SMTP_TLS` | required | `tls` (encrypted from the start, usually port 465) or `starttls` (usually 587). There is no unencrypted mode. |
| `SMTP_CA_FILE` | system CAs | PEM file. When set, **only** its certificates are trusted. |
| `SMTP_TLS_SKIP_HOSTNAME_CHECK` | `false` | Accept a certificate issued for another name. Requires `SMTP_CA_FILE`. |
| `SMTP_USERNAME_FILE`, `SMTP_PASSWORD_FILE` | none | Set both, or neither for a server without authentication. PLAIN and LOGIN are supported. |
| `SMTP_TIMEOUT_SECONDS` | `60` | For each network operation. The answer to the message content may take up to 10 minutes. |
| `MAIL_FROM` | required | Sender address. |
| `MAIL_FROM_NAME` | none | Sender display name. |
| `AUTH_TOKEN_FILE` | required | Bearer token, at least 32 characters. The server does not start without it. |
| `LISTEN_ADDR` | `127.0.0.1` | `0.0.0.0` in the container image. |
| `LISTEN_PORT` | `8080` | |
| `ALLOWED_HOSTS` | none | Comma-separated host names that clients use. When set, only these and localhost are accepted. When empty, connections over loopback accept only localhost, and other connections (such as those through a published container port) accept any host name, so the token is the only barrier. |
| `MAX_MESSAGE_BYTES` | `10485760` | Size of the encoded message. Attachments grow by about 37% when encoded. |
| `MAX_RECIPIENTS` | `20` | Per email, counting to, cc and bcc. |
| `MAX_SENDS_PER_HOUR` | `20` | Attempts in any 60 minutes, whatever their result. |
| `MAX_PENDING_DRAFTS` | `50` | Prepared emails waiting at the same time. Together they may also hold at most 5 × `MAX_MESSAGE_BYTES`. |

The certificate is always verified: turning off the host name check still requires a certificate that chains to your CA file, is not expired and is meant for a server.

Endpoints:

- `/mcp`: Streamable HTTP. Requires `Authorization: Bearer <token>`.
- `/health`: answers `ok` without a token. It reveals nothing and does not check the SMTP server.

## Running it

Create the secrets. The files must be readable by the user that runs the server, and preferably by nobody else.

```sh
mkdir -m 700 secrets
(umask 077 && openssl rand -hex 32 > secrets/auth_token)
```

Put the SMTP user name in `secrets/smtp_username` and the password in `secrets/smtp_password`, with an editor, so that they do not end up in your shell history.

### With Docker Compose

```sh
cp compose.example.yaml compose.yaml
cp .env.example .env
docker compose up -d
```

Edit `.env` first. `PUID` and `PGID` choose the user and group of the container, which must be able to read `./secrets`. Images are published with each release; to build one from this repository, replace `image:` with `build: .` in `compose.yaml`. The image has no shell, runs without root, and works with a read-only file system and no capabilities.

### With the binary

Each release has archives for Linux and Windows (amd64) and a `checksums.txt`. With the variables above in the environment, run `smtp-send-mcp`. Or build it with Go 1.27:

```sh
go build ./cmd/smtp-send-mcp
```

### With Proton Mail Bridge

Bridge listens on `127.0.0.1` and uses a certificate of its own.

1. In Bridge, open the settings and export the TLS certificates. Copy **only** `cert.pem` to `secrets/ca.pem`; the server does not need the key.
2. Use the user name and password that Bridge shows for the account. They are not those of your Proton account.
3. Check the SMTP port and connection mode that Bridge shows. Use `SMTP_TLS=starttls` for STARTTLS and `SMTP_TLS=tls` for SSL.
4. Set `MAIL_FROM` to an address of that account.

On the same Linux machine, start from [`compose.proton-bridge.example.yaml`](compose.proton-bridge.example.yaml). Bridge's certificate is issued for `127.0.0.1`, so the host name check can stay on. If you reach Bridge by another name or address, set `SMTP_TLS_SKIP_HOSTNAME_CHECK=true` and keep `SMTP_CA_FILE`.

### Connecting a client

Any MCP client that supports Streamable HTTP and custom headers works. For example:

```json
{
  "mcpServers": {
    "email": {
      "type": "http",
      "url": "http://127.0.0.1:8080/mcp",
      "headers": { "Authorization": "Bearer YOUR_TOKEN" }
    }
  }
}
```

## Security notes

- **The token travels in clear text over plain HTTP.** Keep the server on localhost or a private network, or put a reverse proxy with HTTPS in front of it and add its name to `ALLOWED_HOSTS`.
- Anyone with the token can prepare and send email as the configured sender, within the limits.
- Line breaks, control characters and text direction overrides are rejected in every value that becomes a header.
- Logs have events, sizes, counts, the start of an id and SMTP codes. They never have addresses, subjects, bodies, attachments, the password or the token.
- Answers from the SMTP server are passed on to the agent in `detail`, shortened and without control characters.

## Limitations

- Prepared emails and the hourly count live in memory. Restarting the server discards both, and it must run as a single process.
- Recipients are plain ASCII addresses: no display names and no internationalized addresses.
- There is no way to cancel a prepared email. It is never sent by itself and disappears when it expires.

## Development

```sh
go test -race ./...
```

The tests use a fake SMTP server on 127.0.0.1 and certificates created on the spot. No email leaves the machine. To run the end-to-end test against the container image (Linux):

```sh
docker build -t smtp-send-mcp:test .
E2E_IMAGE=smtp-send-mcp:test go test ./cmd/smtp-send-mcp -count=1
```

A `v*` tag publishes the archives and the container image.

## License

[MIT](LICENSE)
