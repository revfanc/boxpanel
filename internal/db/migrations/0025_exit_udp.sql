ALTER TABLE exit_links ADD COLUMN udp_sample TEXT CHECK(udp_sample IS NULL OR json_valid(udp_sample));
-- Alert incidents survive missing heartbeats. Subscription withdrawals require
-- a continuous run of recent failed observations.
ALTER TABLE exit_links ADD COLUMN tcp_down_since INTEGER NOT NULL DEFAULT 0;
CREATE TRIGGER clear_exit_udp_revision AFTER UPDATE OF revision ON exit_links
WHEN NEW.revision <> OLD.revision BEGIN
 UPDATE exit_links SET udp_sample=NULL,tcp_down_since=0 WHERE id=NEW.id;
END;

-- Before independent observations existed, a committed failure applied to
-- both protocols. Preserve that UDP decision without fabricating a sample.
UPDATE target_probes SET sample=json_set(sample,'$.udp',json('{"policy_down":true}'))
WHERE json_extract(sample,'$.policy_down')=1;
