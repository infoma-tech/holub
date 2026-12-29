ALTER TABLE account ADD COLUMN name TEXT NOT NULL DEFAULT '';     -- shown in From
ALTER TABLE account ADD COLUMN language TEXT NOT NULL DEFAULT ''; -- empty: what the browser asks for
ALTER TABLE account ADD COLUMN is_admin INTEGER NOT NULL DEFAULT 0;
-- For the web interface. People choose it, so unlike app passwords it needs a
-- slow hash. Empty: no web login.
ALTER TABLE account ADD COLUMN password TEXT NOT NULL DEFAULT '';

CREATE TABLE session (
	hash       TEXT PRIMARY KEY, -- of the token in the cookie: SHA-256, in hex
	account    INTEGER NOT NULL REFERENCES account (id),
	expires_at INTEGER NOT NULL
) STRICT;
