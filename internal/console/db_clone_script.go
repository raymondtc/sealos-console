package console

// psql only interprets this CLI-generated script. User SQL is encoded as a
// literal and passed to the server only after the cloned database is verified.
const cloneCreateTemplate = `\set source '%s'
\set target '%s'
\set marker '%s'
SELECT NOT pg_catalog.pg_is_in_recovery() AS primary, EXISTS (
  SELECT 1 FROM pg_catalog.pg_database WHERE datname = :'source' AND NOT datistemplate AND datallowconn
) AS source_exists, EXISTS (
  SELECT 1 FROM pg_catalog.pg_database WHERE datname = :'target'
) AS target_exists \gset
\if :primary
\else
  \echo not-primary
  \quit
\endif
\if :source_exists
\else
  \echo source-missing
  \quit
\endif
\if :target_exists
  \echo target-exists
  \quit
\endif
SELECT d.oid AS source_oid, d.datdba AS owner_oid,
  NOT EXISTS (SELECT 1 FROM pg_catalog.pg_stat_activity WHERE datid = d.oid)
  AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_prepared_xacts WHERE database = d.datname) AS quiescent
FROM pg_catalog.pg_database d WHERE d.datname = :'source' \gset
\if :quiescent
\else
  \echo source-busy
  \quit
\endif
SELECT pg_catalog.format('CREATE DATABASE %%I WITH TEMPLATE %%I OWNER %%I ALLOW_CONNECTIONS false',
  :'target', d.datname, pg_catalog.pg_get_userbyid(d.datdba)) AS create_statement
FROM pg_catalog.pg_database d
WHERE d.datname = :'source' AND d.oid = :'source_oid'::oid AND d.datdba = :'owner_oid'::oid
\gset
SELECT :'create_statement'
\gexec
SELECT dst.oid AS target_oid
FROM pg_catalog.pg_database dst JOIN pg_catalog.pg_database src ON src.datname = :'source'
WHERE dst.datname = :'target' AND src.oid = :'source_oid'::oid
  AND src.datdba = :'owner_oid'::oid AND dst.datdba = src.datdba AND NOT dst.datallowconn \gset
SELECT pg_catalog.format('COMMENT ON DATABASE %%I IS %%L',
  :'target', :'marker' || :'source_oid' || ':' || :'target_oid')
\gexec
SELECT pg_catalog.format('ALTER DATABASE %%I ALLOW_CONNECTIONS true', dst.datname) AS enable_statement
FROM pg_catalog.pg_database dst
WHERE dst.datname = :'target' AND dst.oid = :'target_oid'::oid AND NOT dst.datallowconn
  AND pg_catalog.shobj_description(dst.oid, 'pg_database') = :'marker' || :'source_oid' || ':' || :'target_oid'
\gset
SELECT :'enable_statement'
\gexec
SELECT pg_catalog.json_build_object('sourceOID', src.oid::bigint, 'targetOID', dst.oid::bigint,
  'owner', pg_catalog.pg_get_userbyid(dst.datdba))
FROM pg_catalog.pg_database src JOIN pg_catalog.pg_database dst ON dst.datname = :'target'
WHERE src.datname = :'source' AND src.oid = :'source_oid'::oid AND dst.oid = :'target_oid'::oid
  AND src.datdba = :'owner_oid'::oid AND dst.datdba = src.datdba AND dst.datallowconn
  AND pg_catalog.shobj_description(dst.oid, 'pg_database') = :'marker' || :'source_oid' || ':' || :'target_oid';
`

const cloneGuardTemplate = `\set source '%s'
\set target '%s'
\set source_oid '%d'
\set target_oid '%d'
\set marker '%s'
\set verification '%s'
SELECT NOT pg_catalog.pg_is_in_recovery()
  AND pg_catalog.current_database() = :'target'
  AND EXISTS (
    SELECT 1 FROM pg_catalog.pg_database src JOIN pg_catalog.pg_database dst ON dst.datname = :'target'
    WHERE src.datname = :'source' AND src.oid = :'source_oid'::oid AND dst.oid = :'target_oid'::oid
      AND pg_catalog.shobj_description(dst.oid, 'pg_database') = :'marker'
  ) AS clone_verified \gset
\if :clone_verified
  \echo :verification
\else
  \quit
\endif
`
