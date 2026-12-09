-- Existing wildcard and whole-server grants keep their original meaning.
CREATE TABLE user_inbounds (
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    inbound_id INTEGER NOT NULL REFERENCES inbounds(id) ON DELETE CASCADE,
    PRIMARY KEY (user_id, inbound_id)
) WITHOUT ROWID;
CREATE INDEX user_inbounds_inbound ON user_inbounds(inbound_id);

CREATE TRIGGER desired_user_inbound_insert AFTER INSERT ON user_inbounds
BEGIN
    UPDATE servers SET desired_generation=desired_generation+1
    WHERE id=(SELECT server_id FROM inbounds WHERE id=NEW.inbound_id) AND is_local=0 AND status<>'removed';
END;
CREATE TRIGGER desired_user_inbound_delete AFTER DELETE ON user_inbounds
BEGIN
    UPDATE servers SET desired_generation=desired_generation+1
    WHERE id=(SELECT server_id FROM inbounds WHERE id=OLD.inbound_id) AND is_local=0 AND status<>'removed';
END;
