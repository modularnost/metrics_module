# metrics_module

CPU, memory, network traffic and block I/O history for the
[modularnost](https://github.com/modularnost/panel) panel: sampled from the
core, kept in SQLite, sent as charts the panel draws. Permission: `stats:read`.

It adds a **Metrics** entry to the menu and a **Metrics** tab to every
service's page. Both are pages of blocks (a table, a chart per number, a range
to pick) that the panel draws in its own look, theme and phone layout; the
module sends numbers and units, not HTML. Open pages refresh after each sample.
When the panel reports which pages have viewers, Metrics sends change
notifications only for those pages. If the page hint is missing or invalid, both pages receive notifications.
Sampling runs even when no page is open.

## Install

Use a Contract 4 panel with UI 2 and a matching Metrics image. Set
`METRICS_IMAGE` to the candidate image pinned by digest and `PANEL_NETWORK`
to the panel overlay network. For a new installation on a single manager:

```sh
docker volume create metrics_data
docker service create --name metrics_module \
  --network "${PANEL_NETWORK:?Set PANEL_NETWORK}" \
  --label panel.module=metrics \
  --mount type=volume,source=metrics_data,target=/data \
  --constraint node.role==manager \
  --env PANEL_CORE_URL=http://panel:8080 \
  "${METRICS_IMAGE:?Set METRICS_IMAGE}"
```

For an existing service, back up the database and keep the original volume,
node placement, `DB_PATH` and retention settings. Upgrade alongside the panel.

```sh
docker service update --image "$METRICS_IMAGE" \
  --label-rm panel.module.name --label-rm panel.module.version \
  --label-add panel.module=metrics metrics_module
```

Approve `stats:read` under **Modules / Installed**. The first successful sample
populates the overview without a page visit. A 403 skips the sample. Restoring
permission resumes collection on the next tick. A 401 requires fresh discovery.

The volume holds the history, so it must stay on one node — pin a hostname if
the cluster has several managers.

The Metrics process runs as UID and GID `10001`. The entrypoint updates the
ownership of `/data` and the default SQLite files before dropping privileges,
so named volumes from earlier images can be reused. For a custom `DB_PATH`
or a service with an explicit user, give that user write access to the
database, its sidecars, and its parent directory before upgrading.

## Environment

| | Default | |
| --- | --- | --- |
| `PANEL_CORE_URL` | `http://panel:8080` | |
| `PANEL_MODULE_NAME` | `metrics` | must match the `panel.module` label |
| `DB_PATH` | `/data/metrics.db` | |
| `SAMPLE_INTERVAL` | `30s` | one `/internal/stats` call costs ~1s |
| `RETENTION` | `168h` | older rows are deleted on every write |
| `ADDR` | `:8080` | |

## Token

The core sends the token with every `/manifest` fetch. The module checks a new
token and module ID via `GET /internal/self` before using it. This also refreshes the token when the
core restarts with a new `PANEL_MODULE_SECRET`. Both history pages require the
verified module name and token sent by the panel. Set `PANEL_CORE_URL` to the
direct address of the core. Requests with credentials never follow redirects.

## What it keeps

The module reads `items` from `GET /internal/stats`. Failed node rows are skipped while healthy replicas are recorded. History stays keyed by service name, so service tabs and standalone pages share the same data across upgrades. The module accepts stats responses up to 16 MiB. A larger response is logged
and the sample is skipped.

One row per service per tick: CPU, memory and cumulative traffic/I/O summed
across replicas, memory limit per replica, replica count. Traffic and I/O
graphs calculate bytes/s from adjacent samples. At 30s that is ~2900 rows per
service per day. Charts bucket the range into <=180 points in SQL.

On databases upgraded from before the traffic and I/O counters were added,
earlier versions could store replica counts and counters in the wrong columns.
New samples use explicit column names. Existing rows expire under the configured
retention period. Treat those historical counts and rates as unreliable until then.

No per-replica or per-node history, no alerting, no downsampling into hourly
rows — add that when a retention window longer than a week is wanted.

## Build

`go test ./... && docker build -t metrics-module:latest .`
