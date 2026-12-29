CREATE TABLE mailbox (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	parent      INTEGER REFERENCES mailbox (id),
	name        TEXT NOT NULL,
	role        TEXT UNIQUE,
	uidvalidity INTEGER NOT NULL,
	uidnext     INTEGER NOT NULL DEFAULT 1
) STRICT;

CREATE UNIQUE INDEX mailbox_name ON mailbox (coalesce(parent, 0), name);

INSERT INTO mailbox (name, role, uidvalidity)
SELECT column1, column2, unixepoch()
FROM (VALUES
	('INBOX', 'inbox'),
	('Drafts', 'drafts'),
	('Sent', 'sent'),
	('Archive', 'archive'),
	('Junk', 'junk'),
	('Trash', 'trash'));

CREATE TABLE message (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	mailbox     INTEGER NOT NULL REFERENCES mailbox (id),
	uid         INTEGER NOT NULL,
	blob        TEXT NOT NULL,    -- SHA-256 of the raw message, in hex
	size        INTEGER NOT NULL,
	thread      INTEGER NOT NULL, -- id of the first message of the thread
	message_id  TEXT NOT NULL,    -- without angle brackets; empty if missing
	subject     TEXT NOT NULL,
	sender      TEXT NOT NULL,
	recipients  TEXT NOT NULL,
	sent_at     INTEGER,          -- from the Date header, if valid
	received_at INTEGER NOT NULL,
	flags       TEXT NOT NULL DEFAULT '[]', -- JSON array of IMAP flags and keywords
	modseq      INTEGER NOT NULL,
	UNIQUE (mailbox, uid)
) STRICT;

CREATE INDEX message_message_id ON message (message_id) WHERE message_id != '';
CREATE INDEX message_thread ON message (thread);
CREATE INDEX message_blob ON message (blob);

-- One row per changed object. The highest modseq is the account's state.
CREATE TABLE change (
	modseq INTEGER PRIMARY KEY AUTOINCREMENT,
	kind   TEXT NOT NULL CHECK (kind IN ('mailbox', 'message')),
	object INTEGER NOT NULL,
	action TEXT NOT NULL CHECK (action IN ('create', 'update', 'destroy'))
) STRICT;

CREATE VIRTUAL TABLE search USING fts5 (
	subject, sender, recipients, body,
	content = '', contentless_delete = 1,
	tokenize = 'unicode61 remove_diacritics 2'
);
