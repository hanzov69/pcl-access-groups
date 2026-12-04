# Access & Groups for Prusa Connect

An extension for the local-first [Prusa Connect](https://github.com/prusa3d/prusa-connect) server
that lists the people who can sign in, puts them in groups, and lets an administrator set what
each may do on each printer.

Status: pre-release, built and tested against Prusa Connect `0.1.0-beta.2`. Not yet on the
marketplace.

## Why

A server that signs people in through an identity provider keeps no list of them: its People page
shows only its own accounts, and there is no screen to give a person from the provider access to a
printer. This extension is that screen. It also gives other extensions, such as filament
accounting, a group for each person.

## What it does

- **Lists people** from four places: the server's own accounts, the identity provider (authentik),
  people an administrator adds by sign-in name, and anybody who opens the page.
- **Sets access.** For each person, a role on the whole server and on each printer: Viewer,
  Operator or Manager. The page writes these through the server's own grants API as the
  administrator who is signed in. The extension's process writes no grant and holds no permission
  to.
- **Groups.** An administrator makes groups and picks each person's default group. Groups of the
  identity provider can be read in as well, and follow it.
- **Access by group.** A group can be given a role on the whole server, on the file storage and on
  each printer. Every member gets it and loses it on leaving. A member of several groups gets the
  highest role any of them gives.

## Who sees what

A person who may operate the extension is shown everybody and sets access. Anybody else who can
open the page is shown only their own entry. The "Extensions" role in a person's or a group's
access is what lets people open extension pages at all, such as their own usage in Usage
Accounting.

## Settings

`resources.sink.access-groups.config`:

| key | default | meaning |
| --- | --- | --- |
| `idp` | empty | `authentik` to read people and groups from it |
| `idp_url` | empty | the provider's address |
| `idp_token` | empty | an API token that may list users and groups. Use an account that can do nothing else |
| `idp_subject` | `username` | the provider's subject mode for the server's application: `username`, `email`, `uuid` or `id`. authentik's default, the hashed user id, cannot be read and is not supported |
| `idp_only_group` | empty | read only the members of this group, the one allowed to sign in to the server |
| `idp_sync_groups` | `true` | whether the provider's groups become groups here |
| `idp_group_prefix` | empty | take only groups whose name begins with this, and drop it from the name |
| `idp_sync_minutes` | `15` | how often the provider is read. Zero reads it only on request |

## Known limits

- A change in who is in a group that nobody made on the page, such as one the identity provider
  made, gives and takes no access until an administrator opens the page and applies it. The page
  says how many changes are waiting. The extension's process cannot write a grant itself.
- A role a person holds through a group and the same role given to them alone are one grant on the
  server. Leaving the group withdraws it.
- Only authentik is read. Any other provider's people are added by sign-in name.
- A person the provider no longer lists stays in the directory. Their grants are not withdrawn.
- Blocking a person on a printer, and the owner and admin roles, are not offered here.

## For other extensions

The id is `com.github.aux.hanzov69.pcl-access-groups`. List it under `calls:` and `suggest:`.
`GET /people` answers every person with their default group, `GET /people/{subject}` one person,
and one `membership` event is published each time a person's default group changes.
`openapi.json` describes every route.

## Building

As the filament accounting extension: `make check`, `make release`, `make install`. The store
tests run on SQLite, and on Postgres as well when `ACCESS_GROUPS_TEST_POSTGRES_DSN` names a
server. After a change to `openapi.json`, run `make client` and commit what it writes.

## License

OCL v1.1 + Micro v1 + NoSaaS v1 + SWAtt v1, the license of Prusa Connect. See `LICENSE`.
