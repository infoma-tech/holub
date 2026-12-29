-- What a list of messages shows without opening them.
ALTER TABLE message ADD COLUMN preview TEXT NOT NULL DEFAULT '';
ALTER TABLE message ADD COLUMN attachments INTEGER NOT NULL DEFAULT 0;

-- Finds the newest threads of a mailbox without reading its messages.
CREATE INDEX message_list ON message (mailbox, thread, received_at);

-- Why the last attempt failed.
ALTER TABLE outgoing ADD COLUMN error TEXT NOT NULL DEFAULT '';
