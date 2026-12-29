-- The passwords are random and long, so a plain hash is enough: there is
-- nothing to guess.
CREATE TABLE app_password (
	account    INTEGER NOT NULL REFERENCES account (id),
	name       TEXT NOT NULL, -- the device or program it is for
	hash       TEXT NOT NULL, -- SHA-256, in hex
	created_at INTEGER NOT NULL,
	PRIMARY KEY (account, name)
) STRICT;

-- Policies stay valid for as long as they say, also over a restart. Otherwise
-- an attacker could hide a policy by blocking one lookup.
CREATE TABLE mta_sts (
	domain     TEXT PRIMARY KEY,
	id         TEXT NOT NULL,
	policy     TEXT NOT NULL,
	expires_at INTEGER NOT NULL
) STRICT;
