package console

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTemporaryRestoreCleanupCLI(t *testing.T) {
	base, _ := localServer(t, "none")
	t.Setenv("SEALOS_CONSOLE_CONFIG_DIR", t.TempDir())
	call := func(input string, wantCode int, args ...string) Object {
		t.Helper()
		var out, stderr bytes.Buffer
		exit := Run(append([]string{"--profile", "mock"}, args...), strings.NewReader(input), &out, &stderr, "test")
		if exit != wantCode {
			t.Fatalf("exit=%d, want %d: %s", exit, wantCode, stderr.String())
		}
		if strings.Contains(out.String()+stderr.String(), "SIMULATED_BACKUP_PRIVATE_VALUE") {
			t.Fatal("cleanup workflow exposed a credential")
		}
		var raw []byte
		if exit == 0 {
			raw = out.Bytes()
		} else {
			raw = bytes.TrimSpace(stderr.Bytes())
			if last := bytes.LastIndexByte(raw, '\n'); last >= 0 {
				raw = raw[last+1:]
			}
		}
		if args[0] == "db" && args[1] == "backup" && args[2] == "cleanup" && exit == 0 &&
			strings.Contains(strings.Join(args, " "), "--execute") && !strings.Contains(stderr.String(), dbCleanupRisk) {
			t.Fatal("executing cleanup did not warn about the name-based delete")
		}
		var result Object
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	call("demo\n", 0, "auth", "login", "--url", base, "--username", "demo", "--password-stdin", "--local-test", "--workspace", "ns-demo")
	cfg, err := json.Marshal(dbConfig())
	if err != nil {
		t.Fatal(err)
	}
	call(string(cfg), 0, "db", "create", "--file", "-", "--execute")
	backup := call("", 0, "db", "backup", "create", "demo-db", "cleanup-test", "--execute", "--wait", "1")
	backupUID := str(at(backup, "backup", "uid"))
	preview := call("", 0, "db", "backup", "restore", "demo-db", "cleanup-test", "--temporary")
	if preview["executed"] != false || !temporaryRestoreName.MatchString(str(preview["target"])) {
		t.Fatal("temporary restore preview lacks a generated name")
	}
	call("", 1, "db", "get", str(preview["target"]))
	created := call("", 0, "db", "backup", "restore", "demo-db", "cleanup-test", "--temporary", "--execute", "--wait", "1")
	target, uid := str(created["target"]), str(at(created, "database", "uid"))
	if !temporaryRestoreName.MatchString(target) || target == preview["target"] || uid == "" || at(created, "database", "temporary") != true {
		t.Fatal("temporary restore did not return a newly generated, marked instance")
	}

	cleanupArgs := func(target, uid, source, backupUID string) []string {
		return []string{"db", "backup", "cleanup", target, "--target-uid", uid, "--source", source, "--backup-uid", backupUID}
	}
	for _, test := range []struct {
		target, uid, source, backupUID, code string
	}{
		{target, "stale-uid", "demo-db", backupUID, "IDENTITY_MISMATCH"},
		{target, uid, "other-db", backupUID, "IDENTITY_MISMATCH"},
		{target, uid, "demo-db", "other-backup", "IDENTITY_MISMATCH"},
		{target, uid, target, backupUID, "INPUT"},
		{target, "", "demo-db", backupUID, "INPUT"},
		{"demo-db", uid, "demo-db", backupUID, "INPUT"},
		{"sh-dr-abcdef", uid, "demo-db", backupUID, "INPUT"},
		{"sh-dr-ABCDEF012345", uid, "demo-db", backupUID, "INPUT"},
	} {
		response := call("", 1, append(cleanupArgs(test.target, test.uid, test.source, test.backupUID), "--execute")...)
		if at(response, "error", "code") != test.code {
			t.Fatalf("unexpected failure code for %q, expected %q", test.target, test.code)
		}
	}

	args := cleanupArgs(target, uid, "demo-db", backupUID)
	planned := call("", 0, args...)
	if planned["executed"] != false || planned["state"] != "preview" || planned["risk"] != dbCleanupRisk {
		t.Fatal("cleanup preview failed to report the name-based risk")
	}
	call("", 0, "db", "backup", "inspect", target)
	result := call("", 0, append(args, "--execute", "--wait", "1")...)
	if result["state"] != "absent-from-inventory" || result["executed"] != true || result["simulation"] != true {
		t.Fatal("cleanup failed to confirm absence from the mock inventory")
	}
	call("", 1, "db", "get", target)
	call("", 0, "db", "get", "demo-db")
	call("", 0, "db", "backup", "get", "demo-db", "cleanup-test")

	// A restore with the same name and provenance still has a different UID.
	// The ordinary restore path cannot opt into the temporary label.
	replacement := call("", 0, "db", "backup", "restore", "demo-db", "cleanup-test", target, "--execute", "--wait", "1")
	replacementUID := str(at(replacement, "database", "uid"))
	if replacementUID == uid || replacementUID == "" {
		t.Fatal("mock reused an instance UID")
	}
	result = call("", 1, append(args, "--execute")...)
	if at(result, "error", "code") != "IDENTITY_MISMATCH" {
		t.Fatal("cleanup accepted stale identity for a same-name replacement")
	}
	result = call("", 1, append(cleanupArgs(target, replacementUID, "demo-db", backupUID), "--execute")...)
	if at(result, "error", "code") != "INPUT" {
		t.Fatal("cleanup accepted a regular restore in the temporary name format")
	}
	call("", 0, "db", "backup", "inspect", target)

	ordinary := dbConfig()
	ordinary["name"] = "sh-dr-012345abcdef"
	cfg, err = json.Marshal(ordinary)
	if err != nil {
		t.Fatal(err)
	}
	call(string(cfg), 0, "db", "create", "--file", "-", "--execute")
	ordinaryDB, err := localSession(t, base).restoreDatabase("sh-dr-012345abcdef")
	if err != nil {
		t.Fatal(err)
	}
	result = call("", 1, append(cleanupArgs(ordinaryDB.Name, ordinaryDB.ID, "demo-db", backupUID), "--execute")...)
	if at(result, "error", "code") != "INPUT" {
		t.Fatal("cleanup accepted an ordinary database")
	}
	call("", 0, "db", "get", "sh-dr-012345abcdef")
}

func TestDBCleanupReadBackAndSingleDelete(t *testing.T) {
	for _, test := range []struct {
		name, visibleUID, expectedState, expectedCode string
		timeout, invalidInventory                     bool
	}{
		{name: "accepted but still visible", visibleUID: "target-uid", expectedState: "original-uid-still-visible"},
		{name: "replacement seen after request", visibleUID: "replacement-uid", expectedCode: "IDENTITY_MISMATCH"},
		{name: "timeout after commit", expectedCode: "CLEANUP_UNCERTAIN", timeout: true},
		{name: "malformed inventory after acceptance", invalidInventory: true, expectedCode: "WRITE_UNVERIFIED"},
		{name: "timeout and malformed inventory", timeout: true, invalidInventory: true, expectedCode: "CLEANUP_UNCERTAIN"},
	} {
		t.Run(test.name, func(t *testing.T) {
			const target = "sh-dr-0123456789abcdef"
			var deletes, reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var data any
				switch r.Method + " " + r.URL.RequestURI() {
				case "GET /api/getDBByName?name=" + target:
					data = Object{"id": "target-uid", "dbName": target, "dbType": "postgresql", "labels": Object{
						restoreSourceLabel: "demo-db", restoreBackupLabel: "backup-uid", restoreTempLabel: "true",
					}}
				case "DELETE /api/delDBByName?name=" + target:
					deletes.Add(1)
					if test.timeout {
						<-r.Context().Done()
						return
					}
				case "GET /api/getDBList":
					if deletes.Load() == 0 {
						t.Error("status read preceded the delete")
					}
					reads.Add(1)
					rows := []Object{}
					if test.visibleUID != "" {
						rows = append(rows, Object{"name": target, "id": test.visibleUID})
					}
					if test.invalidInventory {
						rows = append(rows, Object{"name": target})
					}
					data = rows
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(Object{"code": 200, "data": data})
			}))
			defer server.Close()

			s := backupTestSession(server.URL)
			s.HTTP.Client.Timeout = 200 * time.Millisecond
			expected := temporaryDBIdentity{target: target, uid: "target-uid", source: "demo-db", backupUID: "backup-uid"}
			result, err := s.cleanupDBRestore(expected, true, 0, io.Discard)
			if deletes.Load() != 1 || reads.Load() != 1 {
				t.Fatalf("expected one delete and one read-back, got %d and %d", deletes.Load(), reads.Load())
			}
			if test.expectedCode == "" {
				if err != nil || result["state"] != test.expectedState {
					t.Fatalf("unexpected cleanup result: %v %v", result, err)
				}
				return
			}
			if err == nil || publicFailure(err).Code != test.expectedCode {
				t.Fatalf("unexpected cleanup error: %v", err)
			}
			if test.timeout {
				expectedObservation := "absent-from-inventory"
				if test.invalidInventory {
					expectedObservation = "unverified"
				}
				if !strings.Contains(err.Error(), expectedObservation) {
					t.Fatal("uncertain response omitted the observed inventory state")
				}
			}
		})
	}
}
