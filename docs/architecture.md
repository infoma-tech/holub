# Architecture

Status: draft, 2026-12-29. Nothing is implemented yet.

holub is a small self-hosted mail server in one Go binary. It does few things and does them well: receive and send mail directly, serve IMAP and JMAP, and give people a fast, good-looking web interface.

## Principles

- **Small.** Every feature has to earn its code. If a library does it well, use the library; if nobody needs it yet, leave it out.
- **One way to do each thing.** One store, one config file, one binary, one pod.
- **Standard protocols over custom ones.** IMAP and SMTP for existing clients, JMAP for new ones. No proprietary API.
- **The web UI is a first-class client.** Designed with care, not an admin panel with a mail tab.

## What holub is not

Not a relay, not a bulk sender, not groupware, not clustered. No Drive, video, AI agents or plugin system. No Outlook autodiscover, no POP3, no Sieve in the first release.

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

Five packages around one store:

| Package | Role |
|---|---|
| `store` | The only place data lives: accounts, mailboxes, messages, change log, search. Publishes changes to subscribers (IMAP IDLE, JMAP push, web SSE) |
| `smtp` | Port 25 (MX) and submission (465, 587) in one package with two policies: inbound checks SPF/DKIM/DMARC, submission authenticates and signs |
| `outbound` | Durable queue and delivery to remote MX hosts, retries, bounces |
| `imap` | IMAP server over `store` |
| `web` | HTTP: web interface, JMAP, autoconfig, Apple profile, MTA-STS policy |

Plus `config` and `cmd/holub` (`serve`, `admin`, `dns`, `import`, `backup`).

The web UI calls `store` directly, not JMAP over HTTP. JMAP is a thin protocol layer over the same calls.

## Libraries

holub writes the server logic and reuses tested protocol code:

| Need | Library |
|---|---|
| SPF, DKIM, DMARC, MTA-STS, DNS | `github.com/mjl-/mox/{spf,dkim,dmarc,mtasts,dns}` (MIT, usable without the rest of mox), wrapped behind our own small interface |
| Outbound SMTP client | `github.com/mjl-/mox/smtpclient` |
| SMTP and IMAP server framing | `github.com/emersion/go-smtp`, `github.com/emersion/go-imap/v2` |
| Storage | `modernc.org/sqlite` (pure Go, static binary) |
| UI | `github.com/a-h/templ`, `github.com/infoma-tech/ruta` (Datastar included) |
| HTML mail sanitizing | `github.com/microcosm-cc/bluemonday` |

`go-imap/v2` is still beta. The first spike runs `imaptest` against it; if it fails, the fallback is our own server based on mox's MIT `imapserver`.

## Storage

One SQLite database and a directory of message files:

```
/data/holub.db                 # everything except message bodies
/data/blobs/ab/abcdef…         # raw messages by SHA-256, written once
```

- Raw messages are kept exactly as received. The database holds parsed metadata and an FTS5 search index.
- WAL mode. Needs block storage; NFS is not supported.
- `holub backup` makes a consistent copy while running (`VACUUM INTO` plus hard links to blobs).

## Data model

- **Mailbox:** name, parent, role (inbox, sent, drafts, trash, junk, archive), IMAP `uidvalidity` and `uidnext`.
- **Message:** blob, thread, one mailbox, IMAP UID, flags and keywords, dates, size, `modseq`.
- **Change log:** each write bumps the account's `modseq`.

The account `modseq` is both the IMAP CONDSTORE/QRESYNC mod-sequence and the JMAP state, so both protocols sync from the same rows. A message is in exactly one mailbox (folders, not labels): this keeps IMAP simple and matches what people expect.

## Mail flow

**Inbound (port 25).** Accept only local recipients, so holub never sends backscatter. Check SPF, DKIM and DMARC, add `Authentication-Results`. DMARC `reject` failures are refused; `quarantine` goes to Junk; the rest to INBOX.

**Outbound.** Submission authenticates with a password or app password and checks that the sender is one of the account's addresses. holub signs with DKIM (ed25519 and RSA), saves a copy to Sent and queues the message. The queue delivers to the recipient's MX with MTA-STS, retries for up to 5 days and sends a bounce on failure.

`publicIP` is set in config: a pod behind NAT cannot learn it, and SPF records and reverse-DNS checks need it.

## Web interface

The part of the product people see every day, so it gets the most design attention.

- templ + Datastar + ruta. Server-rendered, live updates over SSE, no SPA, no JS build.
- Three views: mail (mailbox list, threaded message list, reader, composer), settings (password, app passwords, addresses), admin (domains, accounts, DKIM, queue, DNS records to publish).
- Keyboard shortcuts, fast search, light and dark themes, works on a phone.
- HTML mail is sanitized and shown in a sandboxed iframe; remote images load only after the reader allows them.
- English and Ukrainian.
- Generic components the mail UI needs (split view, list rows, address input) go into ruta, not into holub.

## JMAP

Core, Mail and Submission, minimal and correct: `Mailbox`, `Thread`, `Email` (`get`, `query`, `changes`, `set`, `import`), `Identity`, `EmailSubmission`, blob upload and download, EventSource push. App-password authentication. More methods only when a real client needs them.

## Deployment

- Helm chart: one Deployment (`Recreate`), one PVC, a LoadBalancer Service for 25, 465, 587, 993 and a ClusterIP Service for HTTP behind the ingress.
- TLS from a cert-manager Secret; holub reloads the certificate when the file changes.
- `holub.yaml` from a ConfigMap. Accounts live in the database, managed in the admin UI or with `holub admin`.
- `holub dns` prints every record to publish (MX, SPF, DKIM, DMARC, MTA-STS, autoconfig, SRV) using the real public IP.
- Static distroless image, non-root, read-only root filesystem.
- Apple profiles are served with `Content-Type: application/x-apple-aspen-config`, so iOS installs them.

## Migration

`holub import imap://…` copies mailboxes with flags from a running server. Moving over: import, switch MX, run the import again for the remainder.

## Later, if needed

CalDAV/CardDAV (with `emersion/go-webdav`) and a calendar view, Sieve filters and vacation replies, DMARC and TLS reports, a junk classifier, TOTP. Each is a separate decision, not a promise.
