# seabird-core

[![Static Badge](https://img.shields.io/badge/repository-blue?logo=git&label=%20&labelColor=grey&color=blue)](https://github.com/seabird-chat/seabird-core)

Seabird has been an IRC bot for the last 10 years in many different
incarnations. This version is a gRPC service which exports a number of functions
to easily interact with chat services.

This server acts only as an event broker - you will need both a running chat
backend and some sort of plugin in order for anything visible to happen.

## Running

```sh
nix develop
just run serve --bind-host 127.0.0.1:11235 --database-url file:seabird-core.db
```

`just test` runs the tests, `just check` adds vet and the race detector, and
`just fmt` formats everything.

The protocol is defined in the `proto` submodule, which is
[seabird-chat/proto](https://github.com/seabird-chat/proto). The code
generated from it is committed in `internal/pb`, so building doesn't need the
submodule. To change the protocol, check it out with `git submodule update
--init`, move it to the proto commit you want, and run `just generate`.

## Configuring

Every flag can also be set with a `SEABIRD_` environment variable:

- `SEABIRD_DATABASE_URL` (required) - the SQLite database holding auth tokens,
  as a filename or a `file:` URI. Tokens are rows in its `seabird_auth_tokens`
  table, managed with `seabird-core token` (see below). Backends, channels and
  users are stored in `seabird_backends`, `seabird_channels` and
  `seabird_users` (see below).
- `SEABIRD_BIND_HOST` (optional, defaults to `:11235`) - which host/port to bind
  the gRPC service to. It isn't TLS encrypted, so you may want to put it behind a
  reverse proxy.
- `SEABIRD_METRICS_BIND_HOST` (optional, off by default) - which host/port to
  serve metrics on, such as `127.0.0.1:21235` (see below).
- `SEABIRD_LOG_LEVEL` and `SEABIRD_LOG_FORMAT` (optional, default `info` and
  `json`) - the log level (`debug`, `info`, `warn` or `error`) and format
  (`json`, `pretty` or `text`).

## Auth tokens

Every plugin and backend authenticates with a token. The `token` subcommands
take the same `--database-url` as `serve`:

```sh
seabird-core token create --database-url seabird-core.db my-plugin
seabird-core token list --database-url seabird-core.db
seabird-core token delete --database-url seabird-core.db 3
```

`create` prints the new token, which starts with `sbt_`; `list` never shows
keys. A name can have several tokens, so a token can be replaced without
downtime by creating the new one before deleting the old.

## Metrics

With `SEABIRD_METRICS_BIND_HOST` set, core serves metrics in Prometheus format
at `/metrics` on that address. They cover messages, backends, plugins and RPCs.

The endpoint has no authentication or TLS, so bind it to loopback or a private
network. Anyone who can reach it can see the names of channels, groups, backends
and auth tokens, but never who said something or what they said.

## Backends, channels and users

Core keeps track of every backend, channel and user it has seen, and gives each
an ID that plugins use to refer to it, such as `sbc_5k2q8mzx7v1rc`. `backend
list`, `channel list` and `user list` show them, along with what each backend
calls its channels and users:

```sh
seabird-core channel list --database-url seabird-core.db
```

## Messages and replies

Messages get IDs too, like `sbm_3f9ht1w6q0d2e`. Core gives one to each message
a backend reports with an ID of its own, such as an IRC msgid or a Discord
message ID, and to each message a plugin sends. Plugins see the ID of a message
and of the message it replies to, if any, in chat events, and get the ID of
what they send in the response. A plugin replies to a message by passing its ID
as `reply_to_id` when it sends.

Backends that can reply natively are asked to, and the rest send an ordinary
message. A reply to a message a backend has no copy of, such as one that was
sent in another channel, is also sent as an ordinary message. Core keeps the
IDs of messages and who wrote them, never what they said, and doesn't remove
them. A message relayed through a channel group, or split into several parts by
its backend, stays one message, so a reply to any copy is a reply to the
original on every member that has it.

## Channel groups

A channel group bridges channels across backends, such as an IRC channel and a
Discord channel, into one conversation. Plugins see the group as a single
channel with an ID like `sbg_8d3kq0x2m7vnc`, and a member channel's own ID
refers to its whole group. Chat in any member is relayed to the others, and
anything a plugin sends to the group goes to every member. See [Messages and
replies](#messages-and-replies) for how replies work across a group.

Groups are managed with the `group` subcommands, which take the same
`--database-url` as `serve`:

```sh
seabird-core group create --database-url seabird-core.db main
seabird-core group add --database-url seabird-core.db main sbc_r7mn7h863jvb8 sbc_jhh1jvfqh8ntg
seabird-core group list --database-url seabird-core.db
```

`remove` takes channels back out of a group, and `delete` removes a group,
leaving its channels ungrouped. A channel can only be in one group. A running
core sees changes the next time it looks a channel up, but plugins aren't sent
updates for them, so they may need restarting.

Relayed messages name their author and the backend they came from. Backends
that support it show the author themselves, such as by posting under their
name, and the rest get it at the start of the message, as in "alice (Discord):
hi". The backend is shown by the display name it gives core, or by its type,
such as "discord", if it gives none.
