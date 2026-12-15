# Operation reference

All commands emit JSON. Common flags can appear before or after commands. Resource management uses console APIs; object transfers use the browser-compatible S3 endpoint; there is no API-selection flag.

## Application creation

Example JSON:

```json
{
  "name": "demo-app",
  "image": "nginx:1.27.5",
  "cpu": 0.5,
  "memoryMi": 512,
  "replicas": 1,
  "ports": [{"number": 80, "public": false}],
  "env": [{"name": "MODE", "value": "demo"}]
}
```

Optional fields: `command` and `args` as string arrays; `storage` as objects with `name`, absolute `path`, integer `sizeGi`; `imagePullSecret` names an existing pull secret. Image tags/digests must be explicit. Names start with a lowercase letter and are DNS labels of at most 63 characters.

Console creation supports private TCP ports, persistent storage and Kubernetes fieldRef/configMapKeyRef/secretKeyRef environment references. It generates platform-managed Deployment/StatefulSet, Service and optional Ingress resources and submits them through `/api/applyApp`; it is not an arbitrary YAML channel.

Set `ports[].public=true` to create a public HTTP endpoint with a random subdomain. `app domains` lists advertised domains; optional `ports[].domain` must select one of them. The CLI reads the platform HTTPS setting and certificate mapping, then creates the Ingress through the same `/api/applyApp` submission. Preview and execution generate different prefixes; use `publicEndpoints[].url` from execution.

After creation the CLI checks network read-back through `/api/getAppByAppName`; `publicRoutingVerified` does not verify DNS, certificate validity or external reachability. A failed submission can leave partial resources. Inspect first; do not repeat creation automatically. Other app network edits, custom domains/prefixes, public TCP/UDP forwarding, inline registry credentials, GPU settings, custom ingress rules and configuration-file mounts are not implemented.

## Public route changes

```sh
sealos-console --workspace NAMESPACE app route list APP --host app.example.com
sealos-console --workspace NAMESPACE app route set APP --host app.example.com --path /downloads --service downloads --port 8080
sealos-console --workspace NAMESPACE app route set APP --host app.example.com --path /downloads --service downloads --port 8080 --resource-version VERSION --execute
```

Use the exact host on an existing managed public Ingress. `list` shows paths, backend names and ports, the Ingress version, and whether TLS and source restrictions are present. `set` adds or updates one canonical literal Prefix path. The backend must appear with its TCP port in App Launchpad's workspace service inventory.

Previews read the Console APIs. Identical settings return `unchanged`. Execution rechecks the version then submits one Ingress merge patch through `/api/updateApp`. It carries every existing rule and the selected Ingress resourceVersion. The CLI verifies the expected full spec and retained Ingress metadata and returns the new version. A failed read-back needs inspection before retrying.

The provider reconciles app-owned PVCs before its update. Annotated StatefulSet claim templates are carried unchanged using the same preservation mechanism as app updates. Explicit PVC references, inline claims, or missing or ambiguous StatefulSet storage metadata prevent a changed route from being submitted. App Launchpad can also refresh its app URL record from the existing host.

## Database creation

```json
{
  "name": "demo-db",
  "type": "postgresql",
  "version": "postgresql-14.8.0",
  "cpu": 1,
  "memoryMi": 1024,
  "storageGi": 10,
  "replicas": 1,
  "terminationPolicy": "Delete",
  "backupEnabled": false
}
```

Use the exact version returned by `db engines`, not an assumed version from this example. `terminationPolicy` is mandatory; `WipeOut` has different future deletion semantics from `Delete`. Database deletion is limited to [temporary restores](#temporary-restore-cleanup). Backup defaults off; when enabled it requests daily 02:00 backups retained for seven days.

Console uses `/api/createDB` with `isEdit=false`, millicores and MiB. Engine versions come from the console endpoint `/api/platform/getVersion`; some server builds can return a fallback catalog on backend failure.

## Database backups

```sh
sealos-console --workspace NAMESPACE db backup list DB
sealos-console --workspace NAMESPACE db backup get DB BACKUP
sealos-console --workspace NAMESPACE db backup create DB BACKUP --notes "before update"
sealos-console --workspace NAMESPACE db backup create DB BACKUP --execute --wait 300
sealos-console --workspace NAMESPACE db backup wait DB BACKUP --timeout 300
sealos-console --workspace NAMESPACE db backup restore DB BACKUP TARGET
sealos-console --workspace NAMESPACE db backup restore DB BACKUP TARGET --execute --wait 300
sealos-console --workspace NAMESPACE db backup inspect TARGET
sealos-console --workspace NAMESPACE db backup inspect TARGET DATABASE
```

Choose an exact database and a unique DNS-style backup name. All commands use the database provider and the selected workspace. `list` shows the newest backups first. Both `get` and `wait` look up the exact backup in the same database-scoped list. Results include the phase, method, policy, type, timestamps, size and retention information when the provider supplies it.

Manual creation checks the Console backup flag and picks the method and policy for the existing database engine. The provider maps PostgreSQL to `pg-basebackup`, MongoDB to `dump`, ApeCloud MySQL to `xtrabackup`, and Redis to `datafile`. Optional `--notes` takes up to 30 UTF-8 bytes. Use it for a non-sensitive remark. Expiration and retention are reported from the backup record when available.

The preview reads the database, backup flag and scoped backup list. `--execute` submits one request via `POST /api/backup/create`. A successful submission reports `submitted`. With `--wait`, the CLI polls until `Completed` or returns an error for `Failed` or timeout. The CLI reads backup metadata from `GET /api/backup/getBackupList?dbName=DB` and ignores provider annotations and failure details. Inspect the named backup before any retry after a failed or uncertain submission.

### PostgreSQL restore

Restore requires a completed, unexpired `pg-basebackup` from the source database's policy. Choose an unused target name of up to 50 characters in the same workspace. The CLI uses the Console restore form with `POST /api/createDB`, `isEdit=false` and `backupInfo`. The target uses the source's version and resource sizes within the CLI's create limits. It has one replica, scheduled backups disabled and the `Delete` termination policy. The CLI adds source and backup UID labels for read-back. If a backup supplies a connection password, it stays in memory and is sent only to the same Console provider as part of the restore request. [Console restore form](https://github.com/labring/sealos/blob/v5.1.2-rc6/frontend/providers/dbprovider/src/pages/db/detail/components/RestoreModal.tsx)

`--execute` submits one create request. `--wait` checks the new target's identity, restore labels, version and `Running` status. After an uncertain response, use `db backup inspect TARGET` before retrying. Console creation can leave partially created resources. Cleanup requires a visible temporary target with matching restore labels.

`inspect` reads status for a CLI-created target. A running target also returns its logical database names. Supplying a database name adds its `public` table names. The optional name accepts up to 63 ASCII letters, digits, underscores or hyphens and must appear in the target catalog. The provider executes fixed read-only catalog queries. Catalog visibility and `Running` status leave row contents, completeness, and application compatibility unverified. [Console database catalog](https://github.com/labring/sealos/blob/v5.1.2-rc6/frontend/providers/dbprovider/src/pages/api/db/getDatabases.ts) · [Console table catalog](https://github.com/labring/sealos/blob/v5.1.2-rc6/frontend/providers/dbprovider/src/pages/api/db/getTables.ts)

Verify restore and inspection support for your installed platform before relying on these commands. A mock PostgreSQL cluster named `demo-db` includes the synthetic `catalog` catalog. The simulator copies the catalog recorded at backup time. Deployment compatibility, backup credentials and actual data recovery require live acceptance testing. The existing Console login flow supplies its workspace credential in memory.

### Run SQL on a temporary PostgreSQL restore

```sh
sealos-console --workspace NAMESPACE db backup sql TARGET \
  --target-uid TARGET_UID --source DB --backup-uid BACKUP_UID \
  --database DATABASE --file migration.sql
sealos-console --workspace NAMESPACE db backup sql TARGET \
  --target-uid TARGET_UID --source DB --backup-uid BACKUP_UID \
  --database DATABASE --file migration.sql --execute --timeout 300
```

Supply the `uid`, `source` and `backupUID` from `db backup inspect TARGET`. The command checks that the UID and restore labels match a running `--temporary` target with exactly one Pod and a ready `postgresql` container. Execution rechecks the database and Pod UIDs after Terminal startup and before sending SQL. The managed Terminal addresses the Pod by name, so a change after that final check is still possible.

The file must be UTF-8, at most 16 MiB, and contain SQL statements that can run in a single transaction. Leave out explicit transaction control, psql backslash commands and inline `COPY FROM STDIN` data. Dollar-quoted SQL function bodies can contain semicolons. Preview reports the target, Pod, byte count and SHA-256 without starting the Terminal. Execution sends acknowledged Base64 chunks through the Terminal PTY and verifies the complete upload before launching the container's `psql`. The PostgreSQL 14 client runs with `ON_ERROR_STOP` and `--single-transaction`. [PostgreSQL 14 psql options](https://www.postgresql.org/docs/14/app-psql.html)

The Spilo path uses a Unix socket, defaulting to `/var/run/postgresql`, and can use a socket-directory `PGHOST` from the container. It uses existing libpq authentication, with the in-container Spilo superuser variables as a fallback. Results are JSON with an exit code and CSV output on success. SQL text, connection credentials and raw psql errors are omitted. Output is capped at 8 MiB. A disconnect after the verified upload is released leaves the outcome unknown and triggers no replay.

Automated WebSocket and controlling-PTY tests use local fixtures with a stub psql.

### Temporary restore cleanup

Use `--temporary` in place of a target name. The CLI generates a fresh `sh-dr-` name with 16 random lowercase hexadecimal characters and adds the `sealos-console.io/restore-temporary` label alongside the source and backup UID labels. Each invocation generates its own name, including previews. Use the target returned by execution.

```sh
sealos-console --workspace NAMESPACE db backup restore DB BACKUP --temporary --execute --wait 300
sealos-console --workspace NAMESPACE db backup inspect TARGET
sealos-console --workspace NAMESPACE db backup cleanup TARGET \
  --target-uid TARGET_UID --source DB --backup-uid BACKUP_UID
sealos-console --workspace NAMESPACE db backup cleanup TARGET \
  --target-uid TARGET_UID --source DB --backup-uid BACKUP_UID --execute --wait 120
```

Use `uid`, `source` and `backupUID` from the inspected target. Cleanup accepts temporary names with 12 to 44 lowercase hexadecimal characters after `sh-dr-`. Both preview and execution read the current instance and match the requested UID, the source and backup UID labels, and the temporary restore label. The source database, ordinary databases, and any replacement already visible under the same name with a different UID are rejected.

The Console's `DELETE /api/delDBByName` acts by workspace and name and can remove related resources before deleting the instance. The provider has no UID precondition, so a same-name replacement between the CLI's final read and the server's delete can still be affected. Cleanup shows this risk in preview and prints it before execution. [Console deletion handler](https://github.com/labring/sealos/blob/v5.1.2-rc6/frontend/providers/dbprovider/src/pages/api/delDBByName.ts)

A successful response triggers an inventory check. `--wait` polls read-only until the target name disappears, reports a different UID if one appears, or times out. Without `--wait`, the response states whether the original UID is still visible. A failed or timed-out delete triggers one read-back and returns an error with the observed state. The CLI sends the delete only once. Inventory disappearance confirms what the Console lists. Cleanup has been tested only with the local simulator.

### Logical PostgreSQL clone rehearsals

Clone execution and clone SQL execution require a loopback `--local-test` profile. Both commands preview by default. The Terminal and PostgreSQL protocol used by these commands are exercised by the local Go test fixture. The standalone mock server does not run PostgreSQL or supply this Terminal fixture.

```sh
sealos-console --profile mock --workspace ns-demo db clone INSTANCE SOURCE TARGET \
  --target-uid INSTANCE_UID --backup-uid BACKUP_UID
sealos-console --profile mock --workspace ns-demo db clone INSTANCE SOURCE TARGET \
  --target-uid INSTANCE_UID --backup-uid BACKUP_UID --execute > clone.json
sealos-console --profile mock --workspace ns-demo db clone sql INSTANCE TARGET \
  --receipt clone.json --file migration.sql --execute
```

Clone rehearsals support an ordinary or temporarily restored PostgreSQL instance. Pass the instance UID and the UID of that instance's unique latest completed physical backup, measured by completion timestamp. A temporary instance requires its own backup. The backup acts as a prerequisite. The clone copies the selected logical source database's current contents with `CREATE DATABASE ... TEMPLATE`. Execution checks for a writable primary, an unused target, and a source with no sessions or prepared transactions. Provide `--pod` when the instance has more than one Pod. The CLI never disconnects sessions or drops a database. PostgreSQL also checks for concurrent source connections when it starts the copy. [PostgreSQL 14 CREATE DATABASE](https://www.postgresql.org/docs/14/sql-createdatabase.html)

The target keeps the source owner. PostgreSQL's template copy leaves database-level grants and configuration independent. Creation happens outside a transaction and initially disables the target's connections. The CLI adds a marker, enables connections and checks the source and target OIDs before returning the receipt. An interruption can leave a target present or connections disabled, with no verified receipt. The CLI sends no automatic retry or cleanup request. Confirm the database state before trying again.

`db clone sql` checks the workspace and instance UID, logical database names, OIDs and marker before running the UTF-8 SQL file in one transaction. A receipt for the original database or a same-name replacement is rejected. SQL text reaches PostgreSQL only after the marker check. The input checks reject direct cluster-level DDL and session termination calls. These checks do not sandbox stored functions or dynamic SQL. Use trusted migration scripts in the mock rehearsal. `db backup sql` continues to require a CLI-marked temporary restore.

## Deployment inspection and scale rehearsal

```sh
sealos-console --profile mock --workspace ns-demo app inspect APP
sealos-console --profile mock --workspace ns-demo app scale APP --replicas 0
sealos-console --profile mock --workspace ns-demo app scale APP --replicas 0 \
  --resource-version VERSION --execute --wait
```

`app inspect` reads Deployment identity, image and mount metadata for regular containers and init containers, environment reference names and keys, and same-name HPA status and replica bounds. It omits literal environment values and Secret or ConfigMap contents. The Console endpoint can see a same-name autoscaler and Deployment metadata hints. Its response does not establish the absence of differently named HPAs. [Console app detail](https://github.com/labring/sealos/blob/v5.1.2-rc6/frontend/providers/applaunchpad/src/pages/api/v1alpha/getAppByAppName.ts)

Scale accepts 0, 1 or 2 replicas and defaults to preview. Mock execution requires the inspected `resourceVersion` and changes only the Deployment replica count. It rejects a visible HPA and autoscaling or pause hints. At zero it requires the controller to observe the change and the Console Pod list to be empty. A terminating Pod still counts. The client reads the Deployment again before reporting it stopped. Bare `--wait` uses 120 seconds.

Production scale execution is disabled. The reviewed App Launchpad `updateApp` handler can reconcile and delete app-labeled PVCs before applying even a replica-only patch. The reviewed Console update and apply handlers expose no first-class server dry-run option. A preview therefore verifies only the client plan and read-back inputs. [Console update handler](https://github.com/labring/sealos/blob/v5.1.2-rc6/frontend/providers/applaunchpad/src/pages/api/updateApp.ts) · [Console apply handler](https://github.com/labring/sealos/blob/v5.1.2-rc6/frontend/providers/applaunchpad/src/pages/api/applyApp.ts)

## Image updates

```sh
sealos-console --workspace NAMESPACE app upgrade APP \
  --container CONTAINER --image registry.example.com/app:v2 --execute --wait 120
```

Console reads the raw workload and sends one image-only patch to `/api/updateApp`, preserving every container and nested field. It includes resourceVersion and verifies the spec after writing. Unknown server builds, especially StatefulSet fallback behavior, still need acceptance testing.

Persistent apps require CLI v0.5.1 or later. The provider reconciles PVCs using the separate `stateFulSetYaml` field before patching workloads; omitting it can delete app-owned PVCs. The CLI now supplies the existing annotated StatefulSet claim templates unchanged. Upgrades with explicit PVC references, missing templates, or missing/duplicate path and size annotations are refused before writing because storage preservation cannot be established. Versions through v0.5.0 must not be used to upgrade persistent apps.

Same-image upgrades are no-ops. Cross-registry changes with existing pull secrets are refused. Failed writes are never retried automatically. `WRITE_UNVERIFIED` means a write may have succeeded but read-back did not establish the expected state; inspect before doing anything else.

## Coordinated app updates

```sh
sealos-console --workspace NAMESPACE app update APP --file update.json
sealos-console --workspace NAMESPACE app update APP --file update.json --execute --wait 180
```

```json
{
  "containers": [
    {"name": "api", "image": "registry.example.com/demo:v2", "env": [{"name": "MODE", "value": "active"}]}
  ],
  "initContainers": [
    {"name": "migrate", "image": "registry.example.com/demo:v2", "env": [{"name": "MODE", "value": "active"}]}
  ],
  "originImageName": "registry.example.com/demo:v2"
}
```

Select existing container names within their exact arrays. Each entry supplies an explicit image tag or SHA-256 digest, one or more literal env edits, or both. Existing literal env entries retain their positions and new entries are appended. Duplicate targets and attempts to replace a `valueFrom` entry are refused. `originImageName` is optional and sets the existing top-level Deployment annotation. Each operation previews by default and accepts stdin via `--file -`. Output shows image changes and changed env names.

Execution sends one version-guarded workload patch through `/api/updateApp`. Complete container arrays preserve the other fields, including `envFrom`, referenced env entries, probes and mounts. There are no Service or Ingress patch items. StatefulSet claim templates follow the same preservation rules as image upgrades above. The CLI checks the entire workload spec and `originImageName` after the write. With `--wait` it also checks that the intended Pod template reaches rollout readiness.

## Version and test boundaries

The reference API family is visible in <https://github.com/labring/sealos/tree/v5.1.2-rc6>. Desktop and providers may use different builds. Do not identify the whole deployment from available database engine versions or Next.js build IDs.

The local simulator has no Kubernetes or Sealos controllers. Its synthetic ready states test the client workflow only. Real quota, image pulling, storage, ingress, RBAC and database readiness are not validated by it.

## Controlled maintenance

Use an explicit profile and workspace. Both commands open a managed Terminal. Without a file they inspect only. A file requests a server dry-run. Check the UID and resource version, then add `--execute` only for an authorized plan. Reinspect an uncertain result before any more writes.

- `app traffic NAME --file service.json` accepts the exact Service UID and resourceVersion strings and a boolean `held`. Setting it to true interrupts new traffic through the managed ClusterIP Service. Never label Pods with `sealos-console.io/hold`. Inspect active connections and background jobs separately. Resume using fresh metadata and `held` set to false after readiness checks.
- `app rollout NAME --file rollout.json` accepts the exact Deployment UID and resourceVersion strings, with optional replicas (0 to 2), named containers or initContainers image edits, a database object (container and name) and an assetsImage for a fixed nginx copy step. Inspect first. A database switch requires zero desired replicas and a verified empty Pod list. Check backups, write quiescence, schema compatibility and rollback before switching. Verify readiness and application behavior after each rollout.

## Secret files

On macOS or Linux, inspect the managed Deployment with `app rollout NAME`. Choose an unused Secret name across the workspace. Use a non-sensitive JSON plan such as:

```json
{"uid":"replace-me","resourceVersion":"120","container":"web","secretName":"web-key-v1","key":"key","mountPath":"/run/credentials/key","env":"KEY_FILE"}
```

- Confirm the target workspace, workload, trusted container image and authorization to transmit the file. Preview with `sealos-console --profile PROFILE --workspace WORKSPACE app secret-file NAME --file plan.json --secret-file PATH`. Use a regular 0600 file (1 byte to 1 MiB) and a trusted Terminal without input recording. Keep secret contents out of the plan, arguments and logs.
- Check the proposed paths and `secretExisted`. Only the selected regular container gets the read-only file and path variable. Optional `containers` and `initContainers` image edits share the Deployment patch.
- Keep the inputs unchanged and add `--execute` only after approval. Secret creation and the guarded Deployment patch are separate writes. Inspect after any failure. A matching immutable Secret may remain after a failed patch. Never retry blindly. Verify readiness with `app wait NAME`.
