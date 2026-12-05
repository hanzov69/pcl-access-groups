-- A recorded grant is now one for a person, an object and a role. A change of
-- role writes the new grant and then withdraws the old one. Keyed without the
-- role, the record of the new one replaced the record of the old, so a change
-- that stopped between the two left the old grant on the host with nothing to
-- say it should go.
ALTER TABLE applied_grants DROP CONSTRAINT applied_grants_pkey;

ALTER TABLE applied_grants ADD PRIMARY KEY (subject, object_type, object_id, role);
