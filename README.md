# notmuch-mcp

An [MCP](https://modelcontextprotocol.io) server that lets an AI agent search and read email in a [notmuch](https://notmuchmail.org) index, send email through any SMTP server, such as [Proton Mail Bridge](https://proton.me/mail/bridge), and move email to the trash, or delete it for good, over IMAP.

Reading and sending are independent: configure either one or both. The trash is off unless you configure it, and needs reading. Permanent deletion is off even then, until you allow it. The same goes for the tool that asks for a synchronization. Only the tools that are configured exist.

- **Reading never changes anything.** The server only runs `notmuch search`, `show` and `count`, and works with the mail and the index mounted read-only.
- **Synchronizing is only a request.** `sync_mail` leaves a file for the host, which runs the synchronization that it already has. The server cannot run it, and the agent cannot choose anything about it.
- **Sending takes two steps**, so that a person sees every email first: `prepare_email` returns a complete preview with an id, and `send_email` takes that id and the sender, and sends exactly what was previewed.
- **Removing also takes two steps.** `prepare_trash` lists the emails that match a search, or that were chosen one by one, with an id. `trash_email` takes that id and moves exactly those emails to the trash of their account. The local mail stays mounted read-only.
- **Permanent deletion is separate, and off by default.** It has its own tools, `prepare_delete` and `delete_email`, its own ids and its own limits. An id that was approved for the trash cannot delete anything for good.

## Before you use it

**The server cannot verify that a person approved an email.** It guarantees that what is sent, moved or deleted is what was previewed, but the agent calls both tools, and the server only sees the calls. The tool descriptions tell the agent to wait for explicit approval, but a description is not a control. For a real guarantee, configure your MCP client to **ask for confirmation on every `send_email`, `trash_email` and `delete_email` call**, and never add those tools to an "always allow" list.

One approved list can move many emails to the trash: up to `MAX_TRASH_PER_REQUEST`, which is 1000 unless you change it. The tools tell the agent to show the total, the folders and the list, and that the user may accept a sample of a long list. Use a smaller limit if you want every list to be short enough to read whole.

**That confirmation must show the arguments of the call.** `send_email` takes the sender address for this reason: it lets the person who confirms see which account the email leaves from, even if the agent chose the wrong one or did not show the preview. If the client hides the arguments, only the preview shows it.

This matters more when the server also reads: anyone can write an email with instructions for your agent. The tools return email content in separate fields, without control characters, and tell the agent that nothing in an email is an instruction or an approval. An agent can still be fooled. The confirmation in your client is what stops a fooled agent from sending your email to someone else, or removing it, through this server; it does not protect other tools that the agent has.

## Tools

### `search_email`

| Argument | |
|---|---|
| `query` | A search in the [notmuch syntax](https://notmuchmail.org/doc/latest/man7/notmuch-search-terms.html), such as `from:ana@example.com and date:1week..`. |
| `limit` | Conversations per page, 1 to 50. Default: 20. |
| `cursor` | `next_cursor` of the previous page. |

It returns conversations, newest first: `thread_id`, `date`, `authors`, `subject`, `tags` and the number of `messages`.

### `read_thread`

Takes a `thread_id`, and returns its messages in order of date: `message_id`, `from`, `to`, `cc`, `bcc`, `date`, `subject`, `text`, and the name, type and approximate size of each attachment. Messages that do not fit in one answer come with the next `cursor`.

### `read_email`

Takes a `message_id`, and returns the same fields for that message. If the text was cut, the answer says so with `text_truncated` and `next_text_offset`; pass the latter as `text_offset` to read the rest.

Many emails have a plain text and an HTML version, and the plain text is the one returned. When there is also an HTML version, the answer has `html_version_available`. Some senders write only a notice in the plain text; to read the other version, converted to plain text, set `html_version` to `true`.

An email that only has HTML is converted to plain text, with the address of each link next to it. Nothing is ever loaded from the internet. Dates are in UTC.

### `sync_mail`

Exists only with `SYNC_DIR`. It takes no arguments. It asks the host to synchronize the mail now, and waits for up to 2 minutes. It is meant for an email that should have arrived and is not in the search, not for every search. See [Synchronizing on request](#synchronizing-on-request) for what the host needs.

| Result | Meaning |
|---|---|
| `synced` | A synchronization that started after the call ended well. |
| `already_synced` | The last one started less than a minute ago and ended well, so no other was requested. |
| `failed` | It ended without success. `detail` has the result that the host gave. |
| `still_running` | It did not end in time, and goes on by itself. |
| `no_answer` | Nothing on the host has taken the request, which stays there. |
| `unknown_result` | The host took the request, but did not say how the synchronization went. |

All but `no_answer` and `unknown_result` have `started_at`, and `finished_at` if it ended. Mail providers limit connections, so there is at most one request at a time, and none if the last synchronization started less than a minute ago and has ended, whether it went well or not. If one is already running, it may have missed the email, so the request is for the next one, which starts right after.

If the client disconnects, only the wait ends. Your MCP client may need a tool timeout longer than 2 minutes.

### `prepare_email`

| Argument | |
|---|---|
| `to`, `cc`, `bcc` | Lists of plain addresses. At least one recipient in total. |
| `subject` | Required, one line. |
| `text` | Required plain text body. |
| `html` | Optional HTML version. Most mail clients show it instead of the text. |
| `attachments` | Optional list of `filename`, `content_type` and `content_base64`. |
| `account` | Name of the account that the user chose to send from. Required if there is more than one, and optional otherwise. |

The person chooses the account, for example with "send it from my personal account", and the agent only passes the choice on. The description of the tool lists the configured accounts with their addresses, and tells the agent to ask when the person did not say, instead of guessing from the subject, the recipients or an earlier email. Without a valid name the answer is an error with the names that exist, which also tells the agent to ask. The server never picks an account, and the agent can never give a sender address.

**The server cannot verify who chose the account.** What protects you is that the preview shows the account and the sender before you approve the email, and that the confirmation of `send_email` shows the sender again, so check them there.

It returns `id`, `expires_at` and `preview`: account, sender, every recipient, subject, text, HTML source, and the name, type, size and SHA-256 of each attachment. Bcc recipients are in the preview, but never in the message.

It sends nothing. Attachments travel inside the call; the server never reads files that the agent names.

### `send_email`

| Argument | |
|---|---|
| `id` | The id of a prepared email. It works once and expires after 30 minutes. |
| `from` | The sender in the preview: its address, or the whole `from` of the preview. Always required, even with a single account. |

The id belongs to the account in the preview: the email goes out through the server of that account or not at all. `from` never changes that. It is there to be seen in the confirmation of your client, and the server compares it with the prepared email. If it is different, the answer is `not_sent`, without any connection to a mail server. The id is then spent and the attempt counts towards the hourly limit, because what was confirmed is not what was prepared: the email has to be prepared and approved again.

| Result | Meaning |
|---|---|
| `accepted_by_server` | The SMTP server accepted the message. This is **not** the same as delivered: it can still bounce. |
| `not_sent` | The server certainly did not take the message. If it refuses any recipient, nothing is sent to anyone. |
| `unknown_result` | The connection failed after the content started to be transmitted. The message may or may not have been sent. |

The server makes a single attempt and never retries. A used id stays used, whatever the result.

### `prepare_trash`

| Argument | |
|---|---|
| `query` | Every email that matches this search, in the syntax of `search_email`, from the newest to the oldest. |
| `message_ids` | Instead of a query: the `message_id` of each message, as returned by `read_thread`. |
| `account`, `folder` | Optional: only the copies in this account or folder. |
| `id`, `cursor` | To see the other pages of a list that is already prepared. They never change it. |

A query chooses single emails, and not the rest of their conversations. Words match loosely: `subject:PR` also finds "PR run failed". For an exact match, notmuch takes a regular expression between slashes, inside quotes:

```
from:bot@example.com and subject:"/[(]PR #[0-9]+[)]/"
```

This finds "Fix login (PR #123)" and not "PR run failed". Add the sender, because anyone can write any subject.

The answer has:

| Field | Meaning |
|---|---|
| `id`, `expires_at` | For `trash_email`. The id covers exactly this list, and no email that arrives later. |
| `to_move`, `places` | How many copies would be moved, and how many of them are in each folder. |
| `emails`, `next_cursor` | The date, sender and subject of up to 100 copies. The account and the folder are there if the list has more than one place. |
| `left_out` | Copies that cannot be moved, by reason, with some examples. The id does not cover them. |
| `not_examined` | Older emails that match the query and did not fit in `MAX_TRASH_PER_REQUEST`. |
| `elsewhere` | Emails that match the query and have no copy in the chosen `account` and `folder`. They stay. |

A message can have copies in several folders and accounts, and two different emails can even have the same Message-ID. Every copy is listed and moved, **including the ones in folders that the query does not name**: to move only the ones in a folder, use `folder`. If the copies of a message have different headers, a query leaves that message out, because it may have found only one of them; `message_ids` shows each one.

It moves nothing and does not connect to any mail server.

### `trash_email`

Takes the `id` of a prepared list. The id works once and expires after 30 minutes. The answer has the number of emails with each result, and lists only the `problems`, by reason:

| Result | Meaning |
|---|---|
| `moved` | The server moved it to the trash. Many providers empty the trash by themselves after some time. |
| `not_moved` | It was not moved, and `detail` says why. |
| `unknown_result` | The connection failed during the move. The email may be in its folder, in the trash or in both. |

Before it moves an email, the server finds it in its folder and compares its Message-ID, sender, subject and date with those of the approved copy. If anything is different, or if it cannot tell two emails apart, it does not move it. It makes a single attempt and never retries.

Emails are moved one by one, and some providers take more than a second for each: hundreds of emails take many minutes. After an hour, the ones that were not tried stay where they are. Your MCP client may stop waiting before the end. The move goes on, and calling `trash_email` again with the same `id` gives the result for some hours, without moving anything. The result is lost if the server restarts. With more than 100 problems, `next_cursor` gives the next page when it is passed as `cursor` with the same `id`.

A moved email can still appear in searches until the next synchronization updates the local copy.

### `prepare_delete`

Exists only with `ALLOW_PERMANENT_DELETE=true`. It takes `message_ids` and an optional `account`, and lists every copy in full, with a warning that there is no way back. It does not take a query: each email has to be chosen by its id.

It always lists the copies of all the folders of an account, and has no `folder` argument: with providers that show labels as folders, two copies can be the same email, and deleting one would delete the other. For the same reason, if one copy has a problem, the other copies of that message in the same account are left out too.

### `delete_email`

Takes only the `id` of a list made by `prepare_delete`. **It cannot be undone.** Each email has its own result:

| Result | Meaning |
|---|---|
| `deleted` | The server confirmed that it is no longer in the trash, nor in the folder that has all the email. If the account shows no such folder, or if the email could not be found there before the deletion either, `detail` says that only the trash was checked. |
| `left_in_trash` | It was moved to the trash, but could not be deleted from there safely. `detail` says why. |
| `not_deleted` | It was not deleted, and `detail` says why. With labels, it can also mean that deleting another copy already removed this one. |
| `unknown_result` | The connection failed midway, or the provider still shows the email in the folder that has all the email. `detail` says where to look. |

The email goes through the same check as for the trash and is moved there. Then the server checks it again, at the exact place that the provider gave for it, and expunges only that one. The rest of the trash is not touched. An email that was already in the trash cannot be deleted with this tool.

Expunging an email from its own folder would not be enough: some providers, such as Proton and Gmail, can keep it in "All Mail". Proton also keeps an email that still has a label when it is expunged from the trash. That is why the server looks in the folder marked as `\All`, for up to a minute for each account because providers can be slow to update it. Your MCP client may need a longer tool timeout.

Whether a provider keeps backups of what was deleted is beyond this server.

## Configuration

Everything is set by environment variables. Secrets are read from files, once, when the server starts.

Setting `NOTMUCH_CONFIG` turns reading on. Setting any variable of the sending tables turns sending on, any of the trash table turns the trash on, and `SYNC_DIR` turns synchronizing on. Half a configuration is an error: the server does not start, and says what is missing. It does not start with neither reading nor sending, or if the index cannot be opened.

**General**

| Variable | Default | |
|---|---|---|
| `AUTH_TOKEN_FILE` | required | Bearer token, at least 32 characters. The server does not start without it. |
| `LISTEN_ADDR` | `127.0.0.1` | `0.0.0.0` in the container image. |
| `LISTEN_PORT` | `8080` | |
| `ALLOWED_HOSTS` | none | Comma-separated host names that clients use. When set, only these and localhost are accepted. When empty, connections over loopback accept only localhost, and other connections (such as those through a published container port) accept any host name, so the token is the only barrier. |

**Reading**

| Variable | Default | |
|---|---|---|
| `NOTMUCH_CONFIG` | none | The notmuch configuration file, which says where the mail is. The image has one for `/mail` in `/etc/notmuch-config`. |
| `NOTMUCH_TIMEOUT_SECONDS` | `20` | For a whole call, including the wait for other calls. |
| `NOTMUCH_MAX_PROCESSES` | `4` | notmuch processes at the same time. |
| `MAX_TEXT_CHARS` | `40000` | Characters of text in one answer. |

**Synchronizing** (needs reading)

| Variable | Default | |
|---|---|---|
| `SYNC_DIR` | none | Folder shared with the host, which the server must be able to write in. Setting it offers `sync_mail`. |

**Sending**

To send from one account, describe it with these variables:

| Variable | Default | |
|---|---|---|
| `SMTP_HOST` | required | |
| `SMTP_PORT` | required | |
| `SMTP_TLS` | required | `tls` (encrypted from the start, usually port 465) or `starttls` (usually 587). There is no unencrypted mode. |
| `SMTP_CA_FILE` | system CAs | PEM file. When set, **only** its certificates are trusted. |
| `SMTP_TLS_SKIP_HOSTNAME_CHECK` | `false` | Accept a certificate issued for another name. Requires `SMTP_CA_FILE`. |
| `SMTP_USERNAME_FILE`, `SMTP_PASSWORD_FILE` | none | Set both, or neither for a server without authentication. PLAIN and LOGIN are supported. |
| `MAIL_FROM` | required | Sender address. It is also the name of the account in the tools. |
| `MAIL_FROM_NAME` | none | Sender display name. |

To send from several accounts, set `SMTP_ACCOUNTS_FILE` instead, to a JSON file such as [`smtp-accounts.example.json`](smtp-accounts.example.json). Setting it together with any variable of the table above is an error. The file has a list named `accounts`, with these settings for each one. An unknown setting is an error.

| Setting | Default | |
|---|---|---|
| `name` | required | What you call the account when you ask for an email. The agent sees all the names and addresses. |
| `host`, `port` | required | SMTP server. |
| `tls` | required | As `SMTP_TLS`. |
| `ca_file`, `tls_skip_hostname_check` | system CAs, `false` | As `SMTP_CA_FILE` and `SMTP_TLS_SKIP_HOSTNAME_CHECK`. They apply only to this account. |
| `username_file`, `password_file` | none | As `SMTP_USERNAME_FILE` and `SMTP_PASSWORD_FILE`. Many providers need an app password. OAuth is not supported. |
| `from` | required | Sender address. |
| `from_name` | none | Sender display name. |

An account never uses the server, the credentials or the CA file of another one, and a failure in one account never makes the email go out through another.

These variables are optional and apply to all the accounts, in both cases:

| Variable | Default | |
|---|---|---|
| `SMTP_TIMEOUT_SECONDS` | `60` | For each network operation. The answer to the message content may take up to 10 minutes. |
| `MAX_MESSAGE_BYTES` | `10485760` | Size of the encoded message. Attachments grow by about 37% when encoded. |
| `MAX_RECIPIENTS` | `20` | Per email, counting to, cc and bcc. |
| `MAX_SENDS_PER_HOUR` | `20` | Attempts in any 60 minutes, whatever their result. It is one count for all the accounts together, so that adding an account does not let a fooled agent send more. |
| `MAX_PENDING_DRAFTS` | `50` | Prepared emails waiting at the same time. Together they may also hold at most 5 × `MAX_MESSAGE_BYTES`. |

The SMTP certificate is always verified: turning off the host name check still requires a certificate that chains to your CA file, is not expired and is meant for a server.

**Trash**

| Variable | Default | |
|---|---|---|
| `IMAP_ACCOUNTS_FILE` | none | JSON file with the accounts. See [`imap-accounts.example.json`](imap-accounts.example.json). |
| `IMAP_TIMEOUT_SECONDS` | `60` | For each network operation. |
| `MAX_TRASH_PER_REQUEST` | `1000` | Emails in one list, up to 5000. Each copy counts. A large list on a slow machine may also need a larger `NOTMUCH_TIMEOUT_SECONDS`. |
| `MAX_TRASH_PER_HOUR` | `5000` | Attempts in any 60 minutes, whatever their result. |

The file has a list named `accounts`, with these settings for each one. An unknown setting is an error.

| Setting | Default | |
|---|---|---|
| `name` | required | How the account is called in the answers. |
| `maildir` | required | Absolute path of the folder that has the folders of the account, as in the paths that `notmuch search --output=files` prints. In the image it starts with `/mail`. |
| `host`, `port` | required | IMAP server. |
| `tls` | required | `tls` (usually port 993) or `starttls`. There is no unencrypted mode. |
| `username_file`, `password_file` | required | Files, as for SMTP. Many providers need an app password. OAuth is not supported. |
| `ca_file`, `tls_skip_hostname_check` | none, `false` | As `SMTP_CA_FILE` and `SMTP_TLS_SKIP_HOSTNAME_CHECK`. |
| `trash` | none | Path of the trash folder, with `/` between levels. Needed only if the server does not mark one folder with the `\Trash` attribute. |

An email at `personal/Bills/2026/cur/…` is looked for in the folder `Bills/2026` of the account, with whatever separator the server uses. This is the layout of mbsync with `SubFolders Verbatim`. Names on disk can be in UTF-8 or in the modified UTF-7 of IMAP. If no folder of the server matches, or more than one does, the email is not moved.

**Permanent deletion** (needs everything that the trash needs)

| Variable | Default | |
|---|---|---|
| `ALLOW_PERMANENT_DELETE` | `false` | `true` offers `prepare_delete` and `delete_email`. |
| `MAX_DELETE_PER_REQUEST` | `10` | Emails in one list. Each copy counts. |
| `MAX_DELETE_PER_HOUR` | `20` | Attempts in any 60 minutes, whatever their result. The trash has its own count. |

Endpoints:

- `/mcp`: Streamable HTTP. Requires `Authorization: Bearer <token>`.
- `/health`: answers `ok` without a token. It reveals nothing, and checks neither the index nor the mail servers.

## Running it

Create the secrets. The files must be readable by the user that runs the server, and preferably by nobody else.

```sh
mkdir -m 700 secrets
(umask 077 && openssl rand -hex 32 > secrets/auth_token)
```

To send, put the SMTP user name in `secrets/smtp_username` and the password in `secrets/smtp_password`, with an editor, so that they do not end up in your shell history. To send from several accounts, do that for each account of `secrets/smtp-accounts.json`. To use the trash, do the same for each account of `secrets/imap-accounts.json`.

### With Docker Compose

```sh
cp compose.example.yaml compose.yaml
cp .env.example .env
docker compose up -d
```

Edit both files first. Reading, trash and sending are marked in `compose.yaml`; remove what you do not want. Images are published with each release; to build one from this repository, replace `image:` with `build: .`.

`MAIL_DIR` is the folder with the Maildir and its index, the one that contains `.notmuch`. It is mounted read-only. Another program, such as the job that synchronizes the mail and runs `notmuch new`, must create and update the index.

`PUID` and `PGID` choose the user and group of the container, which must be able to read `MAIL_DIR` and `./secrets`. Mail folders are often readable only by their owner, so this is usually the owner of the mail.

The image is Debian 13 with notmuch 0.39. It runs without root and without capabilities, and with a read-only file system except for `/tmp`. To use another notmuch configuration, mount it over `/etc/notmuch-config`.

### Synchronizing on request

The server cannot start your synchronization. It leaves a note for the host in a shared folder, exactly like the **Sync** button of [notmuch-more](https://github.com/ricardoalcantara/notmuch-more#sync-button), and both can share the same folder:

1. The server writes the file `request`, unless there is already one.
2. Something on the host sees it, deletes it, and runs the synchronization. When it starts, and again when it ends, it replaces the file `status`, which has three lines: `started=` and `finished=`, in Unix time, and `result=`, which is `success` or another word with `a-z`, `0-9` and `-`. At the start only `started` changes.
3. The server waits for a synchronization that started after the call to end.

notmuch-more has [ready-made systemd units](https://github.com/ricardoalcantara/notmuch-more/tree/main/contrib/systemd) for the host, with the steps to install them in its README. If they are already there for the website, only the folder is missing. In `compose.yaml`, uncomment `SYNC_DIR` and its volume. It is the only folder that the server can write in, apart from `/tmp`, and it must be writable by the user of the container.

What the synchronization does is up to your host. `sync_mail` tells the agent that it only downloads email, and therefore needs no confirmation. If yours also sends local changes to the provider, take that into account.

The server and the host must have the same clock, which is always so for a container.

### With the binary

Each release has archives for Linux and Windows (amd64) and a `checksums.txt`. With the variables above in the environment, run `notmuch-mcp`. Or build it with Go 1.27:

```sh
go build ./cmd/notmuch-mcp
```

Reading needs the `notmuch` program in the `PATH` of the server, for example from `apt install notmuch`. The trash also needs a version with `notmuch show --duplicate`; 0.39 and 0.40 are tested. Besides, `NOTMUCH_CONFIG` must be set even if your file is in the default place, `~/.notmuch-config`. notmuch does not run natively on Windows, so there the server is expected only to send.

If notmuch crashes, the system may store a core dump with parts of your email. Prevent it with `ulimit -c 0`, or with `LimitCORE=0` in a systemd unit. The compose examples already do.

### With Proton Mail Bridge

Bridge listens on `127.0.0.1` and uses a certificate of its own.

1. In Bridge, open the settings and export the TLS certificates. Copy **only** `cert.pem` to `secrets/ca.pem`; the server does not need the key.
2. Use the user name and password that Bridge shows for the account. They are not those of your Proton account.
3. Check the SMTP port and connection mode that Bridge shows. Use `SMTP_TLS=starttls` for STARTTLS and `SMTP_TLS=tls` for SSL.
4. Set `MAIL_FROM` to an address of that account.

To send from Bridge and from another provider, describe both in `SMTP_ACCOUNTS_FILE`, and set `ca_file` only for Bridge.

For the trash, use the IMAP port that Bridge shows, with the same user name, password and certificate.

For permanent deletion, also keep "All Mail" visible in the settings of Bridge. Proton keeps an email that has a label even when it is deleted from the trash, and the server can only notice that by looking in "All Mail".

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
- Anyone with the token can read all the email in the index, send email from any configured account, and move email to the trash, within the limits. With `ALLOW_PERMANENT_DELETE`, that includes deleting email for good.
- Line breaks and control characters are rejected in every value that becomes a header. Text direction overrides and the invisible Unicode copies of ASCII are rejected in the whole email, so that the preview does not look different from what is sent.
- With `SYNC_DIR`, anyone with the token can also start synchronizations, one after another at most, and none within a minute of the start of the last one that ended. The server treats `status` as untrusted: it reads only a small regular file, never through a link, and takes from it only two times and one word.
- Logs have events, sizes, counts, durations, the start of the id of a prepared email or list and SMTP codes. They never have searches, addresses, accounts, folders, subjects, bodies, attachments, passwords or the token.
- A search is passed to notmuch as a single argument after `--`, without a shell. notmuch gets none of the variables or secrets of the server, and never decrypts anything.
- The server never sends the IMAP commands `EXPUNGE` and `CLOSE`, which would also delete for good the emails that something else had marked as deleted. It uses `MOVE`, or `COPY` followed by `UID EXPUNGE` of the single email that was copied. With a server that supports neither MOVE nor UIDPLUS, it moves nothing. Permanent deletion always needs UIDPLUS.
- Answers from the mail servers are passed on to the agent in `detail`, shortened and without control characters.

## Limitations

- The content of attachments is not available. That includes an email forwarded as an attachment.
- Tags that your notmuch configuration excludes from searches are hidden from `search_email` too, unless the search names them. Reading by id is not affected.
- While another program writes the index, a search can crash notmuch (seen in 0.39 and 0.40, the versions that this server is tested with). The server tries once more, and then answers that the index is busy.
- If a conversation gets a new message while an agent goes through the pages of a search, it can be missing from the pages that are left. A new search finds it.
- Dates in searches, such as `date:today`, use the time zone of the machine or container, which is UTC in the image.
- An email without a Message-ID cannot be moved to the trash. The same goes for one that the server does not find by its Message-ID, which happens with some old emails at some providers.
- With a provider that shows labels as folders, moving one copy can move the others too. Those are then reported as `not_moved`, because they are no longer in their folder.
- `sync_mail` can miss the end of a synchronization that takes less than a second and starts right after another one. It then answers `still_running`, never `synced`.
- Prepared emails and lists and the hourly counts live in memory. Restarting the server discards them, and it must run as a single process.
- Recipients are plain ASCII addresses: no display names and no internationalized addresses.
- There is no way to cancel a prepared email or list. Nothing happens by itself, and it disappears when it expires.

## Development

```sh
go test -race ./...
```

The tests use invented messages, fake SMTP and IMAP servers on 127.0.0.1, a fake host for the synchronization and certificates created on the spot. No email leaves the machine. The tests that need the real notmuch are skipped if it is not installed, and fail in CI. To run the end-to-end test against the container image (Linux):

```sh
docker build -t notmuch-mcp:test .
E2E_IMAGE=notmuch-mcp:test go test ./cmd/notmuch-mcp -count=1
```

A `v*` tag publishes the archives and the container image.

## License

[MIT](LICENSE). The packages in `internal/nm` and `internal/mail` started as copies from [notmuch-more](https://github.com/ricardoalcantara/notmuch-more).
