# Metrics for seabird-core

Or: Counting Seabirds Before They Hatch

Status: approved 2026-12-16.

## Why

seabird-core passes chat between chat backends (IRC, Discord and so on) and
plugins. Today the only way to see what it is doing is its logs, and those only
cover problems. There is no way to tell how many messages a channel gets,
whether messages relayed between bridged channels arrive, how often calls from
plugins fail, or whether a plugin keeps falling behind.

Core will export metrics that answer those questions, in the format Prometheus
reads. The seabird hosts already run Alloy, which collects metrics in that
format from local services and pushes them to Grafana's metrics store (Mimir),
so core only has to offer them.

## Goals

- Count messages per channel and per conversation, including relayed ones, and
  whether they were delivered.
- Show what backends send core, how long they take to answer, and whether they
  are connected.
- Show event streams, events sent and disconnects for falling behind, for each
  plugin.
- Count calls to core by method, client and result.
- Export nothing unless it is turned on.

## Non-goals

- Tracing. Spans would explain why a single request was slow, but the hosts have
  nowhere to send them yet. Following a request into a backend would also need a
  protocol change, since all of a backend's requests share one stream.
- Timings for calls to core and for handling backend events. These are left for
  spans. For sends, the call mostly waits on the backend, which is measured.
- Stats per user. Each person who speaks would add series that last until core
  restarts. Core's database already records who wrote each message that has an
  ID, so these can come from there later.
- Dashboards and alerts, which belong in seabird-dashboards.

The design has failed if metrics can break chat, if they are reachable from the
internet in the seabird deployment, or if they reveal users or what they said.

## Approaches

1. **Prometheus metrics labelled by channel, not user (chosen).** The number of
   series stays in the hundreds and only grows with channels.
2. **Prometheus metrics labelled by channel and user.** This works on a small
   network, but grows with everyone who ever speaks. It also undercounts people
   who rarely speak, since Prometheus misses the first message in a new series,
   and puts a record of each person's activity in Grafana.
3. **The first approach, plus user stats from the database.** Nothing in the
   first approach rules this out, so it can be added later.

Other ways of getting the data out were also considered. Deriving metrics from
logs would need far more logging and can't show current state well. Pushing them
over OpenTelemetry's protocol (OTLP) is a heavier dependency and needs a new
receiver in Alloy. StatsD needs an extra service and gains nothing.

## Settings and security

There is one setting: `--metrics-bind-host` on `serve`, or
`SEABIRD_METRICS_BIND_HOST`. It is the address to serve metrics on, such as
`127.0.0.1:21235`. It is empty by default, which means no listener.

Metrics get their own listener because the gRPC port is public: in the seabird
deployment it binds every interface and is proxied by Caddy. The metrics
listener serves `/metrics` over plain HTTP and nothing else, so no profiling
endpoints. It has no authentication, so the README will say to bind it to
loopback. Core doesn't enforce that, since a container may need another address.

The metrics include channel names, group names, backend names and the names of
auth tokens. In the seabird deployment, people who can see them in Grafana can
already read chat in the logs there. User names, user IDs, message IDs, message
text and the tokens themselves are never exported.

If the address can't be bound, core doesn't start, so a mistake is noticed right
away. If the listener fails later, core logs an error and keeps running.

## Channels and conversations

Channels on different backends can be bridged into a channel group, which
plugins see as a single channel. The metrics therefore use two IDs:

- `channel_id` is a real channel on one backend (`sbc_...`).
- `plugin_channel_id` is the channel as plugins see it: the group's ID
  (`sbg_...`) if the channel is in one, and otherwise the channel's own ID. It
  is named after the `pluginChannel` type in the code.

If a plugin sends one message to a group of an IRC and a Discord channel, the
conversation's count goes up by one, and so does the count for each of the two
channels. If Discord refuses it, only that channel's count shows an error.

IDs are used as labels instead of names, so renaming a channel doesn't split its
history. Queries get the names from the `_info` metrics, as in this example,
which graphs each channel by name:

```
sum by (channel_id) (rate(seabird_channel_messages_total[5m]))
  * on (channel_id) group_left (name) seabird_channel_info
```

## Metrics

Every name starts with `seabird_`. Names ending in `_total` are counters, which
only go up until core restarts. `backend_request_duration_seconds` is a
histogram with the client library's default buckets, which reach 10 seconds and
so cover the 5 second request timeout. The rest are current values, and those
ending in `_info` are always 1.

| Metric | Labels | What it counts |
|---|---|---|
| `messages_total` | `plugin_channel_id`, `source` | Messages in a conversation, each once |
| `channel_messages_total` | `channel_id`, `direction`, `result` | Each copy received, sent or relayed in a channel |
| `private_messages_total` | `backend_id`, `direction`, `result` | Private messages |
| `backend_connected` | `backend_id` | 1 if the backend is connected, otherwise 0 |
| `chat_events_total` | `backend_id`, `event` | Everything a backend sends after its hello, including replies |
| `backend_request_duration_seconds` | `backend_id`, `request`, `result` | Time from making a request to its outcome, including time queued |
| `event_streams` | `client` | Open plugin event streams |
| `events_published_total` | `event` | Events published to plugins, each once |
| `events_sent_total` | `client` | Events sent to each plugin |
| `event_streams_lagged_total` | `client` | Streams ended because the plugin fell behind |
| `rpcs_total` | `method`, `client`, `code` | Calls that have ended, from plugins and backends |
| `plugin_channel_info` | `plugin_channel_id`, `name`, `grouped` | Every conversation, including empty groups |
| `channel_info` | `channel_id`, `plugin_channel_id`, `backend_id`, `name` | Every known channel |
| `backend_info` | `backend_id`, `backend_type`, `name` | Every known backend |
| `build_info` | `version` | The running version |

The client library's standard Go and process metrics are exported too, under
their usual names.

### Label values

- `source` is `chat` or `plugin`.
- `direction` is `received` from a backend, `sent` by a plugin, or `relayed` from
  another member of the group. Private messages are never relayed.
- `result` on messages is one of:
  - `ok`: received, or the backend said it was sent.
  - `offline`: the backend wasn't connected, so it wasn't tried.
  - `dropped`: the backend's relay queue was full. Only relays can be dropped.
  - `error`: anything else, including a timeout or the backend disconnecting
    partway through, when it may have been sent.
- `result` on backend requests is `ok`, `failed` (the backend refused),
  `timeout`, `disconnected` or `canceled` (the caller gave up, or the request was
  a relay and its backend's stream ended).
- `event` and `request` are the protocol's own field names, such as `message`,
  `join_channel` or `send_message`.
- `client` is the auth token's name. It is empty if authentication failed, since
  nothing the caller claims can be trusted.
- `method` is the gRPC method without its service, such as `SendMessage`, and
  `code` is the gRPC status sent to the client, such as `OK` or `NotFound`.
- `grouped` is `true` or `false`.
- `name` is the display name. A channel without one falls back to its own
  `channel_id`, not what its backend calls it, since that can identify a user.
  A backend without one falls back to the name in its hello.

### What counts as a message

Messages, mentions, actions and commands from a backend all count as received
messages, as do their private versions. They are counted once they have been
published to plugins. Chat that a backend reports with no channel only appears
in `chat_events_total`.

`SendMessage` and `PerformAction` calls count as sent, and so do their private
versions. They are counted once the channel or user has been found, whether or
not delivery works. Requests naming an unknown channel or user only appear in
`rpcs_total`, so callers can't create series by making up IDs.

Plugin sends are counted per member because the call itself succeeds if any
member of a group gets the message. `rpcs_total` can't show a partial failure.

A relay to a member whose backend is disconnected is skipped silently today. It
will count as `offline`, as will any relay still queued when its backend
disconnects.

Streaming calls are counted in `rpcs_total` when they end, so open streams only
show up in `event_streams` and `backend_connected`.

## Implementation notes

- Use `github.com/prometheus/client_golang` with a registry of its own instead
  of the global one, so tests don't share state. The new dependency needs a
  matching `vendorHash` in `flake.nix` in the same commit.
- Always count in memory and only make the listener optional, so there is one
  code path to test.
- Existing choke points cover most of it: `serveRPC`, `publish`,
  `issueRequest`, `handleChatEvent`, `StreamEvents`, `sendToMember`, `forward`
  and the relay code. The `EventBroker` interface doesn't need to change.
- Read the `_info` metrics and the list of backends from the database at each
  scrape. The `group` commands change the database from another process, so
  values kept in memory would go stale. Bound the queries with a timeout, and if
  they fail, log it and still serve the other metrics.
- Start each known channel's and backend's message counters at zero when core
  starts, and a new one's when it is first seen. Otherwise Prometheus misses the first
  message after each restart.
- Document the setting and how to bind it safely in the README.

Tests should cover the group example above, offline and dropped relays, a failed
login, a plugin falling behind, a scrape with a failing database, and that
nothing listens when the setting is empty.

## Rollout

The setting is off by default, so core can be released without other changes.
Turning it on is a change to the `seabird-core` module in seabird-nix: set
`SEABIRD_METRICS_BIND_HOST` to a loopback address, and add the same address to
`seabird.telemetry.scrapeTargets`. Staging and production share that module but
run different versions of core, so either make it a per-host option and turn it
on in staging first, or wait until production has a release with metrics.
