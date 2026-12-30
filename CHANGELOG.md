# Changelog

Every release, newest first. **Breaking** marks a change that needs you to
act when you upgrade; [docs/upgrading.md](docs/upgrading.md) says what to
do. Each release's binaries, image and chart are on its
[GitHub release](https://github.com/telflo/opamp-server/releases).

## 0.4.1 (2026-12-29)

- The quick start's collector runs opampsupervisor and otelcol-contrib
  0.166.0 (was 0.162.0); build it for another version with
  `--build-arg SUPERVISOR_VERSION=<version>`. The server is tested
  against 0.162.0, 0.163.2 and 0.166.0.
- Documentation: rollback needs a supervisor that reports whether a
  configuration applied. Before opampsupervisor 0.161.0 that takes
  `capabilities.reports_remote_config: true`: until then,
  `accepts_remote_config` lets the supervisor receive and run a
  configuration but not report whether it applied. Without the key,
  collectors keep working as before, but neither rollback mode can roll
  them back. From 0.161.0 `accepts_remote_config` covers both; 0.163.0
  and later refuse to start with the key set. 0.4.0 said only "0.157.0 or
  later" for `supervisor_rollback`.
- Documentation: a collector whose supervisor never reported a
  configuration's status (before 0.161.0, without
  `reports_remote_config`) still reads `pending` after it is upgraded or
  reinstalled with the same identity (its supervisor's storage kept): its
  old supervisor saved no status to report, and the server doesn't send
  the configuration it already sent again. Assign it a changed
  configuration (any change, a comment will do), or reinstall it with
  fresh storage so it enrolls as a new collector.
- Documentation: a supervisor older than 0.157.0 refuses to start with
  `agent.automatic_config_rollback` set (`'agent' has invalid keys`), so
  it can't run in a `supervisor_rollback` fleet. Put its collectors in a
  `telflo_rollback` fleet instead.

## 0.4.0 (2026-12-29)

- **Breaking:** every existing fleet defaults to the `telflo_rollback` mode, so
  rollbacks are on from this release: on a collector's first failure the
  server pushes the last configuration that collector ran successfully, and
  never offers the failed one again until a new configuration or a retry.
  A fleet's mode can't be changed: to keep the old behaviour, create a
  fleet with `{"configRollback": "no_rollback"}` and enroll its collectors
  with that fleet's token; a failure is only recorded in this mode. A
  rollback returns a collector to a configuration it ran successfully, so
  a collector with no such history (a new collector's first configuration,
  or the first push after the upgrade) isn't rolled back: it reads
  `failed`.
- **Breaking:** a collector's sync can be `rolledBack` (the API, and a
  required `rolledBack` count in the fleet summaries): its latest
  configuration failed and it went back to an earlier one. One that then
  fails on that earlier configuration too reads `failed`. A client that
  validates the sync values strictly must accept `rolledBack` before 0.4.0
  is deployed.
- **Breaking:** `DELETE …/configurations/{c}/publications` is removed:
  publications are history, which a rollback rebuilds from. Delete one
  publication at a time with `DELETE …/publications/{p}`, still refused
  `409` `publication_in_use` while a group or a collector uses it.
- **Breaking:** enrollment refuses (`403`) a new collector whose
  `telflo.supervisor_rollback` attribute disagrees with its fleet's mode:
  `true` is required in a `supervisor_rollback` fleet and refused in the
  others. A missing attribute counts as `false`, so `telflo_rollback` and
  `no_rollback` collectors don't need it. Collectors already enrolled are
  never checked, so collectors from 0.3.x keep polling.
- **Breaking:** the `opamp.outcome` span attribute's values changed on the
  poll: `config_redelivered` is gone, and `config_rolled_back`,
  `rollback_target_pushed`, `config_repushed`, `config_marked_failed`,
  `supervisor_rolled_back`, `history_conflict` and `rollback_mode_mismatch`
  are new. A dashboard or alert keyed on `config_redelivered` must change.
- A fleet has a `configRollback`: `telflo_rollback` (the default),
  `no_rollback` or `supervisor_rollback` (the supervisor rolls back itself,
  and the server records it; it needs opampsupervisor 0.157.0 or later,
  the first with `agent.automatic_config_rollback`). It is chosen when the
  fleet is created and fixed for the fleet's life: a `PATCH` that names it
  is refused `400`. See [docs/STATE_MODEL.md](docs/STATE_MODEL.md#rollback).
- A collector's `effective` has a `publication`: the published version it
  runs (`id`, `configuration`, `version`), or null when unknown. After a
  rollback it names the version rolled back to, while `resolution` and
  `served` still name the one assigned.
- `POST …/fleets/{f}/collectors/{c}/retry` offers a rolled-back or failed
  configuration again. Until the collector's next poll sends it, the
  collector reads `pending`.
- A `failed` configuration is re-sent at most every 3 minutes, as a stuck
  failed collector was; a rolled-back one never gets the failing
  configuration again.
- Schema 14: `config_hist`, `rendered_configs` and `fleets.config_rollback`
  (additive).

## 0.3.3 (2026-12-14)

- Built with Go 1.27.5, which fixes vulnerabilities in Go 1.27.4's
  `net/http` (HTTP/2 included), `mime/multipart` and `encoding/json`
  (GO-2026-7037, GO-2026-7038, GO-2026-7039, GO-2026-7049, GO-2026-7051,
  GO-2026-7052). The image's build stage is Go 1.27.5 on Alpine 3.25.
- golang.org/x/net is 0.65.0, which fixes GO-2026-7052 in x/net too, with
  golang.org/x/crypto 0.61.0, golang.org/x/sys 0.51.0 and
  golang.org/x/text 0.45.0.
- OpenTelemetry is 1.48.0 (its log exporter 0.24.0, the runtime
  instrumentation 0.73.0), and kin-openapi 0.154.0. No schema change.

## 0.3.2 (2026-11-27)

- `migrate` no longer hangs on a database that takes its connection but
  never answers. Its connection gives up after 10 seconds (the URL's
  `connect_timeout` when it sets one), and each attempt, the checks after
  the connection included, after 30. While the database can't be reached
  or isn't ready, it tries again, waiting from 1 second up to 10 between
  attempts, for up to 2 minutes, logging each attempt, then exits 1. A
  failed login or a refusal still ends it at once.
- The chart's `wait-for-postgres` init container runs with an external
  Postgres too, against `externalDatabase.host` and `port`, before
  `migrate`, in both Deployments. With `externalDatabase.urlKeys` the chart
  doesn't know the host and there's none: `migrate`'s own retries are what
  waits. It runs `postgres.image`, so a chart that mirrors images needs that
  image with an external Postgres too. Each try's line is now in its log.

## 0.3.1 (2026-11-25)

- golang.org/x/net is 0.63.0, with golang.org/x/crypto 0.59.0,
  golang.org/x/sync 0.25.0, golang.org/x/sys 0.50.0 and golang.org/x/text
  0.44.0. No schema change.

## 0.3.0 (2026-11-15)

- **Breaking.** The database, its schema and its roles are renamed, so
  they name this server and leave room for other Telflo databases beside
  it: the database is `telflo_opamp_server`, the schema `opamp_server`,
  and the roles `telflo_opamp_server_owner`, `telflo_opamp_server_runtime`
  and `telflo_opamp_server`. The chart's `postgres.database` and
  `externalDatabase.database` default to the new name. A 0.2.4 database
  isn't renamed in place: [docs/upgrading.md](docs/upgrading.md).
- Built with Go 1.27.4, which fixes a `net/http` vulnerability in Go
  1.27.3 (GO-2026-6859).
- pgx, the PostgreSQL driver, is 5.13.0.

## 0.2.4 (2026-11-07)

The first public release of opamp-server, with its binaries, image and
Helm chart.

- `serve` refuses `compose.yaml`'s committed management secret and
  encryption key unless `OPAMP_ALLOW_DEVELOPMENT_SECRETS` is `true`, which
  only `compose.yaml` sets.
- The agent endpoint answers headers over 16 KiB `431`, and holds at most
  `OPAMP_AGENT_MAX_CONNECTIONS` connections open (10,000 by default).
- [docs/security.md](docs/security.md) says what a fleet's collectors and
  an API key's holder can do, and how to answer a leaked encryption key or
  bearer.
