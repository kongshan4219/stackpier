-- Several observations may share the same public RFC3339 second.
ALTER TABLE servers ADD COLUMN observation_generation INTEGER NOT NULL DEFAULT 0;
CREATE TRIGGER servers_observation_changed AFTER UPDATE OF status, last_seen_at ON servers
BEGIN
    UPDATE servers SET observation_generation = observation_generation + 1 WHERE id = NEW.id;
END;
