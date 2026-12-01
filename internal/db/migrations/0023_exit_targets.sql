DROP TRIGGER exit_link_insert;
DROP TRIGGER exit_link_delete;
DROP TRIGGER exit_link_update;
DROP TRIGGER exit_address_update;
DROP TRIGGER exit_server_removed;
DROP TRIGGER shared_outbound_removed;
DROP TRIGGER outbound_probe_delete;

ALTER TABLE exit_links RENAME TO old_exit_links;
ALTER TABLE outbound_probes RENAME TO old_outbound_probes;

CREATE TABLE proxies (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL UNIQUE,
    proxy TEXT NOT NULL CHECK(json_valid(proxy) AND coalesce(json_extract(proxy,'$.type') IN ('socks5','http','https'),0)),
    via_server_id INTEGER REFERENCES servers(id)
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
          (exit_id<>entry_id AND port BETWEEN 20000 AND 29999 AND length(password)=44)),
    CHECK((exit_id IS NULL) <> (proxy_id IS NULL)),
    UNIQUE(entry_id,proxy_id), UNIQUE(entry_id,exit_id),
    UNIQUE(exit_id,port)
);
CREATE TABLE target_probes (
    target TEXT PRIMARY KEY,
    sample TEXT NOT NULL CHECK(json_valid(sample))
);
CREATE TABLE target_revisions(entry_id INTEGER NOT NULL,target TEXT NOT NULL,revision INTEGER NOT NULL, PRIMARY KEY(entry_id,target)) WITHOUT ROWID;
CREATE TEMP TABLE migration_source_names(entry INTEGER,name TEXT,source TEXT,PRIMARY KEY(entry,name));
CREATE TEMP TABLE migration_targets(entry INTEGER,name TEXT,target TEXT, PRIMARY KEY(entry,name));

-- Absolute uploads from independent counters may converge on one outcome.
CREATE TABLE meter_sources(server_id INTEGER NOT NULL,source TEXT NOT NULL,target TEXT NOT NULL,
 PRIMARY KEY(server_id,source)) WITHOUT ROWID;
CREATE TABLE route_uploads(server_id INTEGER NOT NULL,bucket INTEGER NOT NULL,inbound_id INTEGER NOT NULL,
 inbound_tag TEXT NOT NULL,source TEXT NOT NULL,up INTEGER NOT NULL,down INTEGER NOT NULL,
 PRIMARY KEY(server_id,bucket,inbound_id,inbound_tag,source)) WITHOUT ROWID;

ALTER TABLE alert_events ADD COLUMN target TEXT;
ALTER TABLE alert_events ADD COLUMN incident_at INTEGER;
CREATE INDEX alert_target_incidents ON alert_events(server_id,target,incident_at) WHERE kind='exit_down';

-- CONVERT DEFINITIONS AND ROUTES

INSERT INTO exit_links(id,entry_id,proxy_id,exit_id,revision,port,password,checked_at,available,policy_down,incident_at)
SELECT l.id,l.entry_id,iif(l.exit_id IS NULL,cast(substr(m.target,3) as integer),NULL),l.exit_id,l.revision,iif(l.exit_id IS NULL,0,l.port),l.password,l.checked_at,l.available,l.policy_down,l.incident_at
FROM old_exit_links l JOIN migration_targets m ON m.entry=l.entry_id AND m.name=l.name
WHERE l.id=(SELECT min(x.id) FROM old_exit_links x JOIN migration_targets y ON x.entry_id=y.entry AND x.name=y.name WHERE y.entry=m.entry AND y.target=m.target);
INSERT INTO target_probes
SELECT l.target,json_set(json_remove(p.sample,'$.id'),'$.target',l.target)
FROM old_outbound_probes p JOIN exit_links l ON l.id=p.link_id JOIN servers s ON s.id=l.entry_id AND s.is_local;
INSERT OR REPLACE INTO target_probes
SELECT l.target,json_set(json_remove(s.value,'$.id'),'$.target',l.target)
FROM settings s JOIN exit_links l ON l.id=json_extract(s.value,'$.id') WHERE s.key='exit_probe';
DELETE FROM settings WHERE key='exit_probe';
UPDATE sqlite_sequence SET seq=max(seq,coalesce((SELECT seq FROM sqlite_sequence WHERE name='old_exit_links'),0)) WHERE name='exit_links';
INSERT INTO sqlite_sequence(name,seq) SELECT 'exit_links',seq FROM sqlite_sequence WHERE name='old_exit_links' AND NOT EXISTS(SELECT 1 FROM sqlite_sequence WHERE name='exit_links');

-- Stage rewritten keys before merging historical counts.
CREATE TEMP VIEW migration_meter_targets AS
SELECT t.*,(SELECT id FROM servers WHERE is_local) entry FROM route_meters t;
CREATE TEMP VIEW migration_keys AS SELECT entry,name,target target FROM migration_targets WHERE entry>0 AND name<>''
UNION ALL SELECT entry,'default',target FROM migration_targets WHERE entry>0 AND name=''
UNION ALL SELECT entry,'fallback/'||iif(name='','default',name),'fallback/'||target FROM migration_targets WHERE entry>0;
CREATE TEMP TABLE migrated_meters AS
SELECT t.id,t.inbound_id,t.inbound_tag,t.user_id,coalesce(k.target,t.target) target,t.up,t.down,t.boot
FROM migration_meter_targets t LEFT JOIN migration_keys k ON k.entry=t.entry AND k.name=t.target;
DELETE FROM route_meters;
INSERT OR IGNORE INTO route_meters SELECT * FROM migrated_meters ORDER BY id;
INSERT INTO route_uploads
SELECT h.server_id,h.bucket,h.inbound_id,h.inbound_tag,
 CASE WHEN h.target='direct' THEN 'direct' ELSE iif(substr(h.target,1,9)='fallback/','fallback/','')||s.source END,
 h.up,h.down
FROM route_hours h JOIN servers home ON home.id=h.server_id AND home.is_local=0
LEFT JOIN migration_targets m ON m.entry=h.server_id AND iif(m.name='','default',m.name)=iif(substr(h.target,1,9)='fallback/',substr(h.target,10),h.target)
LEFT JOIN migration_source_names s ON s.entry=m.entry AND s.name=m.name;
CREATE TEMP TABLE migrated_hours AS
SELECT t.server_id,t.bucket,t.inbound_id,t.inbound_tag,coalesce(k.target,t.target) target,t.up,t.down,t.pending
FROM route_hours t LEFT JOIN migration_keys k ON k.entry=t.server_id AND k.name=t.target;
DELETE FROM route_hours;
INSERT INTO route_hours SELECT * FROM migrated_hours WHERE true
ON CONFLICT(server_id,bucket,inbound_id,inbound_tag,target) DO UPDATE SET
 up=min(route_hours.up,9223372036854775807-excluded.up)+excluded.up,
 down=min(route_hours.down,9223372036854775807-excluded.down)+excluded.down,
 pending=max(route_hours.pending,excluded.pending);
DROP TABLE migrated_meters;
DROP TABLE migrated_hours;
DROP VIEW migration_keys;
DROP VIEW migration_meter_targets;
DROP TABLE migration_source_names;
DROP TABLE migration_targets;
DROP TABLE old_exit_links;
DROP TABLE old_outbound_probes;
DROP TABLE shared_outbounds;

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
    WHERE (exit_id IS NOT NULL AND NEW.id IN (entry_id,exit_id)
       OR proxy_id IN (SELECT id FROM proxies WHERE via_server_id=NEW.id OR via_server_id IS NOT NULL AND exit_links.entry_id=NEW.id))
 AND unavailable=(SELECT reason FROM exit_instance_state WHERE id=exit_links.id);
END;
UPDATE servers SET exit_ports=NULL,exit_ports_at=0 WHERE is_local=0 AND protocol<7;
UPDATE servers SET desired_generation=desired_generation+1 WHERE is_local=0 AND exit_used AND status<>'removed';

-- A draft test may need an incoming managed listener before any inbound
-- references the draft. Keep that bounded lease separate from live instances.
CREATE TABLE proxy_tests (
 id INTEGER PRIMARY KEY AUTOINCREMENT,entry_id INTEGER NOT NULL UNIQUE REFERENCES servers(id),
 exit_id INTEGER NOT NULL REFERENCES servers(id),port INTEGER NOT NULL,password TEXT NOT NULL,
 expires_at INTEGER NOT NULL,CHECK(entry_id<>exit_id),UNIQUE(exit_id,port)
);
CREATE VIEW managed_ports AS SELECT exit_id,port FROM exit_links WHERE exit_id IS NOT NULL
UNION ALL SELECT exit_id,port FROM proxy_tests;
CREATE TRIGGER proxy_test_add AFTER INSERT ON proxy_tests BEGIN
 UPDATE servers SET exit_used=1,desired_generation=desired_generation+(is_local=0) WHERE id=NEW.exit_id;
END;
CREATE TRIGGER proxy_test_remove AFTER DELETE ON proxy_tests BEGIN
 UPDATE servers SET desired_generation=desired_generation+1 WHERE id=OLD.exit_id AND is_local=0 AND status<>'removed';
END;

-- Only referenced definitions need a listener. Old unreferenced paths must
-- also tell both endpoints to clean up their last applied configuration.
DELETE FROM exit_links WHERE NOT EXISTS (
 SELECT 1 FROM inbounds i WHERE i.server_id=exit_links.entry_id AND
 (json_extract(i.route_policy,'$.default')=exit_links.target OR EXISTS(
 SELECT 1 FROM json_each(i.route_policy,'$.rules') WHERE json_extract(value,'$.target')=exit_links.target)));
CREATE VIEW managed_peers AS SELECT entry_id,exit_id FROM exit_links WHERE exit_id IS NOT NULL
 UNION SELECT entry_id,exit_id FROM proxy_tests;

-- Only configuration facts can withdraw dial parameters. Entries probe liveness.
CREATE VIEW exit_server_state AS SELECT id,exit_address,CASE WHEN status='removed' THEN 'removed'
 WHEN NOT is_local AND protocol<7 THEN 'upgrade_required'
 WHEN exit_address='' THEN 'address_required'
 ELSE '' END reason FROM servers;
CREATE VIEW exit_instance_state AS SELECT l.id,CASE
 WHEN s.reason<>'' THEN s.reason
 WHEN s.id IS NOT NULL AND (e.exit_address='' OR (instr(s.exit_address,':')>0)<>(instr(e.exit_address,':')>0)) THEN 'address_required'
 ELSE '' END reason
 FROM exit_links l JOIN servers e ON e.id=l.entry_id LEFT JOIN proxies p ON p.id=l.proxy_id
 LEFT JOIN exit_server_state s ON s.id=coalesce(l.exit_id,p.via_server_id);

-- Per-listener checkpoints on the server doing the forwarding. The link ID
-- survives address changes and is never reused after an instance is retired.
CREATE TABLE forward_samples(link_id INTEGER PRIMARY KEY,boot TEXT NOT NULL,raw_up INTEGER NOT NULL,
 raw_down INTEGER NOT NULL,up INTEGER NOT NULL,down INTEGER NOT NULL);

CREATE VIEW exit_choices AS
 WITH targets(target,name,server_id,proxy_id) AS (
 SELECT 's:'||id,name,id,NULL FROM servers UNION ALL SELECT 'p:'||id,name,via_server_id,id FROM proxies)
 SELECT e.id entry_id,t.target,t.name,CASE
 WHEN e.id=t.server_id THEN iif(t.proxy_id IS NULL,'self','via_self')
 WHEN NOT e.is_local AND e.protocol<7 THEN 'upgrade_required'
 WHEN s.reason<>'' THEN s.reason
 WHEN s.id IS NOT NULL AND (e.exit_address='' OR (instr(s.exit_address,':')>0)<>(instr(e.exit_address,':')>0)) THEN 'address_required'
 ELSE '' END reason
 FROM servers e CROSS JOIN targets t LEFT JOIN exit_server_state s ON s.id=t.server_id WHERE e.status<>'removed';

CREATE TRIGGER delete_forward_sample AFTER DELETE ON exit_links BEGIN
 DELETE FROM forward_samples WHERE link_id=OLD.id;
END;
CREATE TRIGGER reset_forward_sample AFTER UPDATE OF exit_address ON servers
WHEN NEW.exit_address='' AND OLD.exit_address<>'' BEGIN
 UPDATE forward_samples SET raw_up=0,raw_down=0,boot='' WHERE link_id IN
 (SELECT id FROM exit_links WHERE entry_id=NEW.id AND exit_id=(SELECT id FROM servers WHERE is_local));
END;
