# M0 spikes

Status: done, 2026-12-29. The code is in `spikes/` and is throwaway: nothing in the server may import it.

| Question | Verdict |
|---|---|
| Is `go-imap/v2` good enough for the IMAP server? | **Keep** |
| Which libraries check SPF, DKIM and DMARC? | **`go-msgauth` and `blitiri.com.ar/go/spf`** |
| Does one SQLite database per account hold up? | **Keep**, with a small page cache and idle databases closed |

## IMAP: `go-imap/v2`

`v2.0.0-beta.10` with its in-memory demo backend, tested with Dovecot's `imaptest`:

| Server | Base protocol commands failed | Test groups failed | Groups skipped (missing capabilities) |
|---|---|---|---|
| `go-imap/v2`, demo backend | 15 of 459 | 9 of 74 | 37 |
| mox at `774d3e0`, `localserve` | 89 of 459 | 28 of 74 | 30 |

mox is there for scale only. Its failures were not analysed, and some may come from the test setup.

A 25-second stress run (20 connections, two users, about 20,000 sessions) caused no panic and no protocol error apart from the missing `FLAGS` updates below.

In M2 the same tests ran against our own server (`internal/imap`): 23 of 459 commands fail, and 25 seconds with 20 connections give no error at all. What still fails is `\Recent`, substring search, subscriptions to missing mailboxes, new mailboxes being subscribed at once, and what the library does with invalid mailbox names and address groups.

Nearly all M0 failures came from the demo backend, which our `store` replaced. `imap` had to get these right:

- announce new keywords with an untagged `FLAGS` response before using them;
- address groups in `ENVELOPE`, and matching addresses in `SEARCH FROM`;
- `LIST` with `SUBSCRIBED`, `RECURSIVEMATCH` and `CHILDREN`, including mailboxes that do not exist or have only children;
- `MOVE` into the same mailbox.

`\Recent` also fails. IMAP4rev2 removed it, so we leave it out.

Two faults are in the library, both for a mailbox name that is not valid modified UTF-7: `LIST` closes the connection instead of answering, and `SELECT` answers `BAD` where the test expects `NO`. We do not expect ordinary clients to send such names. Worth a fix upstream.

To repeat: `go run ./spikes/imap`, then

```
imaptest host=127.0.0.1 port=1143 user=user1@example.org user2=user2@example.org pass=pass test=src/tests
imaptest host=127.0.0.1 port=1143 user=user1@example.org pass=pass mbox=src/tests/default.mbox clients=20 secs=25
```

## Mail authentication: `go-msgauth` and `blitiri.com.ar/go/spf`

The spike first tested mox's packages. They work, but we decided not to depend on mox, so `internal/smtp` uses these two libraries, and the checks were repeated with them.

- **Interoperability.** Messages signed by dkimpy, an unrelated implementation, verify with RSA and Ed25519, and a changed body does not. This is a test in `internal/smtp`.
- **Real messages.** Nine messages from mox's test data were checked against today's DNS. The four whose signing keys are still published all pass DKIM (Outlook, Yahoo and two from Microsoft). mox and dkimpy agree on each. The other five cannot be verified any more, because the senders have since revoked, removed or replaced the keys.
- **Search domains.** Go's resolver tries names within the search domains of `resolv.conf` first, and Kubernetes sets several. All lookups therefore use absolute names.

Not covered: mail received live over SMTP. That is the M1 exit criterion.

## Storage: one SQLite database per account

1,000 account databases in one process, 20 KB messages, full-text index, 4 CPU cores. A delivery syncs the blob, its directories and the database before it counts as done.

| Load | Rate | p50 | p99 |
|---|---|---|---|
| Deliver to random accounts, 64 at once | 850/s | 78 ms | 151 ms |
| Deliver to one account, 64 at once | 580/s | 105 ms | 173 ms |
| Search, 16 at once | 12,400/s | 1.2 ms | 4.4 ms |
| Both together: deliver | 700/s | 91 ms | 179 ms |
| Both together: search | 2,000/s | 6.7 ms | 37 ms |

850 messages a second is about 70 million a day, far beyond what this server is for. Two limits on reading these numbers: mailboxes held only 20 messages at the start, and the test disk syncs in about 0.1 ms. Network block storage is slower, so repeat this on the real cluster.

What it costs to keep databases open:

- **Memory.** Just reopened, a database takes about 0.35 MB. In use, with SQLite's default 2 MB page cache, 1,000 databases took 1.3 GB with 20 messages each and 2.1 GB with 50. A 128 KB cache brought the first figure down to 1 GB with no clear loss of speed.
- **Files.** Three to four open files for each database.
- **Reopening** all 1,000 databases took 2.5 s, so closing idle ones is cheap, and so is reading every account's outbound queue at start.

So `store` sets a small page cache and closes databases that have been idle, keeping open only accounts with a connected client or current work.

To repeat: `go run ./spikes/storage -seed 20 -duration 4s`.
