-- The thread of a destroyed message, for JMAP. 0 in other rows, and in those
-- from before this column.
ALTER TABLE change ADD COLUMN thread INTEGER NOT NULL DEFAULT 0;
