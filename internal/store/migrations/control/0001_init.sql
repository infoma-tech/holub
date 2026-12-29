CREATE TABLE domain (
	name TEXT PRIMARY KEY
) STRICT;

CREATE TABLE dkim_key (
	domain      TEXT NOT NULL REFERENCES domain (name),
	selector    TEXT NOT NULL,
	private_key BLOB NOT NULL, -- PKCS #8
	PRIMARY KEY (domain, selector)
) STRICT;

CREATE TABLE account (
	id    INTEGER PRIMARY KEY AUTOINCREMENT, -- names a directory, so never reused
	shard INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE TABLE address (
	localpart TEXT NOT NULL,
	domain    TEXT NOT NULL REFERENCES domain (name),
	account   INTEGER NOT NULL REFERENCES account (id),
	is_alias  INTEGER NOT NULL,
	PRIMARY KEY (localpart, domain)
) STRICT;

CREATE UNIQUE INDEX address_main ON address (account) WHERE is_alias = 0;
