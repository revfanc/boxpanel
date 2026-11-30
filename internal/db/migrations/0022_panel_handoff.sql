CREATE TABLE panel_handoffs (
 port INTEGER NOT NULL, path TEXT NOT NULL, server_id INTEGER NOT NULL REFERENCES servers(id) ON DELETE CASCADE,
 PRIMARY KEY(port,path,server_id)
) WITHOUT ROWID;
CREATE INDEX panel_handoff_node ON panel_handoffs(server_id);
CREATE TABLE panel_retired_ports(port INTEGER PRIMARY KEY);
CREATE TRIGGER clear_panel_handoff AFTER UPDATE OF status ON servers WHEN NEW.status='removed' BEGIN
 DELETE FROM panel_handoffs WHERE server_id=NEW.id;
END;
