# Access & Groups for Prusa Connect

An extension for the local-first [Prusa Connect](https://github.com/prusa3d/prusa-connect) server
that lists the people who can sign in, puts them in groups, and lets an administrator set what
each person and each group may do: on the whole server, on each printer, on the file storage and
on extensions.

Status: pre-release, built and tested against Prusa Connect `0.1.0-beta.3`. Not yet on the
marketplace. See [Trying it](#trying-it).

![What one person may do: the whole server, the file storage, extensions and each printer](docs/access.jpg)

## Why

A server that signs people in through an identity provider keeps no list of them: its People page
shows only its own accounts, and there is no screen to give a person from the provider access to a
printer. This extension is that screen. It also gives other extensions a group for each person.

## On its own

Access & Groups needs no other extension. Alone, it is the access screen for a shared farm:

- **Lists people** from four places: the server's own accounts, the identity provider (authentik),
  people an administrator adds by sign-in name, and anybody who opens the page. A person can be
  given access before they have ever signed in.
- **Sets access per person.** A role on the whole server and on each printer: Viewer, Operator or
  Manager. Also on the file storage, which is what lets a person upload files to print, and on
  extensions, which is what lets a person open extension pages.
- **Groups.** An administrator makes groups and picks each person's default group. Groups of the
  identity provider can be read in as well, and follow it.
- **Sets access per group.** A group can be given a role on the whole server, on the file storage,
  on extensions and on each printer. Every member gets it and loses it on leaving. A member of
  several groups gets the highest role any of them gives. "The robotics class may print on these
  two printers" is one setting.

It works with the server's own accounts, with an identity provider, or with both at once.

The page writes access through the server's own grants as the administrator who is signed in.
The extension's process writes no grant and holds no permission to, so it can give nobody
anything an administrator did not.

## What it works with

| with | what you gain |
| --- | --- |
| [Usage Accounting](https://github.com/hanzov69/pcl-usage-accounting) | Filament usage and cost reported by group, such as a class, a team or a department. Each print counts under the group its person was in when it ended. Giving people Viewer on "Extensions" here is also what lets each of them open Accounting and see their own prints and costs. |
| authentik | People and groups are read from it on a schedule, so the list and the groups follow the provider. |
| Any other extension | `GET /people` gives each person's group, and a `membership` event says when it changes. See [For other extensions](#for-other-extensions). |

With Usage Accounting and
[Spool-Sync](https://github.com/Spool-Sync/connect-plugin) beside it, a farm has the full chain:
who may print where, which spool a print used, and what each person and group spent.

## Who sees what

A person who may operate the extension is shown everybody and sets access. Anybody else who can
open the page is shown only their own entry.

## Setting it up

1. Install it and approve what it asks for. It needs a database of its own.
2. Open **Access** in the sidebar. The server's own accounts are listed at once.
3. To read people from authentik, make a service account there that may only list users and
   groups, and set `idp`, `idp_url` and `idp_token` below. Set `idp_subject` to the subject mode
   of the server's application in authentik.
4. Make groups, or let the provider's groups in, and set what each may do.

Settings (`resources.sink.access-groups.config`):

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

## Trying it

Until it is on the marketplace, build it and install the build:

```bash
make release   # release/: module.yaml, ui/, one binary per platform
prusa-connect module add github.com/hanzov69/pcl-access-groups@0.1.0 -config <your config.yaml> -from release -approve
```

`make install` does the same into a throwaway server under `bin/try` and prints how to start it.

## Known limits

- A change in who is in a group that nobody made on the page, such as one the identity provider
  made, gives and takes no access until an administrator opens the page and applies it. The page
  says how many changes are waiting. The extension's process cannot write a grant itself.
- A role a person holds through a group and the same role given to them alone are one grant on the
  server. Leaving the group withdraws it.
- A role on one printer does not include uploading files. That needs Operator on the file storage.
- A person has one default group, which is the one other extensions report them under. They can
  be a member of more.
- Only authentik is read. Any other provider's people are added by sign-in name.
- A person the provider no longer lists stays in the directory. Their grants are not withdrawn.
- Blocking a person on a printer, and the owner and admin roles, are not offered here.
- Seen on Prusa Connect 0.1.0-beta.2 and 0.1.0-beta.3: after installing or upgrading an extension
  that calls this one, its calls may be refused until the server itself is restarted.

## For other extensions

The id is `com.github.aux.hanzov69.pcl-access-groups`. List it under `calls:` and `suggest:`.
`GET /people` answers every person with their default group, `GET /people/{subject}` one person,
and one `membership` event is published each time a person's default group changes.
`openapi.json` describes every route.

## Building

Needs Go (the version in `go.mod`), Node 22.12+ and pnpm. Until the Prusa Connect SDK is
published, both halves build against a checkout of Prusa Connect at `CORE_REF` (Makefile), which
`make` clones into `.core/`.

```bash
make check     # Go vet and tests, the client is current, the UI's lint, types and build
make release   # release/: module.yaml, ui/, one binary per platform
make install   # installs release/ into bin/try with Prusa Connect's own `module add`
```

The store tests run on SQLite, and on Postgres as well when `ACCESS_GROUPS_TEST_POSTGRES_DSN`
names a server. After a change to `openapi.json`, run `make client` and commit what it writes.

## License

OCL v1.1 + Micro v1 + NoSaaS v1 + SWAtt v1, the license of Prusa Connect. See `LICENSE`.
