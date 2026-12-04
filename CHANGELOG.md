# Changelog

What an operator sees change when they upgrade this module, newest release first.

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
