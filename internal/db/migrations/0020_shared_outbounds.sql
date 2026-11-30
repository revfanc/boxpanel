CREATE TABLE shared_outbounds (
    name TEXT PRIMARY KEY CHECK (length(name)>0),
    exit_id INTEGER REFERENCES servers(id),
    external_proxy TEXT CHECK (external_proxy IS NULL OR json_valid(external_proxy)),
    failure TEXT NOT NULL CHECK (failure IN ('block','direct')),
    CHECK ((exit_id IS NULL) <> (external_proxy IS NULL))
);
CREATE TRIGGER shared_outbound_removed AFTER UPDATE OF status ON servers WHEN NEW.status='removed' BEGIN
    DELETE FROM shared_outbounds WHERE exit_id=NEW.id;
END;
