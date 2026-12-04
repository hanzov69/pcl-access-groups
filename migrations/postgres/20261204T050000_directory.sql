-- The people of the server and the groups they belong to. A time is an
-- RFC 3339 text in UTC with nine fraction digits, so the text orders as time.

-- Somebody who can sign in, by the subject the server knows them under,
-- user:<id>. source says where the module learned of them: the server's own
-- directory of accounts, the identity provider, an administrator who typed
-- them in, or their having opened the page.
CREATE TABLE people (
    subject    TEXT NOT NULL PRIMARY KEY,
    name       TEXT NOT NULL DEFAULT '',
    email      TEXT NOT NULL DEFAULT '',
    source     TEXT NOT NULL CHECK (source IN ('directory', 'idp', 'manual', 'seen')),
    updated_at TEXT NOT NULL
);

-- A group: a department, a class, a team. name_key is the name in lower
-- case, so two groups cannot differ only by case. A group the identity
-- provider holds carries its id there in external_id, and follows it.
CREATE TABLE ugroups (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name        TEXT NOT NULL,
    name_key    TEXT NOT NULL UNIQUE,
    source      TEXT NOT NULL CHECK (source IN ('manual', 'idp')),
    external_id TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL
);

CREATE INDEX ugroups_external ON ugroups (external_id);

-- Who is in which group. A person may be in several. Their default group,
-- the one a report counts their work under, is the membership with
-- is_default 1, or their only membership when none is marked.
CREATE TABLE memberships (
    subject    TEXT NOT NULL,
    group_id   BIGINT NOT NULL REFERENCES ugroups (id) ON DELETE CASCADE,
    source     TEXT NOT NULL CHECK (source IN ('manual', 'idp')),
    is_default SMALLINT NOT NULL DEFAULT 0,
    PRIMARY KEY (subject, group_id)
);

CREATE INDEX memberships_group ON memberships (group_id);

-- Small values the module keeps for itself, such as when it last read the
-- identity provider.
CREATE TABLE kv (
    key   TEXT NOT NULL PRIMARY KEY,
    value TEXT NOT NULL
);
