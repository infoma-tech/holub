ALTER TABLE mailbox ADD COLUMN subscribed INTEGER NOT NULL DEFAULT 1;

-- Set on the copy of sent mail that the server saved itself.
ALTER TABLE message ADD COLUMN submitted_at INTEGER;

-- Covers the counts that mail clients ask for all the time.
CREATE INDEX message_status ON message (mailbox, flags, size);

-- One row per recipient that still has to get a message.
CREATE TABLE outgoing (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	submission TEXT NOT NULL,    -- the same for all recipients of a message
	blob       TEXT NOT NULL,    -- the message as sent, see message.blob
	sender     TEXT NOT NULL,
	recipient  TEXT NOT NULL,
	domain     TEXT NOT NULL,    -- of the recipient
	created_at INTEGER NOT NULL,
	next_at    INTEGER NOT NULL, -- when to try, or to try again
	attempts   INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE INDEX outgoing_next ON outgoing (next_at);
CREATE INDEX outgoing_blob ON outgoing (blob);
