CREATE TABLE route_meters (
 id INTEGER PRIMARY KEY AUTOINCREMENT CHECK(id BETWEEN 1 AND 16777215),
 inbound_id INTEGER NOT NULL, inbound_tag TEXT NOT NULL, user_id INTEGER NOT NULL, target TEXT NOT NULL,
 up INTEGER NOT NULL DEFAULT 0, down INTEGER NOT NULL DEFAULT 0, boot TEXT NOT NULL DEFAULT '',
 UNIQUE(inbound_id,inbound_tag,user_id,target)
);
CREATE TABLE route_hours (
 server_id INTEGER NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
 bucket INTEGER NOT NULL, inbound_id INTEGER NOT NULL, inbound_tag TEXT NOT NULL, target TEXT NOT NULL,
 up INTEGER NOT NULL, down INTEGER NOT NULL, pending INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(server_id,bucket,inbound_id,inbound_tag,target)
) WITHOUT ROWID;
CREATE INDEX route_hours_pending ON route_hours(pending,bucket) WHERE pending=1;
