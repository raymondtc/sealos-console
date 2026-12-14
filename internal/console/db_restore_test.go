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

	"github.com/raymondtc/sealos-console/internal/simulator"
)

func TestDBRestoreRejectsUnusableBackups(t *testing.T) {
	for _, test := range []struct {
		name, phase, method, namespace, version, expiration, code string
	}{
		{name: "pending", phase: "Running", method: "pg-basebackup", namespace: "ns-demo", code: "BACKUP_NOT_READY"},
		{name: "failed", phase: "Failed", method: "pg-basebackup", namespace: "ns-demo", code: "BACKUP_NOT_READY"},
		{name: "wrong method", phase: "Completed", method: "other", namespace: "ns-demo", code: "UNSUPPORTED"},
		{name: "wrong workspace", phase: "Completed", method: "pg-basebackup", namespace: "ns-other", code: "PROTOCOL"},
		{name: "wrong version", phase: "Completed", method: "pg-basebackup", namespace: "ns-demo", version: "postgresql-16.0", code: "UNSUPPORTED"},
		{name: "expired", phase: "Completed", method: "pg-basebackup", namespace: "ns-demo", expiration: "2000-01-01T00:00:00Z", code: "BACKUP_NOT_READY"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var data any
				switch r.Method + " " + r.URL.RequestURI() {
				case "GET /api/getDBByName?name=demo-db":
					data = Object{"id": "source-id", "dbName": "demo-db", "dbType": "postgresql", "dbVersion": "postgresql-14.8.0"}
				case "GET /api/backup/getBackupList?dbName=demo-db":
					data = []Object{{
						"metadata": Object{"uid": "backup-uid", "name": "backup", "namespace": test.namespace, "labels": Object{
							"app.kubernetes.io/instance": "demo-db", "clusterversion.kubeblocks.io/name": test.version,
						}},
						"spec":   Object{"backupMethod": test.method, "backupPolicyName": "demo-db-postgresql-backup-policy"},
						"status": Object{"phase": test.phase, "expiration": test.expiration},
					}}
				default:
					t.Errorf("unexpected provider request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(Object{"code": 200, "data": data})
			}))
			defer server.Close()
			s := backupTestSession(server.URL)
			_, err := s.restoreDBBackup("demo-db", "backup", "restore-check", true, time.Second)
			if err == nil || publicFailure(err).Code != test.code {
				t.Fatalf("unexpected restore result: %v", err)
			}
		})
	}
}

func TestDBRestoreDoesNotRetryUncertainWrites(t *testing.T) {
	for _, fault := range []string{"conflict", "timeout-after-write"} {
		t.Run(fault, func(t *testing.T) {
			var writes atomic.Int32
			simServer := newRestoreFaultServer(t, fault, &writes)
			s := localSession(t, simServer)
			ops := Operations{Session: s, Namespace: s.Namespace}
			if _, err := ops.CreateDB(dbConfig(), true, 0); err != nil {
				t.Fatal(err)
			}
			source, err := s.backupDatabase("demo-db")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.createDBBackup(source, "backup", "", true, time.Second); err != nil {
				t.Fatal(err)
			}
			s.HTTP.Client.Timeout = 100 * time.Millisecond
			_, err = s.restoreDBBackup("demo-db", "backup", "restore-check", true, time.Second)
			if err == nil || writes.Load() != 1 || strings.Contains(err.Error(), "PRIVATE_PROVIDER_ERROR") {
				t.Fatalf("unexpected write result: %v, writes=%d", err, writes.Load())
			}

			s.HTTP.Client.Timeout = 2 * time.Second
			target, err := s.inspectDBRestore("restore-check", "")
			if fault == "conflict" && err == nil {
				t.Fatal("conflict created a target")
			}
			if fault == "timeout-after-write" && (err != nil || target["status"] != "Running") {
				t.Fatalf("could not inspect the target after the timeout: %v", err)
			}
		})
	}
}

func newRestoreFaultServer(t *testing.T, fault string, writes *atomic.Int32) string {
	t.Helper()
	sim := simulator.New("", "none")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == dbRestorePath {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error("could not read request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			if bytes.Contains(raw, []byte(`"backupInfo"`)) {
				writes.Add(1)
				if fault == "conflict" {
					w.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(w).Encode(Object{"code": 409, "error": Object{"message": "PRIVATE_PROVIDER_ERROR"}})
					return
				}
				captured := httptest.NewRecorder()
				sim.ServeHTTP(captured, r)
				if captured.Code != http.StatusOK {
					t.Error("mock rejected restore before simulating a timeout")
				}
				<-r.Context().Done()
				return
			}
		}
		sim.ServeHTTP(w, r)
	}))
	sim.BaseURL = server.URL
	t.Cleanup(server.Close)
	return server.URL
}
