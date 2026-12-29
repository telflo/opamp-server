# Upgrading

**Take a backup of the database before every `migrate up`.** `serve` refuses
a schema newer than its build, so rolling back a release means restoring
that backup: you can't roll a migration back in production.

Each release, and the schema it brings a database to:

| Release | Schema |
|---|---|
| 0.4.1 | 14 |
| 0.4.0 | 14 |
| 0.3.3 | 13 |
| 0.3.2 | 13 |
| 0.3.1 | 13 |
| 0.3.0 | 13 |
| 0.2.4 | 13 |

0.2.4 is the first public release. From the next one on, a section here
for each release says what its upgrade needs from you.

## 0.4.1

No schema change and nothing to do: upgrade the image or the chart.

## 0.4.0

Schema 13 to 14, additive. Take a backup, run `migrate up`, then upgrade
the image or the chart.

- **Every fleet becomes `telflo_rollback`**: from the upgrade, a collector's
  first failed configuration is rolled back to the last one it ran
  successfully. A fleet's mode can't be changed after it is created: to
  keep the old behaviour, create a fleet with
  `{"configRollback": "no_rollback"}` and enroll its collectors with that
  fleet's token. A
  collector already running its configuration reports APPLIED and is pushed
  nothing; its history starts there. A collector with no history gets one
  push if it reports FAILED or APPLYING for its wanted configuration, is
  drifted (APPLIED for another one), or has no stored status (no `0x1000`
  capability, or it never reported). If that push fails, there is nothing
  to roll back to: what the collector ran before the upgrade has no
  history, so the server can't send it again. The collector reads `failed`
  and is sent the configuration again at most every 3 minutes, as before
  0.4.0. In a `supervisor_rollback` fleet the supervisor restores its own
  saved configuration, and the server records the rollback.
- **Your client must accept the `rolledBack` sync value** and its count in
  the fleet summaries before you deploy.
- **`DELETE …/configurations/{c}/publications` is gone.** Delete a
  publication with `DELETE …/publications/{p}`.
- **During the rollout**, while old and new pods both answer, an old pod can
  push a rolled-back configuration again.
- **Rollback needs supervisors that report whether a configuration
  applied.** Before opampsupervisor 0.161.0 that takes
  `capabilities.reports_remote_config: true`: until then,
  `accepts_remote_config` lets a supervisor receive and run a configuration
  but not report whether it applied. Without the key, collectors keep
  working as before, but neither rollback mode can roll them back. From
  0.161.0 `accepts_remote_config` covers both; don't set the key on 0.163.0
  or later, which refuse to start with it.
- **For a `supervisor_rollback` fleet**, the installs need supervisor 0.157.0
  or later (and `capabilities.reports_remote_config: true` before 0.161.0,
  as above), `agent.automatic_config_rollback: true`, a
  `config_apply_timeout` of about 30 s, and the attribute
  `telflo.supervisor_rollback: true` in the agent description:
  enrollment refuses a collector whose attribute disagrees with its fleet.
  The supervisor protects a collector only from the first configuration
  applied after the setting is on.

## 0.3.3

No schema change and nothing to do: upgrade the image or the chart.

## 0.3.2

No schema change and nothing to do: upgrade the image or the chart. With
an external Postgres, the chart now runs `wait-for-postgres` before
`migrate`, on `postgres.image`: if you mirror images, mirror that one
too.

## 0.3.1

No schema change and nothing to do: upgrade the image or the chart.

## 0.3.0: the database's new names

The database, schema and roles have new names (`telflo_opamp_server`,
`opamp_server`, `telflo_opamp_server_owner`,
`telflo_opamp_server_runtime`, `telflo_opamp_server`), and the
migrations make the new names from the start. A 0.2.4 database keeps
the old ones, and this release's `serve` refuses it. Set up a new
database with this release's bootstrap and `migrate up`
([database.md](database.md)), then register your organizations and
publish your configurations again; collectors enroll again with new
tokens.
