DROP TRIGGER exit_link_insert;
DROP TRIGGER exit_link_delete;
DROP TRIGGER exit_link_update;
DROP TRIGGER exit_address_update;
DROP TRIGGER exit_server_removed;
DROP TRIGGER shared_outbound_removed;
DROP TRIGGER outbound_probe_delete;

DROP TABLE outbound_probes;
DROP TABLE shared_outbounds;
DROP TABLE exit_links;
ALTER TABLE inbounds DROP COLUMN route_policy;
ALTER TABLE inbounds ADD COLUMN route_policy TEXT CHECK(route_policy IS NULL OR json_valid(route_policy));
DELETE FROM settings WHERE key IN ('agent_exit','exit_probe','exit_ever','exit_usage');
DELETE FROM route_hours;
DELETE FROM route_meters;
UPDATE servers SET exit_ports=NULL,exit_ports_at=0,exit_used=0,exit_served=0,exit_cleanup_key=NULL;

-- UNION counts an inbound once even if multiple rules reference its default.
CREATE VIEW inbound_exit_targets AS
 SELECT server_id,id AS inbound_id,json_extract(route_policy,'$.default') AS target FROM inbounds WHERE route_policy IS NOT NULL
 UNION SELECT i.server_id,i.id,json_extract(r.value,'$.target') FROM inbounds i,json_each(i.route_policy,'$.rules') r;

CREATE TABLE proxies (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL UNIQUE,
    proxy TEXT NOT NULL CHECK(json_valid(proxy) AND coalesce(json_extract(proxy,'$.type') IN ('socks5','http','https'),0))
);
CREATE TABLE exit_links (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    entry_id INTEGER NOT NULL REFERENCES servers(id),
    proxy_id INTEGER REFERENCES proxies(id),
    target TEXT GENERATED ALWAYS AS (coalesce('s:'||exit_id,'p:'||proxy_id)) VIRTUAL,
    unavailable TEXT NOT NULL DEFAULT '' CHECK(unavailable IN ('','removed','upgrade_required','address_required')),
    state_incident INTEGER NOT NULL DEFAULT 0,
    exit_id INTEGER REFERENCES servers(id),
    revision INTEGER NOT NULL DEFAULT 1 CHECK(revision>0),
    port INTEGER NOT NULL DEFAULT 0,
    password TEXT NOT NULL DEFAULT '',
    checked_at INTEGER NOT NULL DEFAULT 0,
    available INTEGER CHECK(available IN (0,1)),
    policy_down INTEGER NOT NULL DEFAULT 0 CHECK(policy_down IN (0,1)),
    incident_at INTEGER NOT NULL DEFAULT 0,
    exit_ip TEXT NOT NULL DEFAULT '',
    forwarded_up INTEGER NOT NULL DEFAULT 0,
    forwarded_down INTEGER NOT NULL DEFAULT 0,
    CHECK((exit_id IS NULL AND port=0 AND password='') OR
          (exit_id IS NOT NULL AND exit_id<>entry_id AND port BETWEEN 20000 AND 29999 AND length(password)=44)),
    CHECK((exit_id IS NULL) <> (proxy_id IS NULL)),
    UNIQUE(entry_id,proxy_id), UNIQUE(entry_id,exit_id),
    UNIQUE(exit_id,port)
);
CREATE TABLE target_probes (
    target TEXT PRIMARY KEY,
    sample TEXT NOT NULL CHECK(json_valid(sample))
);
CREATE TABLE target_revisions(entry_id INTEGER NOT NULL,target TEXT NOT NULL,revision INTEGER NOT NULL, PRIMARY KEY(entry_id,target)) WITHOUT ROWID;
ALTER TABLE alert_events ADD COLUMN target TEXT;
ALTER TABLE alert_events ADD COLUMN incident_at INTEGER;
CREATE INDEX alert_target_incidents ON alert_events(server_id,target,incident_at) WHERE kind='exit_down';

CREATE TRIGGER exit_link_insert AFTER INSERT ON exit_links BEGIN
    UPDATE servers SET exit_used=1,exit_served=max(exit_served,id=coalesce(NEW.exit_id,0)),
      desired_generation=desired_generation+(is_local=0) WHERE id IN (NEW.entry_id,NEW.exit_id) AND status<>'removed';
END;
CREATE TRIGGER exit_link_delete AFTER DELETE ON exit_links BEGIN
    INSERT INTO target_revisions VALUES(OLD.entry_id,OLD.target,OLD.revision) ON CONFLICT(entry_id,target) DO UPDATE SET revision=max(revision,excluded.revision);
    DELETE FROM target_probes WHERE target=OLD.target AND EXISTS(SELECT 1 FROM servers WHERE id=OLD.entry_id AND is_local);
    UPDATE servers SET desired_generation=desired_generation+1 WHERE is_local=0 AND id IN (OLD.entry_id,OLD.exit_id) AND status<>'removed';
END;
CREATE TRIGGER exit_link_update AFTER UPDATE OF revision ON exit_links WHEN NEW.revision<>OLD.revision BEGIN
    UPDATE servers SET desired_generation=desired_generation+1 WHERE is_local=0 AND id IN (NEW.entry_id,NEW.exit_id,OLD.exit_id) AND status<>'removed';
END;
CREATE TRIGGER exit_address_update AFTER UPDATE OF exit_address ON servers WHEN OLD.exit_address<>NEW.exit_address BEGIN
    UPDATE exit_links SET revision=revision+1,checked_at=0,available=NULL,policy_down=0,incident_at=0,exit_ip=''
    WHERE exit_id IS NOT NULL AND NEW.id IN (entry_id,exit_id)
    AND unavailable=(SELECT reason FROM exit_instance_state WHERE id=exit_links.id);
END;
-- Only configuration facts can withdraw dial parameters. Entries probe liveness.
CREATE VIEW exit_server_state AS SELECT id,exit_address,CASE WHEN status='removed' THEN 'removed'
 WHEN NOT is_local AND protocol<8 THEN 'upgrade_required'
 WHEN exit_address='' THEN 'address_required'
 ELSE '' END reason FROM servers;
-- Per-listener checkpoints on the server doing the forwarding. The link ID
-- survives address changes and is never reused after an instance is retired.
CREATE TABLE forward_samples(link_id INTEGER PRIMARY KEY,boot TEXT NOT NULL,raw_up INTEGER NOT NULL,
 raw_down INTEGER NOT NULL,up INTEGER NOT NULL,down INTEGER NOT NULL);

CREATE VIEW exit_choices AS
 WITH targets(target,name,server_id) AS (
 SELECT 's:'||id,name,id FROM servers UNION ALL SELECT 'p:'||id,name,NULL FROM proxies)
 SELECT e.id entry_id,t.target,t.name,CASE
 WHEN e.id=t.server_id THEN 'self'
 WHEN s.reason='removed' THEN 'removed'
 WHEN NOT e.is_local AND e.protocol<8 THEN 'upgrade_required'
 WHEN s.reason<>'' THEN s.reason
 WHEN s.id IS NOT NULL AND (e.exit_address='' OR (instr(s.exit_address,':')>0)<>(instr(e.exit_address,':')>0)) THEN 'address_required'
 ELSE '' END reason
 FROM servers e CROSS JOIN targets t LEFT JOIN exit_server_state s ON s.id=t.server_id WHERE e.status<>'removed';

CREATE VIEW exit_instance_state AS
 SELECT l.id,c.reason FROM exit_links l JOIN exit_choices c ON c.entry_id=l.entry_id AND c.target=l.target;

CREATE TRIGGER delete_forward_sample AFTER DELETE ON exit_links BEGIN
 DELETE FROM forward_samples WHERE link_id=OLD.id;
END;
CREATE TRIGGER reset_forward_sample AFTER UPDATE OF exit_address ON servers
WHEN NEW.exit_address='' AND OLD.exit_address<>'' BEGIN
 UPDATE forward_samples SET raw_up=0,raw_down=0,boot='' WHERE link_id IN
 (SELECT id FROM exit_links WHERE entry_id=NEW.id AND exit_id=(SELECT id FROM servers WHERE is_local));
END;
