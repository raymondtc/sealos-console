package console

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

const restoreSQLLimit = 16 << 20

// The only SQL read by psql's script parser is built here. The payload becomes
// one PostgreSQL query via gexec, so it cannot invoke psql client commands.
const terminalSQLUpload = `set +x
set -eu
umask 077
dir=$(mktemp -d) || exit 80
trap 'rm -rf "$dir"' EXIT
trap 'exit 81' HUP INT TERM
payload="$dir/payload"
: > "$payload"
printf '\036%s-ack:0\037' "$3"
i=0
while [ "$i" -lt "$4" ]; do
  IFS= read -r line || exit 81
  i=$((i+1))
  case "$line" in "$i:"*) ;; *) exit 81;; esac
  printf '%s' "${line#*:}" >> "$payload" || exit 81
  printf '\036%s-ack:%s\037' "$3" "$i"
done
IFS= read -r end && [ "$end" = "$3-end" ] || exit 81
hash=$(sha256sum "$payload") || exit 82
[ "${hash%% *}" = "$2" ] || exit 82
query="$dir/query"
`

const restoreSQLReceiver = terminalSQLUpload + `{
  printf "%s" "SELECT pg_catalog.convert_from(pg_catalog.decode('"
  cat "$payload"
  printf "%s\n" "', 'base64'), 'UTF8')"
  printf '%s\n' '\gexec'
} > "$query"
` + terminalPostgresAuth + `psql -X -w -q --csv --pset=pager=off --set=ON_ERROR_STOP=on --single-transaction \
  --host="$socket" --username="$user" --dbname="$1" \
  --command='SET standard_conforming_strings = on' --file="$query" 2>/dev/null
`

const terminalPostgresAuth = `socket=/var/run/postgresql
case "${PGHOST-}" in /*,*) exit 83;; /*) socket=$PGHOST;; esac
export PGCLIENTENCODING=UTF8
unset PGHOSTADDR PGSERVICE PGSERVICEFILE PGOPTIONS
superuser=${PGUSER_SUPERUSER:-postgres}
user=${PGUSER:-$superuser}
if [ "$user" = "$superuser" ] && [ -z "${PGPASSWORD-}" ] && [ -n "${PGPASSWORD_SUPERUSER-}" ]; then
  export PGPASSWORD="$PGPASSWORD_SUPERUSER"
fi
`

func readRestoreSQL(path string) ([]byte, error) {
	if path == "" || path == "-" {
		return nil, fail("INPUT", "Provide a local SQL file with --file.")
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > restoreSQLLimit {
		return nil, fail("INPUT", "SQL input must be a readable regular file of at most 16 MiB.")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fail("INPUT", "Could not open the local SQL file.")
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, restoreSQLLimit+1))
	if err != nil || len(data) == 0 || len(data) > restoreSQLLimit {
		return nil, fail("INPUT", "SQL input must contain 1 byte to 16 MiB.")
	}
	if err := validateRestoreSQL(data); err != nil {
		return nil, err
	}
	return data, nil
}

type restoreSQLPod struct{ name, uid string }

func selectRestoreSQLPod(ops Operations, target string) (restoreSQLPod, error) {
	return selectPostgresPod(ops, target, "")
}

func selectPostgresPod(ops Operations, target, selected string) (restoreSQLPod, error) {
	pods, err := ops.pods("db", target)
	if err != nil {
		return restoreSQLPod{}, err
	}
	var pod Object
	if selected == "" && len(pods) == 1 {
		pod = obj(pods[0])
	} else if selected != "" {
		for _, candidate := range pods {
			if podName(candidate) == selected {
				if pod != nil {
					return restoreSQLPod{}, fail("PROTOCOL", "Console returned duplicate PostgreSQL Pods.")
				}
				pod = obj(candidate)
			}
		}
	}
	if pod == nil {
		return restoreSQLPod{}, fail("INPUT", "Select a unique PostgreSQL Pod from the instance inventory.")
	}
	name, uid := podName(pod), str(at(pod, "metadata", "uid"))
	if !dnsName(name) || !dnsName(uid) || !strings.HasPrefix(name, target+"-") || at(pod, "metadata", "name") != name ||
		at(pod, "metadata", "labels", "app.kubernetes.io/instance") != target || at(pod, "metadata", "deletionTimestamp") != nil {
		return restoreSQLPod{}, fail("IDENTITY_MISMATCH", "Console did not identify a live Pod belonging to the PostgreSQL instance.")
	}
	if _, err := selectAppExecContainer(pod, "postgresql"); err != nil {
		return restoreSQLPod{}, err
	}
	for _, container := range arr(pod["status"]) {
		if at(container, "name") == "postgresql" && at(container, "ready") == true {
			return restoreSQLPod{name, uid}, nil
		}
	}
	return restoreSQLPod{}, fail("INPUT", "The PostgreSQL container is not ready.")
}

func (s *Session) runRestoreSQL(expected temporaryDBIdentity, o options) (any, error) {
	if !postgresCatalogName.MatchString(o.sqlDatabase) || o.timeout == 0 || o.pod != "" || o.container != "" || o.wait != 0 {
		return nil, fail("INPUT", "Provide a plain PostgreSQL --database name and a positive --timeout. SQL selects the Pod and container.")
	}
	sql, err := readRestoreSQL(o.file)
	if err != nil {
		return nil, err
	}
	db, err := s.confirmTemporaryDB(expected)
	if err != nil {
		return nil, err
	}
	if db.Status.Value != "Running" || !dnsName(s.Namespace) {
		return nil, fail("INPUT", "SQL requires a Running temporary PostgreSQL instance in a valid workspace.")
	}
	ops := Operations{Session: s, Namespace: s.Namespace}
	pod, err := selectRestoreSQLPod(ops, db.Name)
	if err != nil {
		return nil, err
	}
	if _, err := s.providerBase("terminal"); err != nil {
		return nil, err
	}
	hash := sha256.Sum256(sql)
	plan := db.restoreSummary(s.Namespace)
	plan["operation"], plan["database"], plan["transport"] = "db.backup.sql", o.sqlDatabase, "sealos-terminal"
	plan["pod"], plan["podUID"], plan["container"] = pod.name, pod.uid, "postgresql"
	plan["executed"], plan["transaction"], plan["mayStartTerminal"] = false, "single", true
	plan["fileBytes"], plan["sha256"], plan["outputFormat"] = len(sql), hex.EncodeToString(hash[:]), "csv"
	if !o.execute {
		return plan, nil
	}

	upload := terminalUpload{encoded: base64.StdEncoding.EncodeToString(sql)}
	digest := sha256.Sum256([]byte(upload.encoded))
	nonce, err := devboxNonce()
	if err != nil {
		return nil, err
	}
	command := []string{"sh", "-c", restoreSQLReceiver, "sealos-sql", o.sqlDatabase,
		hex.EncodeToString(digest[:]), nonce, strconv.Itoa(upload.chunks())}
	line, err := terminalCommandInput(s.Namespace, pod.name, "postgresql", nonce, command, true)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(o.timeout)*time.Second)
	defer cancel()
	endpoint, err := s.openAppTerminal(ctx)
	if err != nil {
		return nil, err
	}

	// Terminal startup can take time. Check both identities again before
	// opening the command stream or sending any SQL.
	currentPod, err := selectRestoreSQLPod(ops, db.Name)
	if err != nil {
		return nil, err
	}
	current, err := s.confirmTemporaryDB(expected)
	if err != nil {
		return nil, err
	}
	if current.Status.Value != "Running" || currentPod != pod {
		return nil, fail("IDENTITY_MISMATCH", "PostgreSQL or its Pod changed while the Terminal was starting. No SQL was sent.")
	}
	result, err := s.runTerminal(ctx, endpoint, nonce, line, &upload)
	if err != nil {
		failure := publicFailure(err)
		detail := "The verified upload was not released for execution."
		if upload.sentEnd {
			detail = "The transaction outcome is unknown. Inspect the target before any manual retry."
		}
		return nil, &Failure{Code: failure.Code, Status: failure.Status, Message: failure.Message + " " + detail}
	}
	if result.code == 0 {
		plan["state"] = "completed"
	} else {
		result.data = nil
		plan["state"] = "failed"
		plan["message"] = "SQL failed. Remote diagnostics are withheld because they can reveal SQL or secrets."
		switch result.code {
		case 80, 81, 82, 83:
			plan["message"] = "SQL input could not be received or verified. The PostgreSQL client was not started."
		}
	}
	if s.Profile.LocalTest {
		plan["simulation"] = true
	}
	result.target, result.jsonOnly = plan, true
	return result, nil
}
