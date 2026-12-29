# MVP

Status: draft, 2026-12-29.

The MVP is reached when one domain runs on Holub day to day: mail arrives and leaves directly, phones and desktop clients work over IMAP, and the web interface is pleasant enough that nobody needs another client at a desk.

## Milestones

### M0. Spikes (done)

Verdicts and measurements: [spikes.md](spikes.md).

- Repository, `make check`, CI.
- `go-imap/v2` server over an in-memory store, tested with `imaptest`.
- Storage: 1,000 account databases in one process under concurrent delivery and search; record throughput, memory and open files.
- SPF, DKIM and DMARC libraries on a set of real messages.

**Done when:** each spike has a written keep-or-replace verdict.

### M1. Receive (code done, waiting for a test domain)

- `store` with one SQLite database per account: mailboxes, messages, change log, search.
- `smtp` inbound on port 25 with SPF, DKIM, DMARC.
- `holub admin` (domain with its DKIM keys, account, alias, app password) and `holub dns`.

**Done when:** mail from Gmail arrives with correct authentication results, and forged mail is refused or goes to Junk.

### M2. IMAP and send (code done, waiting for a test domain)

- `imap`: IMAP4rev2 and rev1 with IDLE, UIDPLUS, MOVE, SPECIAL-USE.
- `smtp` submission on 465 and 587 with app passwords, DKIM signing, copy to Sent.
- `outbound` queue with MTA-STS, retries, bounces.
- Autoconfig and Apple profile.

**Done when:** Thunderbird, Apple Mail and iOS Mail set up the account automatically, and their mail passes DMARC at Gmail.

### M3. Web interface (code done, waiting for a day of real use)

- Login and sessions.
- Mail: mailbox list, threads, reader, composer with attachments, reply and forward, search, live updates.
- Settings and admin views.

**Done when:** a day of normal mail work in the browser feels fast and needs nothing else.

### M4. JMAP and deployment (code done, waiting for a real cluster and domain)

- JMAP Core, Mail, Submission over `store`.
- Helm chart, certificate reload, `holub backup` and `restore`, `holub import`.

**Done when:** a fresh cluster goes from `helm install` to working mail by following the README, a backup restores on a new volume, and an existing mailbox moves over with `holub import`.

## After the MVP

### M5. Scale out

- Routing between pods: IMAP, submission and HTTP proxying, internal delivery, copies of `control.db`.
- `holub admin` command to move an account to another shard.

**Done when:** a three-pod installation serves accounts on every shard through one address, and an account moves between shards without losing mail.

### M6. Replication to S3 (optional feature)

- Measure Litestream as a library with 1,000 account databases: memory, CPU, S3 requests.
- Database replication, blob upload, and restore onto an empty volume.

**Done when:** after the volume is deleted, the server comes back from S3 with everything except at most the last few seconds, and reports any message it could not restore.
