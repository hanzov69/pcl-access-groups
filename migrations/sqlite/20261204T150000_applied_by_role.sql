-- A recorded grant is now one for a person, an object and a role. A change of
-- role writes the new grant and then withdraws the old one. Keyed without the
-- role, the record of the new one replaced the record of the old, so a change
-- that stopped between the two left the old grant on the host with nothing to
-- say it should go.
CREATE TABLE applied_grants_by_role (
    subject     TEXT NOT NULL,
    object_type TEXT NOT NULL,
    object_id   TEXT NOT NULL,
    role        TEXT NOT NULL,
    applied_at  TEXT NOT NULL,
    PRIMARY KEY (subject, object_type, object_id, role)
);

INSERT INTO applied_grants_by_role (subject, object_type, object_id, role, applied_at)
SELECT subject, object_type, object_id, role, applied_at FROM applied_grants;

DROP TABLE applied_grants;

ALTER TABLE applied_grants_by_role RENAME TO applied_grants;
