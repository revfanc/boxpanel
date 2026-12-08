CREATE TABLE core_upgrades (
    id TEXT PRIMARY KEY NOT NULL,
    server_id INTEGER NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
    target TEXT NOT NULL,
    state TEXT NOT NULL CHECK(state IN ('queued','downloading','checking','switching','succeeded','failed','rolled_back','recovery_failed')),
    previous TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT ''
);
CREATE INDEX core_upgrades_owner ON core_upgrades(server_id);
CREATE UNIQUE INDEX one_active_core_upgrade ON core_upgrades(server_id)
    WHERE state IN ('queued','downloading','checking','switching','recovery_failed');
