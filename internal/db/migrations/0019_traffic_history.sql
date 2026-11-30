-- UTC hour, byte increments. The immutable user identity survives quota resets.
CREATE TABLE traffic_hours (
    server_id INTEGER NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('user','interface','forwarded')),
    bucket INTEGER NOT NULL,
    user_id INTEGER NOT NULL DEFAULT 0,
    identity INTEGER NOT NULL DEFAULT 0,
    up INTEGER NOT NULL CHECK(up>=0),
    down INTEGER NOT NULL CHECK(down>=0),
    PRIMARY KEY(server_id,kind,bucket,user_id,identity)
) WITHOUT ROWID;
CREATE INDEX traffic_hours_user ON traffic_hours(user_id,identity,bucket) WHERE kind='user';
CREATE INDEX traffic_hours_retention ON traffic_hours(bucket);

-- Existing NIC samples have real timestamps. Fold one row at a time so the
-- migration has the same saturating arithmetic as ordinary ingestion.
INSERT INTO traffic_hours(server_id,kind,bucket,up,down)
SELECT server_id,'interface',sampled_at/3600000000000*3600,tx,rx
FROM server_traffic_samples WHERE true
ON CONFLICT(server_id,kind,bucket,user_id,identity) DO UPDATE SET
    up   = min(traffic_hours.up,   9223372036854775807-excluded.up)   + excluded.up,
    down = min(traffic_hours.down, 9223372036854775807-excluded.down) + excluded.down;

CREATE TRIGGER traffic_hour_interface AFTER INSERT ON server_traffic_samples BEGIN
    INSERT INTO traffic_hours(server_id,kind,bucket,up,down)
    VALUES(NEW.server_id,'interface',NEW.sampled_at/3600000000000*3600,NEW.tx,NEW.rx)
    ON CONFLICT(server_id,kind,bucket,user_id,identity) DO UPDATE SET
    up   = min(traffic_hours.up,   9223372036854775807-excluded.up)   + excluded.up,
    down = min(traffic_hours.down, 9223372036854775807-excluded.down) + excluded.down;
END;
