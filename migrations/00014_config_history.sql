-- Config rollback: a collector's config history, the recipes that rebuild
-- a past config, and a fleet's rollback mode.
--
-- A fleet's collectors may be rolled back automatically to the last config
-- that worked (telflo_rollback), or only have the supervisor's own rollback
-- recorded (supervisor_rollback), or neither (no_rollback).
--
--   * config_hist is one collector's history of the configs offered to it,
--     numbered from 1, newest last. A row is written when the server first
--     offers a hash to the collector and then only changes its status
--     (offered, served_success, rolled_back, failed, superseded), when it
--     was pushed and when it changed; its version and hash never change.
--     A collector's delete takes its rows (the cascade).
--   * rendered_configs holds a recipe per hash: the publication a hash was
--     rendered from and a snapshot of the variable values it was rendered
--     with, so a rollback target's bytes are rebuilt, never stored. The
--     rebuild is checked against the hash before it is pushed. A
--     publication's purge takes its recipes (the cascade).
--   * fleets.config_rollback is the mode, chosen when the fleet is created
--     and fixed for its life, like fleets.type: the runtime role has no
--     update on it. Its default gives every existing fleet telflo_rollback
--     without a rewrite of the table.
--   * No column but config_rollback has a default; times from the server's
--     injected clock.
--
-- Expand only: two new tables and a column with a default, so a server of
-- the previous release (whose inserts name their columns and whose reads
-- don't select it) keeps working while this goes in.
--
-- Down drops both tables, the column and revokes every grant Up made.

-- +goose Up
create table opamp_server.config_hist (
  organization_id        uuid         not null,
  collector_instance_id  uuid         not null,
  version                integer      not null,
  config_hash            text         not null,
  status                 text         not null,
  pushed_at              timestamptz  null,
  created_at             timestamptz  not null,
  changed_at             timestamptz  not null,
  constraint config_hist_pkey
    primary key (organization_id, collector_instance_id, version),
  constraint fk_config_hist_organization
    foreign key (organization_id) references opamp_server.organizations (id)
    on delete cascade,
  constraint fk_config_hist_collector_instance
    foreign key (organization_id, collector_instance_id)
    references opamp_server.collector_instances (organization_id, id)
    on delete cascade,
  constraint ck_config_hist_version_positive
    check (version >= 1),
  constraint ck_config_hist_config_hash_hex
    check (config_hash ~ '^[0-9a-f]{64}$'),
  constraint ck_config_hist_status
    check (status in ('offered', 'served_success', 'rolled_back', 'failed', 'superseded'))
);

comment on table opamp_server.config_hist is
  'a collector''s config history: one row per config the server offered it,
   numbered from 1, the newest last. Only the status, pushed_at and
   changed_at of a row change.';
comment on column opamp_server.config_hist.organization_id is
  'the organization it belongs to: every query filters on it first.';
comment on column opamp_server.config_hist.collector_instance_id is
  'the collector it was offered to, of the same organization; the row goes
   with it.';
comment on column opamp_server.config_hist.version is
  'the row''s number in the collector''s history, from 1; unique with the
   collector, so a racing writer of the next version loses. Never changes.';
comment on column opamp_server.config_hist.config_hash is
  'the SHA-256, lowercase hex, of the config bytes offered. Never changes.';
comment on column opamp_server.config_hist.status is
  'offered, served_success, rolled_back, failed or superseded.';
comment on column opamp_server.config_hist.pushed_at is
  'when the server last pushed this config to the collector, by the
   injected clock, or null when it never has (a report counts for the row
   only after it).';
comment on column opamp_server.config_hist.created_at is
  'when the server made the row, by the injected clock, never now().';
comment on column opamp_server.config_hist.changed_at is
  'when the row''s status or pushed_at last changed, by the injected clock.';

comment on constraint config_hist_pkey on opamp_server.config_hist is
  'a collector''s version is unique: the history read newest first, by the
   primary key, and the guard against two writers of the same version.';
comment on constraint fk_config_hist_organization on opamp_server.config_hist is
  'the row goes with its organization, in the same pass as every other
   table''s cascade.';
comment on constraint fk_config_hist_collector_instance on opamp_server.config_hist is
  'a history row belongs to a collector of its own organization, and goes
   with it.';
comment on constraint ck_config_hist_version_positive on opamp_server.config_hist is
  'versions count from 1.';
comment on constraint ck_config_hist_config_hash_hex on opamp_server.config_hist is
  'a SHA-256 in lowercase hex.';
comment on constraint ck_config_hist_status on opamp_server.config_hist is
  'a status is offered, served_success, rolled_back, failed or superseded.';

grant select, insert, delete on opamp_server.config_hist to telflo_opamp_server_runtime;
grant update (status, pushed_at, changed_at) on opamp_server.config_hist to telflo_opamp_server_runtime;

create table opamp_server.rendered_configs (
  organization_id  uuid         not null,
  config_hash      text         not null,
  publication_id   uuid         not null,
  "values"         jsonb        not null,
  created_at       timestamptz  not null,
  constraint rendered_configs_pkey
    primary key (organization_id, config_hash),
  constraint fk_rendered_configs_organization
    foreign key (organization_id) references opamp_server.organizations (id)
    on delete cascade,
  constraint fk_rendered_configs_publication
    foreign key (organization_id, publication_id)
    references opamp_server.publications (organization_id, id)
    on delete cascade,
  constraint ck_rendered_configs_config_hash_hex
    check (config_hash ~ '^[0-9a-f]{64}$'),
  constraint ck_rendered_configs_values_object
    check (jsonb_typeof("values") = 'object')
);

comment on table opamp_server.rendered_configs is
  'the recipe of a rendered config: the publication it came from and the
   variable values it was rendered with, one row per hash, so its bytes can
   be rebuilt and checked against the hash. The values are configuration:
   never logged.';
comment on column opamp_server.rendered_configs.organization_id is
  'the organization it belongs to: every query filters on it first.';
comment on column opamp_server.rendered_configs.config_hash is
  'the SHA-256, lowercase hex, of the rendered bytes. Never changes.';
comment on column opamp_server.rendered_configs.publication_id is
  'the publication the config was rendered from, of the same organization,
   and the row goes with it.';
comment on column opamp_server.rendered_configs."values" is
  'a JSON object: the variable values the config was rendered with.
   Configuration text: never logged.';
comment on column opamp_server.rendered_configs.created_at is
  'when the server made the row, by the injected clock, never now().';

comment on constraint rendered_configs_pkey on opamp_server.rendered_configs is
  'a hash has one recipe per organization: the lookup of a rollback target.';
comment on constraint fk_rendered_configs_organization on opamp_server.rendered_configs is
  'the row goes with its organization, in the same pass as every other
   table''s cascade.';
comment on constraint fk_rendered_configs_publication on opamp_server.rendered_configs is
  'a recipe belongs to a publication of its own organization, and goes with
   it (the purge).';
comment on constraint ck_rendered_configs_config_hash_hex on opamp_server.rendered_configs is
  'a SHA-256 in lowercase hex.';
comment on constraint ck_rendered_configs_values_object on opamp_server.rendered_configs is
  'the values are a JSON object.';

create index idx_rendered_configs_publication_id
  on opamp_server.rendered_configs (organization_id, publication_id);

comment on index opamp_server.idx_rendered_configs_publication_id is
  'how a publication''s purge cascade finds its recipes.';

grant select, insert, delete on opamp_server.rendered_configs to telflo_opamp_server_runtime;

alter table opamp_server.fleets
  add column config_rollback text not null default 'telflo_rollback',
  add constraint ck_fleets_config_rollback
    check (config_rollback in ('telflo_rollback', 'no_rollback', 'supervisor_rollback'));

comment on column opamp_server.fleets.config_rollback is
  'what the server does when a collector can''t apply a config:
   telflo_rollback pushes it the last config that worked, supervisor_rollback
   records the supervisor''s own rollback and stays out of its way, and
   no_rollback does neither. Fixed for the fleet''s life: the runtime role
   has no update on it.';
comment on constraint ck_fleets_config_rollback on opamp_server.fleets is
  'a mode is telflo_rollback, no_rollback or supervisor_rollback.';

-- +goose Down
alter table opamp_server.fleets drop column config_rollback;
revoke select, insert, delete on opamp_server.rendered_configs from telflo_opamp_server_runtime;
drop table opamp_server.rendered_configs;
revoke update (status, pushed_at, changed_at) on opamp_server.config_hist from telflo_opamp_server_runtime;
revoke select, insert, delete on opamp_server.config_hist from telflo_opamp_server_runtime;
drop table opamp_server.config_hist;
