-- Keep inbound IDs, credentials, route references and tags during the rebuild.
CREATE TABLE new_inbounds (
    id INTEGER PRIMARY KEY,
    tag TEXT NOT NULL,
    protocol TEXT NOT NULL,
    port INTEGER NOT NULL,
    enabled INTEGER NOT NULL DEFAULT 1,
    remark TEXT NOT NULL DEFAULT '',
    options TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    server_id INTEGER NOT NULL DEFAULT 1 REFERENCES servers(id),
    agent_key_id TEXT NOT NULL DEFAULT '',
    agent_keys_ready INTEGER NOT NULL DEFAULT 0 CHECK (agent_keys_ready IN (0,1)),
    agent_cert_id TEXT NOT NULL DEFAULT '',
    route_policy TEXT CHECK(route_policy IS NULL OR json_valid(route_policy)),
    UNIQUE (server_id, tag)
);
INSERT INTO new_inbounds SELECT id,tag,protocol,port,enabled,remark,options,created_at,updated_at,
    server_id,agent_key_id,agent_keys_ready,agent_cert_id,route_policy FROM inbounds;
DROP TABLE inbounds;
ALTER TABLE new_inbounds RENAME TO inbounds;
CREATE INDEX inbound_listeners ON inbounds(server_id,port);

-- Disabled entries keep their reservations. Use the same predicate on inserts
-- and updates, including agent mirror writes and changes to a Reality SNI.
CREATE VIEW conflicting_inbound_listeners AS
SELECT a.id FROM inbounds a JOIN inbounds b
    ON a.server_id=b.server_id AND a.port=b.port AND a.id<>b.id
WHERE a.protocol<>'vless_reality' OR b.protocol<>'vless_reality'
   OR coalesce(json_extract(a.options,'$.server_name'),'')=''
   OR coalesce(json_extract(b.options,'$.server_name'),'')=''
   OR json_extract(a.options,'$.server_name')=json_extract(b.options,'$.server_name') COLLATE NOCASE;
CREATE TRIGGER inbound_listener_insert AFTER INSERT ON inbounds
WHEN EXISTS (SELECT 1 FROM conflicting_inbound_listeners WHERE id=NEW.id)
BEGIN SELECT raise(ABORT,'conflicting inbound listener'); END;
CREATE TRIGGER inbound_listener_update AFTER UPDATE OF server_id,port,protocol,options ON inbounds
WHEN EXISTS (SELECT 1 FROM conflicting_inbound_listeners WHERE id=NEW.id)
BEGIN SELECT raise(ABORT,'conflicting inbound listener'); END;
