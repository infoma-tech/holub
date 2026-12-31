-- What to do with new mail in the inbox. Every text that is not empty has to
-- occur in the message.
CREATE TABLE filter (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	sender     TEXT NOT NULL,
	recipients TEXT NOT NULL,
	subject    TEXT NOT NULL,
	body       TEXT NOT NULL,
	mailbox    INTEGER REFERENCES mailbox (id) ON DELETE SET NULL, -- NULL: the inbox
	seen       INTEGER NOT NULL,
	flagged    INTEGER NOT NULL
) STRICT;

-- 1 during an attempt to deliver. A second one at the same time could deliver
-- the message twice.
ALTER TABLE outgoing ADD COLUMN trying INTEGER NOT NULL DEFAULT 0;
