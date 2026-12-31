# Architecture

Status: draft, 2026-12-29. The libraries and the storage design were tested in [M0](spikes.md). Everything up to M4 is written; scaling out and replication to S3 are a plan.

Holub is a small self-hosted mail server in one Go binary. It does few things and does them well: receive and send mail directly, serve IMAP and JMAP, and give people a fast, good-looking web interface.

## Principles

- **Small.** Every feature has to earn its code. If a library does it well, use the library; if nobody needs it yet, leave it out.
- **One way to do each thing.** One store, one config file, one binary, no external services.
- **Standard protocols over custom ones.** IMAP and SMTP for existing clients, JMAP for new ones. No proprietary API.
- **The web UI is a first-class client.** Designed with care, not an admin panel with a mail tab.

## What Holub is not

Not a relay, not a bulk sender, not groupware. Not highly available either: a restarting pod is a short pause, not a failover (see [Scaling](#scaling)). No Drive, video, AI agents or plugin system. No Outlook autodiscover, no POP3, no Sieve in the first release.

## Overview

```
 :25, :465, :587 ──▶ smtp ──▶ store ◀── imap ◀── :993
                       │        ▲
                       ▼        │
                    outbound    └── web (UI + JMAP + well-known) ◀── :8080 behind ingress
                       │
                       ▼
                  remote MX
```

Packages around one store, all under `internal/`:

| Package | Role |
|---|---|
| `store` | The only place data lives: accounts, mailboxes, messages, change log, search. Publishes changes to subscribers in the process (IMAP IDLE, JMAP push, web SSE) |
| `smtp` | Port 25 (MX) and submission (465, 587) in one package with two policies: inbound checks SPF/DKIM/DMARC, submission authenticates and signs |
| `outbound` | Durable queue and delivery to remote MX hosts, retries, bounces |
| `imap` | IMAP server over `store`. Each session keeps its own list of the open mailbox and follows the change log, so sessions share no state |
| `discovery` | HTTP: autoconfig, Apple profile, MTA-STS policy |
| `web` | HTTP: web interface |
| `jmap` | HTTP: JMAP |
| `message` | Reads and writes messages: text, HTML, attachments. Makes HTML mail safe to show |

Plus `address`, `config` and `cmd/holub` (`serve`, `admin`, `dns`, `import`, `backup`, `restore`).

The web UI calls `store` directly, not JMAP over HTTP. JMAP is a thin protocol layer over the same calls.

## Libraries

Holub writes the server logic and reuses tested protocol code:

| Need | Library |
|---|---|
| DKIM, reading DMARC records | `github.com/emersion/go-msgauth` |
| SPF | `blitiri.com.ar/go/spf` |
| SMTP and IMAP servers, SMTP client | `github.com/emersion/go-smtp`, `github.com/emersion/go-imap/v2` |
| Storage | `modernc.org/sqlite` (pure Go, static binary) |
| UI | `github.com/a-h/templ`, `github.com/infoma-tech/ruta` (Datastar included) |

`go-imap/v2` is still beta, and its server has no CONDSTORE or QRESYNC. Mail clients work without them, only with slower resync of large mailboxes, so the MVP leaves them out. It passed `imaptest` well enough to build on (see [M0 spikes](spikes.md)).

No code comes from mox; it is an example to learn from, not a dependency. We write DMARC evaluation and MTA-STS ourselves. DMARC needs the Public Suffix List (MPL 2.0), which `golang.org/x/net/publicsuffix` embeds, so its notice ships with the binary.

## Storage

Everything is on one volume, with a separate SQLite database for each account:

```
/data/control.db                    # domains, accounts, addresses, DKIM keys
/data/accounts/<id>/mail.db         # mailboxes, messages, change log, search, outbound queue, sessions
/data/accounts/<id>/blobs/ab/abc…   # raw messages by SHA-256, written once
```

- **An account is a directory.** Nothing in it refers to another account, so it can be backed up, restored, moved or deleted on its own.
- **Writes do not compete across accounts.** SQLite allows one writer per file; here that means one writer per mailbox owner, not one for the server.
- **Idle databases are closed.** An open one costs memory and three to four file descriptors, and reopening takes milliseconds. Each uses a small page cache.
- **Raw messages** are kept exactly as received. The database holds parsed metadata and an FTS5 search index.
- **Outbound queue** lives in the sender's database. At start the server reads pending entries from each account and keeps the retry schedule in memory.
- **Durability:** WAL mode with `synchronous=FULL`; a blob is synced to disk before the row that refers to it is committed. Needs block storage; NFS is not supported.
- **Migrations** are plain SQL files embedded in the binary. An account's database is migrated when it is first opened.
- **Backup:** `holub backup` writes a tar to standard output while the server runs: for each account a snapshot of the database (`VACUUM INTO`) and every raw message it refers to. Each account is consistent in itself. The last entry is `control.db`, so a backup that was cut off is recognized.
- **Restore:** `holub restore` reads a backup into an empty installation. It checks every message against its hash and puts everything aside; the next start of the server takes it. So nothing has to be stopped or mounted by hand.

### Optional replication to S3

After the MVP, an installation can also stream its data to S3-compatible storage, so a lost volume can be rebuilt on a new one. It is off by default, and nothing else depends on it.

- Databases are replicated by [Litestream](https://litestream.io) (Apache 2.0), used as a Go library inside the binary, so there is no sidecar.
- Litestream copies only databases. Holub uploads message blobs itself; they never change, so each is uploaded once.
- Replication is asynchronous, about a second behind by default. Losing the volume can lose the last moments of mail, including mail already accepted, so this is disaster recovery and not failover.
- A restore checks that every message has its blob and reports the ones that do not.

Still to measure: how many account databases one process can replicate, and what the S3 requests cost.

## Scaling

**First, one bigger pod.** Accounts are independent, so load spreads over CPU cores and the disk without locks between them. This should be enough for most installations: M0 measured about 850 deliveries a second across 1,000 accounts on 4 cores with a fast disk.

**Then, more pods.** Each account belongs to exactly one pod, its *shard*, and `control.db` records which:

```
              ┌──▶ pod 0: control.db, accounts A, B
LoadBalancer ─┼──▶ pod 1: copy of control.db, accounts C, D
              └──▶ pod 2: copy of control.db, accounts E, F
                   (any pod passes a connection to the account's owner)
```

- Any pod accepts any connection. Once it knows the account (IMAP or submission login, web session, recipient), it handles it locally or passes it to the owner: proxying for IMAP, submission and HTTP, internal SMTP for incoming mail.
- Pod 0 owns `control.db`; the others keep a read-only copy. If pod 0 is down, the others keep working and only admin changes wait.
- Moving an account means pausing it, copying its directory and changing its shard.
- Pods authenticate to each other with a shared secret over TLS.

There is no external database, cache or consensus system at any size. The price is that a shard's accounts are unavailable while its pod restarts. Incoming mail for them is not lost, because sending servers retry. Surviving the loss of a node depends on the volume being replicated storage, or on restoring from the optional S3 copy.

**What the MVP builds:** the per-account layout, the `shard` column and a rule that no query spans two accounts. Routing between pods comes after the MVP; until then the chart rejects more than one replica.

## Data model

- **Mailbox:** name, parent, role (inbox, sent, drafts, trash, junk, archive), IMAP `uidvalidity` and `uidnext`.
- **Message:** raw message (by hash), thread, one mailbox, IMAP UID, flags and keywords, dates, size, `modseq`.
- **Change log:** each write bumps the account's `modseq`.

Filters are rows of the account database and run in the transaction that stores a message for the inbox. A condition is a piece of text in the sender, recipients, subject or body; an action moves the message, marks it as read or stars it. Mail that failed the DMARC check stays in Junk, whatever the filters say.

The account `modseq` is the JMAP state, and can serve as the IMAP CONDSTORE/QRESYNC mod-sequence if that is added later, so both protocols sync from the same rows. A message is in exactly one mailbox (folders, not labels): this keeps IMAP simple and matches what people expect.

## Mail flow

**Inbound (port 25).** Accept only local recipients, so Holub never sends backscatter. Check SPF, DKIM and DMARC, add `Authentication-Results`. What happens next:

| Result | Action |
|---|---|
| DMARC passes | INBOX |
| DMARC fails, policy `reject` | refused |
| DMARC fails, policy `quarantine` | Junk |
| DMARC cannot be decided because a DNS lookup failed | Junk |
| No policy applies, and neither SPF nor DKIM passes for any domain | Junk |
| Anything else | INBOX |

Messages with more than one `From` header or address, or with lines that do not end in CRLF, are refused. An `Authentication-Results` header that claims to be ours is removed before we add the real one.

The server answers `250` only after every recipient's copy is on disk; if one write fails it answers `4xx` and the sender retries, so a rare duplicate is possible but a loss is not.

**Outbound.** Submission authenticates with an app password and checks that the sender is one of the account's addresses. Holub signs with DKIM (ed25519 and RSA), then saves the copy in Sent and the queue entry in one transaction. The queue delivers to the recipient's MX with MTA-STS, retries for up to 5 days and sends a bounce on failure. Mail to our own domains goes straight to the accounts.

- Mail programs usually upload their own copy to Sent as well. A copy with the Message-ID of a message that the server saved there within the last hour is not stored again.
- TLS is used whenever the receiving server offers it, without checking its certificate; only an MTA-STS policy in `enforce` mode makes a verified certificate mandatory.
- Connections to private and local addresses are refused, because names in DNS are under the control of strangers.

**App passwords** are random, one for each device, and only their SHA-256 hash is stored. They are too long to guess, so a slow hash would add nothing. IMAP and submission need TLS from the first byte (993, 465) or STARTTLS (587 only).

**IMAP search** in `BODY` and `TEXT` uses the full-text index: it finds words by their beginning, not text in the middle of a word.

`publicIP` is set in config: a pod behind NAT cannot learn it, and SPF records and reverse-DNS checks need it.

## Web interface

What makes mailflare feel good is the bar: a calm layout, instant reactions, keyboard control.

- templ + Datastar + ruta. Server-rendered, no SPA, no JS build. One small script of our own (`app.js`) covers what is left: links, keys, autosave, the size of message frames.
- Three views: mail (mailboxes, threads, reader, composer), settings (profile, password, mail programs, folders, filters), admin (accounts, addresses, domains with the DNS records to publish, queue).
- **Every state has a URL**, and the server renders it as a whole page. An open page asks for the next one with Datastar, which changes only what differs. Links, the result of an action and new mail all go this one way, so there is no second set of code for partial updates.
- **Live updates:** the page listens to a stream (`/events`) that only says "something changed" with the number of the last change, and then asks for its own URL again. It never does so while the user is writing.
- **HTML mail** is the riskiest input there is, so there are three walls: our sanitizer drops scripts, forms and event handlers and takes remote pictures out; the page of the message has a content security policy that allows neither scripts nor connections; and it stands in a sandboxed frame. Remote pictures load only after the reader asks for them. Attachments are always downloads, except pictures.
- Text from messages goes only into elements and plain attributes, never into Datastar expressions, which are code.
- **The composer writes plain text.** Drafts are saved a second after the last change, in the same Drafts mailbox that IMAP shows. A message keeps its Message-ID from the first save, so a double click or a late save cannot send or store it twice.
- **Login:** a web password for each account, hashed with argon2id, and separate from app passwords: a stolen phone does not open the settings. Sessions last 30 days, and a new password ends them all. Guessing is slowed down by address. Requests from other sites that change something are refused.
- Keyboard shortcuts for common actions, fast search, light and dark themes, works well on a phone.
- Generic components the mail pages needed (split view, list rows, star) live in `app.css` for now and should move to ruta.
- English and Ukrainian. The language follows the browser or the setting; both texts stand side by side in the code.

With 100,000 messages in one mailbox the list takes about 40 ms and an open thread about 55 ms.

## JMAP

Core, Mail and Submission, minimal and correct: `Mailbox`, `Thread`, `Email` (`get`, `query`, `changes`, `set`, `import`), `Identity`, `EmailSubmission`, blob upload and download, EventSource push. Login with an app password (HTTP Basic). More methods only when a real client needs them.

- The state of every type is the account's `modseq`, so `changes` reads the same change log as IMAP.
- A message is in one mailbox (`maxMailboxesPerEmail` is 1).
- The content behind an id never changes. So every save of a draft makes a new message, also in the web interface.
- `queryChanges` always answers `cannotCalculateChanges`; the client asks again. A query is fast enough.
- A submission goes to the queue at once and cannot be taken back, so the server keeps no list of them. The client moves the message to Sent itself.
- Files that were uploaded and not used are deleted after a day.
- No CORS headers: a web client on another site cannot use it.

## Deployment

- Helm chart: a StatefulSet with one replica and one PVC, a LoadBalancer Service for 25, 465, 587, 993 and a ClusterIP Service for HTTP behind the ingress. Being a StatefulSet from the start, it never runs two pods on one volume and needs no migration to scale out.
- The mail Service uses `externalTrafficPolicy: Local`: SPF needs the sender's real IP address.
- Outgoing connections must leave from an address with matching reverse DNS that is listed in SPF.
- The web interface may have another name than the MX host (`http.hostname`), because an ingress usually has its own IP address. DNS records for HTTPS point there.
- TLS from a Secret, made by hand or by cert-manager; Holub reloads the certificate when the file changes.
- `holub.yaml` from a ConfigMap. Accounts live in the database, managed in the admin UI or with `holub admin`.
- `holub dns` prints every record to publish using the real public IP: MX, SPF, DKIM, DMARC, and with a TLS certificate also MTA-STS, autoconfig and SRV. An ingress must route HTTPS for `mta-sts.<domain>` and `autoconfig.<domain>` to port 8080. The MTA-STS policy is `enforce`, so the certificate on port 25 must be a publicly trusted one.
- Static distroless image, non-root, read-only root filesystem.
- Apple profiles are served with `Content-Type: application/x-apple-aspen-config`, so iOS installs them.

## Migration

`holub import` copies mailboxes with flags and dates from a running IMAP server, and changes nothing there. It keeps no state: a message with a Message-ID and size that the account already has is left out. Moving over: import, switch MX, run the import again for the remainder. A message that was deleted here in the meantime comes back with the next import.

Mailboxes with a special purpose go to ours, by their attribute or else by common names. "All mail" goes last, so only what no folder has ends up in Archive.

## Later, if needed

CalDAV/CardDAV (with `emersion/go-webdav`) and a calendar view, Sieve and vacation replies, DMARC and TLS reports, a junk classifier, TOTP. Each is a separate decision, not a promise.
