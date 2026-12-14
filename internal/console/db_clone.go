package console

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const cloneCreateReceiver = terminalSQLUpload + `base64 -d < "$payload" > "$query" || exit 82
` + terminalPostgresAuth + `psql -X -w -q -A -t --pset=pager=off --set=ON_ERROR_STOP=on \
  --host="$socket" --username="$user" --dbname="$1" --file="$query" 2>/dev/null
`

const cloneSQLReceiver = terminalSQLUpload + `base64 -d < "$payload" > "$query" || exit 82
` + terminalPostgresAuth + `psql -X -w -q --csv --pset=pager=off --set=ON_ERROR_STOP=on --single-transaction \
  --host="$socket" --username="$user" --dbname="$1" \
  --command='SET standard_conforming_strings = on' --file="$query" 2>/dev/null
`

const cloneExecutionBlocked = "Logical clone and clone SQL execution are available only in local mock mode."

var cloneNoncePattern = regexp.MustCompile(`^cli-[a-f0-9]{24}$`)

type cloneReceipt struct {
	Namespace   string `json:"namespace"`
	Instance    string `json:"instance"`
	InstanceUID string `json:"instanceUID"`
	BackupUID   string `json:"backupUID"`
	Source      string `json:"source"`
	Target      string `json:"target"`
	SourceOID   uint32 `json:"sourceOID"`
	TargetOID   uint32 `json:"targetOID"`
	Nonce       string `json:"nonce"`
}

func (r cloneReceipt) markerPrefix() string {
	return strings.Join([]string{"sealos-console", "clone-v1", r.Namespace, r.InstanceUID, r.BackupUID, r.Nonce, r.Source, r.Target}, ":") + ":"
}

func (r cloneReceipt) marker() string {
	return r.markerPrefix() + strconv.FormatUint(uint64(r.SourceOID), 10) + ":" + strconv.FormatUint(uint64(r.TargetOID), 10)
}

func cloneDatabaseNames(source, target string) bool {
	return source != target && postgresCatalogName.MatchString(source) && postgresCatalogName.MatchString(target) &&
		source != "template0" && source != "template1" && target != "template0" && target != "template1" && target != "postgres"
}

func cloneUID(uid string) bool { return len(uid) <= 63 && dnsName(uid) }

func (s *Session) cloneInstance(name, uid string) (restoreDatabase, error) {
	if !cloneUID(uid) || !dnsName(s.Namespace) {
		return restoreDatabase{}, fail("INPUT", "Supply the exact PostgreSQL instance UID in the selected workspace.")
	}
	db, err := s.restoreDatabase(name)
	if err != nil {
		return db, err
	}
	if db.ID != uid {
		return db, fail("IDENTITY_MISMATCH", "PostgreSQL instance UID differs from the requested identity.")
	}
	if db.Engine != "postgresql" || db.Version == "" || db.Status.Value != "Running" {
		return db, fail("UNSUPPORTED", "Clone operations require a Running PostgreSQL instance with a known version.")
	}
	return db, nil
}

func (s *Session) latestCloneBackup(db restoreDatabase, uid string) (*dbBackupRow, error) {
	rows, err := s.dbBackupRows(db.backupDatabase)
	if err != nil {
		return nil, err
	}
	var latest *dbBackupRow
	var finished time.Time
	ambiguous := false
	for i := range rows {
		row := &rows[i]
		if row.phase() != "Completed" {
			continue
		}
		when, err := time.Parse(time.RFC3339Nano, row.Status.FinishedAt)
		if err != nil {
			return nil, fail("PROTOCOL", "A completed backup has no valid completion timestamp.")
		}
		if when.After(finished) {
			latest, finished, ambiguous = row, when, false
		} else if when.Equal(finished) {
			ambiguous = true
		}
	}
	if latest == nil || ambiguous || latest.Metadata.UID != uid {
		return nil, fail("BACKUP_MISMATCH", "Supply the UID of the instance's unique latest Completed backup.")
	}
	if err := latest.checkPostgresRestore(db); err != nil {
		return nil, err
	}
	return latest, nil
}

func (s *Session) cloneDatabase(instance, source, target string, flags options) (Object, error) {
	if flags.execute && !s.Profile.LocalTest {
		return nil, fail("UNSUPPORTED", cloneExecutionBlocked)
	}
	if !cloneDatabaseNames(source, target) || !cloneUID(flags.backupUID) || flags.timeout <= 0 || flags.execute && flags.dryRun {
		return nil, fail("INPUT", "Use distinct logical database names, --target-uid, --backup-uid and a positive --timeout.")
	}
	db, err := s.cloneInstance(instance, flags.backupTargetUID)
	if err != nil {
		return nil, err
	}
	backup, err := s.latestCloneBackup(db, flags.backupUID)
	if err != nil {
		return nil, err
	}
	ops := Operations{Session: s, Namespace: s.Namespace}
	pod, err := selectPostgresPod(ops, instance, flags.pod)
	if err != nil {
		return nil, err
	}
	if _, err := s.providerBase("terminal"); err != nil {
		return nil, err
	}
	plan := Object{"operation": "db.clone", "executed": false, "namespace": s.Namespace, "instance": instance,
		"instanceUID": db.ID, "source": source, "target": target, "backupUID": flags.backupUID,
		"executionScope": "local-mock", "backup": backup.Metadata.Name, "backupCompletedAt": backup.Status.FinishedAt, "pod": pod.name, "podUID": pod.uid,
		"checksOnExecute": []string{"writable-primary", "source-exists", "target-absent", "source-has-no-sessions-or-prepared-transactions"}}
	if !flags.execute {
		return plan, nil
	}

	nonce, err := devboxNonce()
	if err != nil {
		return nil, err
	}
	receipt := cloneReceipt{Namespace: s.Namespace, Instance: instance, InstanceUID: db.ID, BackupUID: flags.backupUID,
		Source: source, Target: target, Nonce: nonce}
	maintenanceDB := "postgres"
	if source == maintenanceDB {
		maintenanceDB = "template1"
	}
	recheck := func(current restoreDatabase) error {
		_, err := s.latestCloneBackup(current, flags.backupUID)
		return err
	}
	result, err := s.runCloneTerminal(db, pod, flags, maintenanceDB, cloneCreateReceiver, []byte(buildCloneScript(receipt)), recheck)
	if err != nil {
		return nil, err
	}
	if result.code != 0 {
		return nil, fail("CLONE_UNVERIFIED", "PostgreSQL did not confirm the clone. Inspect the target before retrying. No cleanup was attempted.")
	}
	output := string(bytes.TrimSpace(result.data))
	switch output {
	case "source-missing", "target-exists", "source-busy", "not-primary":
		return nil, fail("CLONE_PRECONDITION", "PostgreSQL refused the clone: %s.", output)
	}
	var actual struct {
		SourceOID uint32 `json:"sourceOID"`
		TargetOID uint32 `json:"targetOID"`
		Owner     string `json:"owner"`
	}
	if json.Unmarshal([]byte(output), &actual) != nil || actual.SourceOID == 0 || actual.TargetOID == 0 ||
		actual.SourceOID == actual.TargetOID || actual.Owner == "" {
		return nil, fail("CLONE_UNVERIFIED", "PostgreSQL did not return a verified clone identity. Inspect the target before retrying.")
	}
	receipt.SourceOID, receipt.TargetOID = actual.SourceOID, actual.TargetOID
	plan["executed"], plan["state"], plan["receipt"], plan["owner"] = true, "cloned", receipt, actual.Owner
	return plan, nil
}

func readCloneReceipt(path string) (cloneReceipt, error) {
	var envelope struct {
		Receipt cloneReceipt `json:"receipt"`
	}
	if path == "" || path == "-" {
		return envelope.Receipt, fail("INPUT", "Provide the JSON returned by db clone --execute with --receipt.")
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 {
		return envelope.Receipt, fail("INPUT", "Clone receipt must be a readable regular JSON file of at most 64 KiB.")
	}
	f, err := os.Open(path)
	if err != nil {
		return envelope.Receipt, fail("INPUT", "Could not open clone receipt.")
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, (64<<10)+1))
	if err != nil || len(raw) > 64<<10 || json.Unmarshal(raw, &envelope) != nil {
		return envelope.Receipt, fail("INPUT", "Clone receipt is not valid JSON.")
	}
	r := envelope.Receipt
	if !dnsName(r.Namespace) || validName(r.Instance) != nil || !cloneUID(r.InstanceUID) || !cloneUID(r.BackupUID) ||
		!cloneDatabaseNames(r.Source, r.Target) || r.SourceOID == 0 || r.TargetOID == 0 || r.SourceOID == r.TargetOID ||
		!cloneNoncePattern.MatchString(r.Nonce) {
		return r, fail("INPUT", "Clone receipt is missing a valid instance or database identity.")
	}
	return r, nil
}

func (s *Session) runCloneSQL(instance, target string, flags options) (any, error) {
	if flags.execute && !s.Profile.LocalTest {
		return nil, fail("UNSUPPORTED", cloneExecutionBlocked)
	}
	if flags.timeout <= 0 || flags.execute && flags.dryRun {
		return nil, fail("INPUT", "Use a positive --timeout and either preview or --execute.")
	}
	receipt, err := readCloneReceipt(flags.cloneReceipt)
	if err != nil {
		return nil, err
	}
	if receipt.Namespace != s.Namespace || receipt.Instance != instance || receipt.Target != target || target == receipt.Source {
		return nil, fail("IDENTITY_MISMATCH", "Clone receipt does not match this workspace, instance and cloned target.")
	}
	sql, err := readRestoreSQL(flags.file)
	if err != nil {
		return nil, err
	}
	if err := validateCloneSQL(sql); err != nil {
		return nil, err
	}
	db, err := s.cloneInstance(instance, receipt.InstanceUID)
	if err != nil {
		return nil, err
	}
	ops := Operations{Session: s, Namespace: s.Namespace}
	pod, err := selectPostgresPod(ops, instance, flags.pod)
	if err != nil {
		return nil, err
	}
	if _, err := s.providerBase("terminal"); err != nil {
		return nil, err
	}
	digest := sha256.Sum256(sql)
	plan := Object{"operation": "db.clone.sql", "executed": false, "namespace": s.Namespace, "instance": instance,
		"instanceUID": db.ID, "source": receipt.Source, "target": target, "sourceOID": receipt.SourceOID, "targetOID": receipt.TargetOID,
		"backupUID": receipt.BackupUID, "pod": pod.name, "podUID": pod.uid, "sha256": hex.EncodeToString(digest[:]), "fileBytes": len(sql),
		"transaction": "single", "outputFormat": "csv", "markerCheckedOnExecute": true, "executionScope": "local-mock"}
	if !flags.execute {
		return plan, nil
	}
	verification, err := devboxNonce()
	if err != nil {
		return nil, err
	}
	script := buildCloneSQLScript(receipt, verification, sql)
	result, err := s.runCloneTerminal(db, pod, flags, target, cloneSQLReceiver, []byte(script), nil)
	if err != nil {
		return nil, err
	}
	if result.code == 0 {
		marker := []byte(verification + "\n")
		if !bytes.HasPrefix(result.data, marker) {
			return nil, fail("IDENTITY_MISMATCH", "PostgreSQL did not confirm the clone receipt.")
		}
		result.data = result.data[len(marker):]
		plan["state"] = "completed"
	} else {
		plan["state"], plan["message"] = "failed", "The guarded migration failed. PostgreSQL diagnostics are withheld."
		result.data = nil
	}
	if s.Profile.LocalTest {
		plan["simulation"] = true
	}
	result.target, result.jsonOnly = plan, true
	return result, nil
}

func (s *Session) runCloneTerminal(db restoreDatabase, pod restoreSQLPod, flags options, database, receiver string, script []byte,
	recheck func(restoreDatabase) error) (*appExecResult, error) {
	if !s.Profile.LocalTest {
		return nil, fail("UNSUPPORTED", cloneExecutionBlocked)
	}
	upload := terminalUpload{encoded: base64.StdEncoding.EncodeToString(script)}
	digest := sha256.Sum256([]byte(upload.encoded))
	nonce, err := devboxNonce()
	if err != nil {
		return nil, err
	}
	line, err := terminalCommandInput(s.Namespace, pod.name, "postgresql", nonce,
		[]string{"sh", "-c", receiver, "sealos-sql", database, hex.EncodeToString(digest[:]), nonce, strconv.Itoa(upload.chunks())}, true)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(flags.timeout)*time.Second)
	defer cancel()
	endpoint, err := s.openAppTerminal(ctx)
	if err != nil {
		return nil, err
	}
	current, err := s.cloneInstance(db.Name, db.ID)
	if err != nil {
		return nil, err
	}
	if recheck != nil {
		if err := recheck(current); err != nil {
			return nil, err
		}
	}
	currentPod, err := selectPostgresPod(Operations{Session: s, Namespace: s.Namespace}, db.Name, flags.pod)
	if err != nil {
		return nil, err
	}
	if currentPod != pod {
		return nil, fail("IDENTITY_MISMATCH", "PostgreSQL Pod changed during Terminal setup.")
	}
	result, err := s.runTerminal(ctx, endpoint, nonce, line, &upload)
	if err != nil && upload.sentEnd {
		f := publicFailure(err)
		return nil, &Failure{Code: f.Code, Status: f.Status, Message: f.Message + " PostgreSQL outcome is unknown. No request was retried."}
	}
	return result, err
}

func buildCloneScript(r cloneReceipt) string {
	return fmt.Sprintf(cloneCreateTemplate, r.Source, r.Target, r.markerPrefix())
}

func buildCloneSQLScript(r cloneReceipt, verification string, sql []byte) string {
	return fmt.Sprintf(cloneGuardTemplate, r.Source, r.Target, r.SourceOID, r.TargetOID, r.marker(), verification) +
		"SELECT pg_catalog.convert_from(pg_catalog.decode('" + base64.StdEncoding.EncodeToString(sql) + "', 'base64'), 'UTF8')\n\\gexec\n"
}
