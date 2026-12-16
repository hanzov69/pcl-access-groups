# Changelog

What an operator sees change when they upgrade this module, newest release first.

## 0.1.2 - 2026-12-15

The first release on the marketplace's stable channel. Nothing an operator sees changes from
0.1.1: the extension now appears on the Extensions page of a server, and installs and
updates from there.

## 0.1.1 - 2026-12-04

Upgrading asks for one new approval: the check `configure_resource` replaces `operate_resource`.
Until it is approved, nobody is an administrator on the page.

### Security

- Only an administrator of the server changes anything. Every route but a `GET` now takes a
  person who may configure the extensions, which is a server admin or a person given Manager on
  "Extensions". A server Operator, who could edit groups and their roles before, is refused with
  `ADMINISTRATOR_REQUIRED`, and another extension with `NOT_FOR_EXTENSIONS`.
- Only an administrator reads the directory. `GET /people`, `GET /people/{subject}` and
  `GET /groups` tell anybody else only of themselves and the groups they are in, `GET /status`
  tells them nothing of the identity provider, and `GET /access/plan` and
  `GET /groups/{id}/access` are refused.
- Another extension is told each person's subject and default group by `GET /people` and
  `GET /people/{subject}`, and nothing else. It reads no other route.
- Nothing is applied unseen. The page no longer writes grants after a change. It opens a review
  that lists every grant to withdraw and to add, and writes them only on Confirm.
- `PUT /groups/{id}/access` takes only the whole server, the file storage, the extensions and a
  printer by a valid id. Manager on the whole server, which the server does not have, is gone from
  the page. Stored group roles that are no longer valid are dropped when the extension starts.
- `POST /people` takes only an id the server could hold: lowercase letters, digits and `-`. People
  stored under any other subject are dropped when the extension starts.
- `POST /access/applied` records a grant only when the plan holds it.
- A group of the identity provider no longer takes over a group made on the page with the same
  name. It is left out and listed under `sync_warnings` in `GET /status` and on the page.
- A sync that would remove more than half of the provider's groups or people is refused. An
  administrator can run it with "Sync anyway", which is `POST /sync` with `{"force": true}`.
- The provider is read only over `https://`. A setup with an `http://` address in `idp_url` still
  starts after the upgrade, but the provider is not read, and the page says so, until the new
  setting `idp_allow_http: true` is set. The token is never sent on to a redirect.
- `sync_error` in `GET /status` names the provider's host and a reason, and no longer the whole
  address.

### Fixed

- A person whose sign-in name at the provider is not an id of the server, such as an address
  under `idp_subject: email` or a name with capitals, was listed under a subject they never sign
  in with. With the new setting `idp_issuer` they are listed under the id the server derives.
  Without it they are left out and counted on the page.
- A change of a group's role that stopped halfway left the old grant on the server for good. The
  next review now withdraws it.
- More people at the provider than are read, 10,000, is now an error and no longer a short read.
- A group role on a printer that was removed is shown, and can be removed.
- `GET /access/plan` no longer changes the database.

### Changed

- `GET /people` answers a page: `limit` (200, at most 500), `offset`, `q` to search, and `total`.
  The page has a search box and "Show more".
- `GET /access/plan` answers at most 500 grants, the withdrawals first, each with the person's
  name, and `total`.
- `POST /access/applied` takes `{"grants": [...]}`, up to 100 at a time, and answers the ones it
  refused. The single grant it took before is refused.
- Grants are applied withdrawals first. One the server refuses is listed with the reason and the
  rest go on.
- Opening the page writes the database once in ten minutes for each person, not on every request.

## 0.1.0 - 2026-12-04

### Added

- People: a page listing the server's accounts, the people of the identity provider, people added
  by sign-in name and people who opened the page.
- Access: a role for each person on the whole server and on each printer, written through the
  server's grants as the administrator signed in.
- Groups, and a default group for each person. `GET /people` and a `membership` event give them
  to other extensions.
- Access by group: a role for a group on the whole server, the file storage and each printer,
  given to its members and withdrawn when they leave. `GET /access/plan` lists what is waiting.
- The settings `idp`, `idp_url`, `idp_token`, `idp_subject`, `idp_only_group`, `idp_sync_groups`,
  `idp_group_prefix` and `idp_sync_minutes` read people and groups from authentik.
