package console

import (
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"regexp"
	"slices"
	"time"
)

const (
	dbRestorePath      = "/api/createDB"
	restoreSourceLabel = "sealos-console.io/restore-source"
	restoreBackupLabel = "sealos-console.io/restore-backup-uid"
	restoreTempLabel   = "sealos-console.io/restore-temporary"
)

var postgresCatalogName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]{0,62}$`)

type restoreDatabase struct {
	backupDatabase
	ID        string  `json:"id"`
	CPUMilli  float64 `json:"cpu"`
	MemoryMi  float64 `json:"memory"`
	StorageGi float64 `json:"storage"`
	Status    struct {
		Value string `json:"value"`
	} `json:"status"`
	Labels struct {
		Source    string `json:"sealos-console.io/restore-source"`
		BackupUID string `json:"sealos-console.io/restore-backup-uid"`
		Temporary string `json:"sealos-console.io/restore-temporary"`
	} `json:"labels"`
}

func (s *Session) restoreDatabase(name string) (restoreDatabase, error) {
	var db restoreDatabase
	if err := validName(name); err != nil {
		return db, err
	}
	if err := s.readDBBackupAPI("/api/getDBByName?name="+url.QueryEscape(name), &db); err != nil {
		return db, err
	}
	if db.Name != name || db.ID == "" || db.Engine == "" {
		return db, fail("PROTOCOL", "Console detail did not identify the requested database.")
	}
	return db, nil
}

func (s *Session) confirmTemporaryDB(expected temporaryDBIdentity) (restoreDatabase, error) {
	if !temporaryRestoreName.MatchString(expected.target) || validName(expected.source) != nil || expected.target == expected.source ||
		!dnsName(expected.uid) || len(expected.uid) > 63 || !dnsName(expected.backupUID) || len(expected.backupUID) > 63 {
		return restoreDatabase{}, fail("INPUT", "Use a temporary sh-dr- target, a distinct --source, and both --target-uid and --backup-uid.")
	}
	db, err := s.restoreDatabase(expected.target)
	if err != nil {
		return db, err
	}
	if db.ID != expected.uid {
		return db, fail("IDENTITY_MISMATCH", "Current target UID differs from the supplied UID.")
	}
	if db.Engine != "postgresql" || db.Labels.Temporary != "true" {
		return db, fail("INPUT", "Target must be a PostgreSQL instance created with db backup restore --temporary.")
	}
	if db.Labels.Source != expected.source || db.Labels.BackupUID != expected.backupUID {
		return db, fail("IDENTITY_MISMATCH", "Current source label or backup UID differs from the supplied identity.")
	}
	return db, nil
}

func (s *Session) restoreDBBackup(source, backup, target string, execute bool, wait time.Duration) (Object, error) {
	temporary := target == ""
	if temporary {
		var suffix [8]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			return nil, fail("CLIENT_ERROR", "Could not generate a random temporary restore name.")
		}
		target = "sh-dr-" + hex.EncodeToString(suffix[:])
	}
	if validName(target) != nil || len(target) > 50 || source == target {
		return nil, fail("INPUT", "Choose a new target name of at most 50 characters, distinct from the source.")
	}
	db, err := s.restoreDatabase(source)
	if err != nil {
		return nil, err
	}
	if db.Engine != "postgresql" || db.Version == "" {
		return nil, fail("UNSUPPORTED", "Restore requires a PostgreSQL source with a known version.")
	}
	row, err := s.findDBBackup(db.backupDatabase, backup)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, fail("NOT_FOUND", "Backup was not found for the selected database.")
	}
	if err := row.checkPostgresRestore(db); err != nil {
		return nil, err
	}
	ops := Operations{Session: s, Namespace: s.Namespace}
	if _, err := ops.DB(target); err == nil {
		return nil, fail("ALREADY_EXISTS", "Restore requires a new database name. Inspect the existing target.")
	} else if publicFailure(err).Code != "NOT_FOUND" {
		return nil, err
	}
	config := Object{
		"name": target, "type": db.Engine, "version": db.Version, "replicas": 1,
		"cpu": db.CPUMilli / 1000, "memoryMi": db.MemoryMi, "storageGi": db.StorageGi,
		"terminationPolicy": "Delete", "backupEnabled": false,
	}
	body, err := DBCreate(config)
	if err != nil {
		return nil, err
	}
	plan := Object{
		"operation": "db.backup.restore", "path": dbRestorePath, "method": "POST", "executed": false,
		"namespace": s.Namespace, "source": source, "backup": backup, "backupUID": row.Metadata.UID,
		"target": target, "temporary": temporary, "configuration": config,
	}
	if !execute {
		return plan, nil
	}

	// Mirror the Console restore form. Use only the required backup fields, plus
	// the connection password when the Console supplied one. Leave it out of the plan.
	labels := Object{restoreSourceLabel: source, restoreBackupLabel: row.Metadata.UID}
	if temporary {
		labels[restoreTempLabel] = "true"
	}
	obj(body["dbForm"])["labels"] = labels
	info := Object{"name": backup, "namespace": s.Namespace}
	if password := row.Metadata.Annotations.ConnectionPassword; password != "" {
		info["connectionPassword"] = password
	}
	body["backupInfo"] = info
	if _, err := s.Provider("dbprovider", "POST", dbRestorePath, body, true); err != nil {
		return nil, err
	}
	plan["executed"], plan["state"] = true, "submitted"
	if wait > 0 {
		result, err := s.waitDBRestore(ops, db, row.Metadata.UID, target, temporary, wait)
		if err != nil {
			return nil, err
		}
		plan["state"], plan["database"] = "running", result
	}
	return plan, nil
}

func (row dbBackupRow) checkPostgresRestore(db restoreDatabase) error {
	rule := dbBackupEngine["postgresql"]
	if row.phase() != "Completed" {
		return fail("BACKUP_NOT_READY", "Restore requires a Completed backup.")
	}
	if row.Spec.Method != rule.method || row.Spec.Policy != db.Name+"-"+rule.policy+"-backup-policy" {
		return fail("UNSUPPORTED", "Restore requires a PostgreSQL physical backup from the source policy.")
	}
	if uid := row.Metadata.UID; !dnsName(uid) || len(uid) > 63 {
		return fail("PROTOCOL", "Backup has no valid identity for restore read-back.")
	}
	if version := row.Metadata.Labels.Version; version != "" && version != db.Version {
		return fail("UNSUPPORTED", "Backup and source PostgreSQL versions differ.")
	}
	if expiration := row.Status.ExpiresAt; expiration != "" {
		expires, err := time.Parse(time.RFC3339, expiration)
		if err != nil || !time.Now().Before(expires) {
			return fail("BACKUP_NOT_READY", "Backup is expired or has an invalid expiration timestamp.")
		}
	}
	return nil
}

func (db restoreDatabase) restoreSummary(namespace string) Object {
	return Object{
		"namespace": namespace, "target": db.Name, "uid": db.ID, "status": db.Status.Value,
		"dbType": db.Engine, "dbVersion": db.Version, "source": db.Labels.Source, "backupUID": db.Labels.BackupUID,
		"temporary": db.Labels.Temporary == "true",
	}
}

func (s *Session) waitDBRestore(ops Operations, source restoreDatabase, backupUID, target string, temporary bool, wait time.Duration) (Object, error) {
	end := time.Now().Add(wait)
	for {
		_, err := ops.DB(target)
		if err == nil {
			db, err := s.restoreDatabase(target)
			if err != nil || db.ID == source.ID || db.Engine != source.Engine || db.Version != source.Version ||
				db.Labels.Source != source.Name || db.Labels.BackupUID != backupUID || (db.Labels.Temporary == "true") != temporary {
				return nil, fail("WRITE_UNVERIFIED", "Visible restore target could not be matched to the request. Inspect it before retrying.")
			}
			switch db.Status.Value {
			case "Running":
				return db.restoreSummary(s.Namespace), nil
			case "Failed", "Abnormal":
				return nil, fail("RESTORE_FAILED", "Target reported %s. Use db backup inspect to check the target.", db.Status.Value)
			}
		} else if publicFailure(err).Code != "NOT_FOUND" {
			return nil, fail("WRITE_UNVERIFIED", "Restore was submitted but target inventory could not be read. Inspect it before retrying.")
		}
		if !time.Now().Before(end) {
			return nil, fail("WAIT_TIMEOUT", "Target did not reach Running. Use db backup inspect before retrying.")
		}
		sleepUntil(end)
	}
}

func (s *Session) inspectDBRestore(target, database string) (Object, error) {
	db, err := s.restoreDatabase(target)
	if err != nil {
		return nil, err
	}
	if db.Engine != "postgresql" || validName(db.Labels.Source) != nil || db.Labels.Source == target ||
		!dnsName(db.Labels.BackupUID) || len(db.Labels.BackupUID) > 63 {
		return nil, fail("INPUT", "Inspect requires a PostgreSQL target created by db backup restore.")
	}
	out := db.restoreSummary(s.Namespace)
	if db.Status.Value != "Running" {
		return out, nil
	}

	request := Object{"dbName": db.Name, "dbType": "postgresql"}
	var databases []string
	if err := s.readDBProvider("POST", "/api/db/getDatabases", request, &databases); err != nil {
		return nil, err
	}
	slices.Sort(databases)
	out["databases"] = databases
	if database == "" {
		return out, nil
	}
	if !slices.Contains(databases, database) {
		return nil, fail("NOT_FOUND", "Requested database is absent from the target catalog.")
	}
	var tables []string
	request["databaseName"] = database
	if err := s.readDBProvider("POST", "/api/db/getTables", request, &tables); err != nil {
		return nil, err
	}
	slices.Sort(tables)
	out["database"], out["publicTables"] = database, tables
	return out, nil
}
