-- How often each kind of event happened, by the hour.
CREATE TABLE traffic (
	hour  INTEGER NOT NULL, -- its start, in Unix time
	event TEXT NOT NULL,
	count INTEGER NOT NULL,
	PRIMARY KEY (hour, event)
) STRICT;

-- Recipients who did not get a message.
CREATE TABLE bounce (
	id        INTEGER PRIMARY KEY AUTOINCREMENT,
	at        INTEGER NOT NULL,
	sender    TEXT NOT NULL,
	recipient TEXT NOT NULL,
	reason    TEXT NOT NULL
) STRICT;
