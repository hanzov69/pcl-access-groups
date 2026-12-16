# Access & Groups for Prusa Connect

An extension for the local-first [Prusa Connect](https://github.com/prusa3d/prusa-connect) server
that lists the people who can sign in, puts them in groups, and lets an administrator set what
each person and each group may do: on the whole server, on each printer, on the file storage and
on extensions.

Status: on the Prusa Connect marketplace. Install it from the Extensions page of your server.
Built and tested against Prusa Connect `0.1.0-beta.3`. To build it yourself, see
[Trying it](#trying-it).

![Access & Groups: decide who gets to touch which printer](docs/cover.png)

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
- **Sets access per person.** A role on the whole server, Viewer or Operator, and on each
  printer: Viewer, Operator or Manager. Also on the file storage, which is what lets a person upload files to print, and on
  extensions, which is what lets a person open extension pages.
- **Groups.** An administrator makes groups and picks each person's default group. Groups of the
  identity provider can be read in as well, and follow it.
- **Sets access per group.** A group can be given a role on the whole server, on the file storage,
  on extensions and on each printer. Every member gets it and loses it on leaving. A member of
  several groups gets the highest role any of them gives. "The robotics class may print on these
  two printers" is one setting. The page lists each grant that follows from it, and writes them
  when the administrator confirms.

It works with the server's own accounts, with an identity provider, or with both at once.

The page writes access through the server's own grants as the administrator who is signed in.
The extension's process writes no grant and holds no permission to, so it can give nobody
anything an administrator did not.

## What it works with

| with | what you gain |
| --- | --- |
| [Usage Accounting](https://github.com/hanzov69/pcl-usage-accounting) | Filament usage and cost reported by group, such as a class, a team or a department. Each print counts under the group its person was in when it ended. Giving people Viewer on "Extensions" here is also what lets each of them open Accounting and see their own prints and costs. |
| authentik | People and groups are read from it on a schedule, so the list and the groups follow the provider. |
| Any other extension | `GET /people/{subject}` gives a person's group, and a `membership` event says when it changes. See [For other extensions](#for-other-extensions). |

With Usage Accounting and
[Spool-Sync](https://github.com/Spool-Sync/connect-plugin) beside it, a farm has the full chain:
who may print where, which spool a print used, and what each person and group spent.

## Who sees what

An administrator here is a person who may configure the extensions: an admin of the server, or
a person given Manager on "Extensions". Only an administrator is shown everybody, changes
anything, or applies access. The server lets any Operator reach an extension's routes. This one
asks the server about each caller and refuses everybody else.

| who | is shown | may change |
| --- | --- | --- |
| An administrator | everybody, every group, the identity provider's state, what is waiting | everything |
| Anybody else who can open the page, an Operator included | their own entry and the groups they are in | nothing |
| Another extension | each person's subject and default group | nothing |

If the server cannot answer, or the check was not approved at install, nobody is an
administrator.

## Setting it up

1. Install it and approve what it asks for: a database of its own, the list of the server's
   accounts, and the check `configure_resource`, which is how it tells an administrator.
2. Open **Access** in the sidebar as an admin of the server. The server's own accounts are
   listed at once.
3. To read people from authentik, make a service account there that may only list users and
   groups, and set `idp`, `idp_url` and `idp_token` below. Set `idp_subject` to the subject mode
   of the server's application in authentik, and `idp_issuer` to the server's own
   `core.auth.issuer`.
4. Make groups, or let the provider's groups in, and set what each may do.
5. Review what follows. After a change that gives or takes access through a group, the page
   lists every grant it would withdraw and add, with the person, the object and the role.
   Nothing is written on the server until you confirm. A grant the server refuses is listed
   with the reason and the rest go on.

Settings (`resources.sink.access-groups.config`):

| key | default | meaning |
| --- | --- | --- |
| `idp` | empty | `authentik` to read people and groups from it |
| `idp_url` | empty | the provider's address. It must be `https://` |
| `idp_allow_http` | `false` | take an `http://` address in `idp_url`. The token then travels in the clear |
| `idp_token` | empty | an API token that may list users and groups. Use an account that can do nothing else |
| `idp_subject` | `username` | the provider's subject mode for the server's application: `username`, `email`, `uuid` or `id`. authentik's default, the hashed user id, cannot be read and is not supported |
| `idp_issuer` | empty | the issuer the server signs people in with, its `core.auth.issuer`. The server gives a person whose name at the provider is not lowercase letters, digits and `-`, such as an address, an id made from the issuer and the name. With this set they are listed under that id. Without it they are left out and counted on the page |
| `idp_only_group` | empty | read only the members of this group, the one allowed to sign in to the server |
| `idp_sync_groups` | `true` | whether the provider's groups become groups here |
| `idp_group_prefix` | empty | take only groups whose name begins with this, and drop it from the name |
| `idp_sync_minutes` | `15` | how often the provider is read. Zero reads it only on request |

What the provider cannot do:

- Take over a group made on the page. A provider's group with the same name is left out, and the
  page says so. Of two of its groups with one name, the first by the provider's id is taken.
- Empty the directory by answering nothing. A read that would remove more than half of its
  groups, or that lists fewer than half of the people it listed last time, is not applied. This
  holds once it gave at least four. The page says what it listed and offers "Sync anyway".
  Narrowing `idp_only_group` or `idp_group_prefix` on purpose meets the same refusal once.
- Send the token elsewhere. A redirect is not followed.

## Trying it

To run a build of your own instead of the marketplace's release:

```bash
make release   # release/: module.yaml, ui/, one binary per platform
prusa-connect module add github.com/hanzov69/pcl-access-groups@0.1.2 -config <your config.yaml> -from release -approve
```

`make install` does the same into a throwaway server under `bin/try` and prints how to start it.

## Known limits

- The extension's process cannot write a grant. A change in who is in a group that nobody made
  on the page, such as one the identity provider made, gives and takes no access until an
  administrator opens the page, reviews it and confirms. The page says how many changes wait.
- A person given Manager on "Extensions" is an administrator here, and can set a role for a
  group that they could not give themselves. The server refuses the grants they may not write,
  and an admin who applies them is shown each one first. Give Manager on "Extensions" only to
  people you would let set access.
- The review shows 500 grants at a time. More are offered after those are applied.
- If who is in a group changes between the review and the confirm, a grant already written may
  no longer be wanted. No record of it is kept, the result lists it, and it is not withdrawn
  by itself.
- A role a person holds through a group and the same role given to them alone are one grant on
  the server. Leaving the group withdraws it.
- A role on one printer does not include uploading files. That needs Operator on the file storage.
- A person has one default group, which is the one other extensions report them under. They can
  be a member of more.
- Only authentik is read, and at most 10,000 people. Any other provider's people are added by the
  id the server knows them under.
- A person the provider no longer lists stays in the directory. Their grants are not withdrawn.
- The search is case-insensitive for the letters a to z only on SQLite.
- Blocking a person on a printer, and the owner and admin roles, are not offered here.
- Seen on Prusa Connect 0.1.0-beta.2 and 0.1.0-beta.3: after installing or upgrading an extension
  that calls this one, its calls may be refused until the server itself is restarted.

## For other extensions

The id is `com.github.aux.hanzov69.pcl-access-groups`. List it under `calls:` and `suggest:`.
`GET /people/{subject}` answers `{"subject": "user:ana", "group": {"id": 3, "name": "Lab"}}`. `group`
is absent for a person with no default group, and an unknown person is a 404. `GET /people`
answers the same for everybody, a page at a time: `limit` (200, at most 500), `offset`, and
`total` in the answer. An extension is told nothing else of a person and may call no other
route. One `membership` event is published each time a person's default group changes.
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
