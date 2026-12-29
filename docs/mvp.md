# MVP

Status: draft, 2026-12-29.

The MVP is reached when one domain runs on holub day to day: mail arrives and leaves directly, phones and desktop clients work over IMAP, and the web interface is pleasant enough that nobody needs another client at a desk.

## Milestones

### M0. Spikes

- Repository, `make check`, CI.
- `go-imap/v2` server over an in-memory store, tested with `imaptest`.
- mox `spf`, `dkim`, `dmarc` used as libraries on a set of real messages.

**Done when:** each spike has a written keep-or-replace verdict.

### M1. Receive

- `store` with accounts, mailboxes, messages, change log, search.
- `smtp` inbound on port 25 with SPF, DKIM, DMARC.
- `holub admin` (domain, account, alias, DKIM key) and `holub dns`.

**Done when:** mail from Gmail arrives with correct authentication results, and forged mail is refused or goes to Junk.

### M2. IMAP and send

- `imap`: IMAP4rev2 and rev1 with IDLE, UIDPLUS, MOVE, CONDSTORE, QRESYNC, SPECIAL-USE.
- `smtp` submission on 465 and 587 with app passwords, DKIM signing, copy to Sent.
- `outbound` queue with MTA-STS, retries, bounces.
- Autoconfig and Apple profile.

**Done when:** Thunderbird, Apple Mail and iOS Mail set up the account automatically, and their mail passes DMARC at Gmail.

### M3. Web interface

- Login and sessions.
- Mail: mailbox list, threads, reader, composer with attachments, reply and forward, search, live updates.
- Settings and admin views.

**Done when:** a day of normal mail work in the browser feels fast and needs nothing else.

### M4. JMAP and deployment

- JMAP Core, Mail, Submission over `store`.
- Helm chart, certificate reload, `holub backup`, `holub import`.

**Done when:** a fresh cluster goes from `helm install` to working mail by following the README, a backup restores on a new volume, and an existing mailbox moves over with `holub import`.

## Open questions

- Name: `holub` is a working name.
- Public repository from the start (like ruta) or after M3.
