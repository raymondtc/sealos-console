# Controlled Deployment rollout

Use `app rollout` to inspect one Sealos-managed Deployment or preview a small JSON plan. All examples use synthetic names. Select the intended profile and namespace explicitly. Inspection and previews can start a managed Sealos Terminal session.

## Inspect before planning

```sh
sealos-console --profile demo --workspace ns-demo app rollout demo --json
```

Without a file, the command only reads workload state. Check the name, namespace, UID, resource version, replicas, container names, images and mounts. The manager label must match the Deployment name.

- `hpas` lists autoscalers targeting this Deployment by reference, even if named differently. A matching HPA, pause or risky scaling annotations block patches. The HPA check is a point-in-time observation.
- `podSelector` prefers `app.kubernetes.io/name=demo` and falls back to `app=demo`. Check `selectorVerified` before interpreting the list. A verified key must match both the Deployment selector and template. A terminating Pod still counts. The summary includes phase and available current and previous exit codes for regular and init containers.
- `podsGone` means a verified selector returned no Pods at inspection time. Check replicas separately. This command does not wait for shutdown.
- `database` appears only for a recognized literal PostgreSQL JDBC URL in a unique `SPRING_DATASOURCE_URL`. The CLI omits URL details, environment values, raw arguments and scripts. It shows a short allowlist of executable names and argument counts. Treat Terminal sessions as sensitive because the patch can contain the original JDBC authority and query string.

## Preview and approve

Save one JSON object as `plan.json`. Copy the current UID and resource version as strings from inspection. Include only desired changes. This example updates an existing Web container and appends one assets copier.

```json
{
  "uid": "example-web-uid",
  "resourceVersion": "120",
  "containers": [{"name": "web", "image": "registry.example/web:2"}],
  "assetsImage": "registry.example/web:2"
}
```

```sh
sealos-console --profile demo --workspace ns-demo app rollout demo --file plan.json --json
```

A file selects server-side dry-run by default. Explicit `--dry-run` is equivalent. Use `--file -` for standard input. Review `before`, `plan` and `paths`. A successful preview has `serverDryRun=true` and `executed=false`. Obtain approval for that target and plan before executing.

```sh
sealos-console --profile demo --workspace ns-demo app rollout demo --file plan.json --execute --json
```

Execution repeats inspection and server-side dry-run, checks the returned spec, labels and annotations, then sends the same patch once. Both patches test UID and resourceVersion first. An accepted write must return the expected Deployment with a new version. Check `executed` for the write result. The `before` section always describes the initial observation. Inspect again and use `app wait` for readiness after starting replicas.

## Allowed changes

| Field | Constraint |
| --- | --- |
| `replicas` | Integer 0, 1 or 2. Stopping requires a verified Pod selector. |
| `containers`, `initContainers` | Nonempty arrays of unique existing names and replacement images within the specified group. Only the indexed image field changes. Use explicit tags or SHA-256 digests. |
| `assetsImage` | Supply the intended new Web image explicitly. The CLI appends one fixed `copy-compatible-web-assets` init container or creates the init array if absent. The volume `compatible-web-assets` must already exist as an emptyDir. |
| `database` | Object with `container` and `name`. Replaces only the database path component of the existing literal JDBC URL, preserving the authority, placeholders and query verbatim. References and ambiguous values are rejected. |

The copier runs `cp -R /usr/share/nginx/html/assets/. /compatible-web-assets/` with only the emptyDir mounted at the destination. Verify that the selected image includes this source and executable, and that the existing Web mount expects the contents at the volume root. The CLI cannot check image contents or infer which image is the intended release.

To switch databases, first preview and separately approve a stop plan with `"replicas": 0`. Inspect again until replicas are zero and `podsGone` is true. Use the **fresh** UID and version for the next plan. A database preview is possible while running, but execution requires both shutdown checks. A restart can be included in the switch plan.

```json
{
  "uid": "example-server-uid",
  "resourceVersion": "127",
  "database": {"container": "server", "name": "catalog_copy"},
  "containers": [{"name": "server", "image": "registry.example/server:2"}],
  "replicas": 2
}
```

This command does not create or validate databases, change Service routing or annotations, add or remove environment variables, remove init containers, or modify PVCs. It bypasses the Launchpad update handler. There is no arbitrary patch, YAML, shell or raw API input.

## Failure handling and local verification

On conflict, inspect again and review a new plan. A rejected or divergent dry-run stops before writing. Admission defaults or mutations that change the expected spec can also block execution. If the Terminal disconnects during a write or the response cannot be verified, treat the outcome as unknown. Inspect before taking further action. There is no automatic write retry or rollback. The default timeout is 120 seconds across all stages. Encoded Terminal input is capped at 3,800 bytes.

```sh
go test -race ./internal/console -run '^TestAppRollout' -count=1
```

The tests use an in-process HTTP and WebSocket mock with synthetic credentials. They decode and check Terminal frames without running their contents. They cannot establish live Terminal permissions, server admission behavior, image layout, or production readiness.

## Temporarily hold Service traffic

Use this only in an authorized maintenance window. A hold interrupts new traffic through one managed ClusterIP Service. Existing connections, background writers and alternate routes can remain active. Check these independently before migrating a database.

1. Inspect with `sealos-console --profile demo --workspace ns-demo app traffic demo`. Only a Service with its matching manager label and the sole selector `app.kubernetes.io/name=demo` is supported. Check the workspace, name and current state.
2. Save the current UID and resource version in a fresh JSON plan, for example `{"uid":"example-service-uid","resourceVersion":"120","held":true}`. Run `sealos-console --profile demo --workspace ns-demo app traffic demo --file hold.json` for a server-side dry-run. Check the selected app and the expected change.
3. Add `--execute` only for an approved hold. This adds the selector `sealos-console.io/hold=<service UID>`. Reserve that key and never set it on Pods. Verify the hold and draining before stopping the workload. A Service selector change alone cannot establish that writes stopped.
4. After verifying recovery and workload readiness, inspect again and use the **fresh** UID and resource version with `"held":false`. Preview, then execute the approved resume and verify reachability. Only the exact hold created by this command can be removed. On an unknown write outcome inspect again before taking action.

## Mount one immutable Secret file

Inspect the managed Deployment with `app rollout` first. Choose a fresh Secret name in the namespace. Save this non-sensitive plan as `plan.json`, replacing the example identity and targets. Both image arrays are optional.

```json
{
  "uid": "deployment-uid",
  "resourceVersion": "120",
  "container": "web",
  "secretName": "web-key-v1",
  "key": "key.json",
  "mountPath": "/run/credentials/key.json",
  "env": "KEY_FILE",
  "containers": [{"name": "web", "image": "registry.example/web:2"}],
  "initContainers": [{"name": "setup", "image": "registry.example/setup:2"}]
}
```

```sh
sealos-console --profile demo --workspace ns-demo app secret-file demo \
  --file plan.json --secret-file /private/path/key.json --json
```

Run this command from macOS or Linux. Supply a nonempty regular file with exact mode 0600, up to 1 MiB. Symlinks are rejected. The CLI preserves all bytes, including trailing newlines. Keep the file unchanged between preview and execution. Only the plan accepts `--file -`.

- The Secret name doubles as the volume name. Use a lowercase DNS label starting with a letter. The selected regular container gets one read-only subPath file (0444) and a new literal environment variable containing the absolute path. Existing env names, overlapping mounts, volume names and existing references to this Secret in the Pod spec block the plan. Other containers receive no new mounts or environment variables. Image edits use the same Deployment patch.
- Even preview opens managed Terminals and transmits the file. Use a trusted Terminal without input recording. The fixed shell receiver disables echo before acknowledging chunks, verifies the upload and pipes the manifest to create on stdin. The CLI uses no apply, last-applied annotation or temporary copy. Terminal and cluster audit policies are outside CLI control.
- The default preview uses server dry-run for new Secret creation and the Deployment patch. Review the plan, paths and `secretExisted`. Add `--execute` for an authorized change. Execution repeats preview, creates or verifies the Secret, then patches the Deployment with UID and resourceVersion tests. A successful result verifies returned configuration. Check readiness separately.
- Writes are separate. A conflict or disconnect can leave the immutable Secret behind. Inspect the Deployment before retrying. An existing Secret is only reused when its plan label (derived from the non-sensitive plan excluding resourceVersion), identity, immutable Opaque type, sole key and bytes match, without annotations, owner references or deletion in progress. Refresh resourceVersion after inspection if necessary. A completed mount is never appended twice. There is no automatic retry, replacement, deletion or rollback.
