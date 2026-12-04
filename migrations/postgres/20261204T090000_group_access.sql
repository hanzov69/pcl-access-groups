-- What a group's members may do. A row gives the group a role on one object:
-- the organization, the file storage kind, or one printer. object_type and
-- object_id are the host's own, as its grants name them.
CREATE TABLE group_roles (
    group_id    BIGINT NOT NULL,
    object_type TEXT NOT NULL CHECK (object_type IN ('org', 'device', 'resource_kind')),
    object_id   TEXT NOT NULL,
    role        TEXT NOT NULL CHECK (role IN ('viewer', 'operator', 'manager')),
    PRIMARY KEY (group_id, object_type, object_id)
);

-- The grants written on the host because of a group, one for a person and an
-- object. The module's process cannot write a grant: an administrator's
-- browser writes each and reports it here. This is how a role a person holds
-- through a group is told from one given to them alone, and so what is
-- withdrawn when they leave the group.
CREATE TABLE applied_grants (
    subject     TEXT NOT NULL,
    object_type TEXT NOT NULL,
    object_id   TEXT NOT NULL,
    role        TEXT NOT NULL,
    applied_at  TEXT NOT NULL,
    PRIMARY KEY (subject, object_type, object_id)
);
