package simulator

import (
	"encoding/hex"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"time"
)

var mockTemporaryRestoreName = regexp.MustCompile(`^sh-dr-[0-9a-f]{12,44}$`)

func (s *Server) routeDBBackup(method, path string, body object) (int, any, bool, bool) {
	u, err := url.Parse(path)
	if err != nil {
		return 0, nil, false, false
	}
	respond := func(status int, payload any) (int, any, bool, bool) { return status, payload, false, true }
	const instance = "app.kubernetes.io/instance"
	switch method + " " + u.Path {
	case "GET /api/getEnv":
		a, b := good(object{"BACKUP_ENABLED": true})
		return respond(a, b)
	case "GET /api/getDBByName":
		name := u.Query().Get("name")
		db, exists := s.dbs[name]
		if !exists {
			a, b := bad(404, "Database not found.")
			return respond(a, b)
		}
		a, b := good(object{
			"dbName": name, "dbType": db["dbType"], "dbVersion": db["version"], "id": db["id"],
			"cpu": db["cpu"], "memory": db["memory"], "storage": db["storage"], "status": db["status"], "labels": db["labels"],
		})
		return respond(a, b)
	case "GET /api/backup/getBackupList":
		db := u.Query().Get("dbName")
		if db == "" {
			a, b := bad(400, "Backup list requires the database name.")
			return respond(a, b)
		}
		items := []any{}
		for _, backup := range s.backups {
			if lookup(backup, "metadata", "labels", instance) == db {
				items = append(items, backup)
			}
		}
		a, b := good(items)
		return respond(a, b)
	case "POST /api/backup/create":
		name, dbName, engine := text(body["backupName"]), text(body["dbName"]), text(body["dbType"])
		db, exists := s.dbs[dbName]
		method := map[string]string{"postgresql": "pg-basebackup", "mongodb": "dump", "apecloud-mysql": "xtrabackup", "redis": "datafile"}[engine]
		if !exists || engine != db["dbType"] || method == "" || name == "" {
			a, b := bad(400, "Invalid database or backup target.")
			return respond(a, b)
		}
		if _, exists := s.backups[name]; exists || s.Fault == "conflict" {
			a, b := bad(409, "Backup already exists or the write conflicted.")
			return respond(a, b)
		}
		remark := text(body["remark"])
		if len(remark) > 30 {
			a, b := bad(400, "Backup remark exceeds the limit.")
			return respond(a, b)
		}
		policy := engine
		if engine == "apecloud-mysql" {
			policy = "mysql"
		}
		if s.backups == nil {
			s.backups = map[string]object{}
		}
		now := time.Now().UTC().Format(time.RFC3339)
		s.backups[name] = object{
			"metadata": object{
				"name": name, "namespace": "ns-demo", "uid": fmt.Sprintf("mock-backup-%d", len(s.backups)+1), "creationTimestamp": now,
				"labels":      object{instance: dbName, "backup-remark": hex.EncodeToString([]byte(remark))},
				"annotations": object{"dataprotection.kubeblocks.io/connection-password": "SIMULATED_BACKUP_PRIVATE_VALUE"},
			},
			"spec":   object{"backupMethod": method, "backupPolicyName": dbName + "-" + policy + "-backup-policy"},
			"status": object{"phase": "Completed", "completionTimestamp": now, "totalSize": "1024"},
		}
		if engine == "postgresql" {
			s.backupCatalogs[name] = copyCatalog(s.dbCatalogs[dbName])
		}
		a, b := good(nil)
		return a, b, true, true
	case "POST /api/createDB":
		if _, restore := body["backupInfo"]; restore {
			a, b := s.restoreDB(body)
			return a, b, a == 200, true
		}
	case "DELETE /api/delDBByName":
		name := u.Query().Get("name")
		if _, exists := s.dbs[name]; !exists {
			a, b := bad(404, "Database not found.")
			return respond(a, b)
		}
		if s.Fault == "conflict" {
			a, b := bad(409, "Simulated delete conflict.")
			return respond(a, b)
		}
		// The upstream delete is name-based. Keep the safety checks in the CLI
		// so the mock cannot hide a wrong target or imply atomic UID matching.
		delete(s.dbs, name)
		delete(s.dbCatalogs, name)
		a, b := good(nil)
		return a, b, true, true
	case "POST /api/db/getDatabases", "POST /api/db/getTables":
		a, b := s.readDBCatalog(u.Path, body)
		return respond(a, b)
	}
	return 0, nil, false, false
}

func copyCatalog(catalog map[string][]string) map[string][]string {
	out := make(map[string][]string, len(catalog))
	for database, tables := range catalog {
		out[database] = slices.Clone(tables)
	}
	return out
}

func (s *Server) restoreDB(body object) (int, any) {
	form, info := objectOf(body["dbForm"]), objectOf(body["backupInfo"])
	name, target := text(info["name"]), text(form["dbName"])
	backup, exists := s.backups[name]
	if !exists || info["namespace"] != "ns-demo" || lookup(backup, "status", "phase") != "Completed" ||
		lookup(backup, "spec", "backupMethod") != "pg-basebackup" {
		return bad(400, "Restore needs a completed PostgreSQL backup in the selected workspace.")
	}
	password := lookup(backup, "metadata", "annotations", "dataprotection.kubeblocks.io/connection-password")
	if info["connectionPassword"] != password {
		return bad(400, "Invalid backup connection information.")
	}
	source := text(lookup(backup, "metadata", "labels", "app.kubernetes.io/instance"))
	db, exists := s.dbs[source]
	labels := objectOf(form["labels"])
	temporary, hasTemporaryLabel := labels["sealos-console.io/restore-temporary"]
	if hasTemporaryLabel && (temporary != "true" || !mockTemporaryRestoreName.MatchString(target)) {
		return bad(400, "Invalid temporary restore target.")
	}
	expectedLabelCount := 2
	if hasTemporaryLabel {
		expectedLabelCount++
	}
	if !exists || body["isEdit"] != false || target == "" || target == source || form["dbType"] != "postgresql" ||
		form["dbVersion"] != db["version"] || form["cpu"] != db["cpu"] || form["memory"] != db["memory"] ||
		form["storage"] != db["storage"] || number(form["replicas"]) != 1 || form["terminationPolicy"] != "Delete" ||
		lookup(form, "autoBackup", "start") != false || len(labels) != expectedLabelCount ||
		labels["sealos-console.io/restore-source"] != source ||
		labels["sealos-console.io/restore-backup-uid"] != lookup(backup, "metadata", "uid") {
		return bad(400, "Invalid create-only restore configuration.")
	}
	if _, exists := s.dbs[target]; exists || s.Fault == "conflict" {
		return bad(409, "Restore target exists or the write conflicted.")
	}
	s.dbs[target] = object{
		"id": s.nextDatabaseID(), "name": target, "dbType": "postgresql", "version": form["dbVersion"],
		"cpu": form["cpu"], "memory": form["memory"], "storage": form["storage"], "replicas": form["replicas"],
		"status": object{"value": "Running"}, "labels": labels,
	}
	s.dbCatalogs[target] = copyCatalog(s.backupCatalogs[name])
	return good("success create db")
}

func (s *Server) readDBCatalog(path string, body object) (int, any) {
	name := text(body["dbName"])
	catalog, exists := s.dbCatalogs[name]
	if !exists || body["dbType"] != "postgresql" || lookup(s.dbs[name], "status", "value") != "Running" {
		return bad(404, "Running PostgreSQL catalog not found.")
	}
	if path == "/api/db/getDatabases" && len(body) == 2 {
		databases := make([]string, 0, len(catalog))
		for database := range catalog {
			databases = append(databases, database)
		}
		return good(databases)
	}
	if path == "/api/db/getTables" && len(body) == 3 {
		tables, exists := catalog[text(body["databaseName"])]
		if exists {
			return good(tables)
		}
	}
	return bad(404, "Requested PostgreSQL catalog not found.")
}
