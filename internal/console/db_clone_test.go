package console

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestCloneSQLRejectsRiskyInput(t *testing.T) {
	for _, sql := range []string{
		"DROP /* before kind */ DATABASE source",
		"SELECT 1; ALTER DATABASE source CONNECTION LIMIT 0",
		"COMMENT ON DATABASE source IS 'new'",
		"CREATE ROLE unnecessary",
		"SELECT pg_catalog.pg_terminate_backend(123)",
		`SELECT pg_catalog."pg_cancel_backend"(123)`,
		"SELECT 1; COMMIT",
		"\\connect source",
	} {
		if err := validateCloneSQL([]byte(sql)); err == nil {
			t.Errorf("unexpectedly accepted %q", sql)
		}
	}
	for _, sql := range []string{
		"CREATE TABLE copy_stage(id bigint); INSERT INTO copy_stage VALUES (1)",
		"SELECT 'DROP DATABASE and pg_terminate_backend'; -- COMMENT ON DATABASE",
	} {
		if err := validateCloneSQL([]byte(sql)); err != nil {
			t.Errorf("rejected ordinary SQL: %v", err)
		}
	}
}

func TestCloneLiveExecutionDisabled(t *testing.T) {
	// No transport is available. The execution guard must return before
	// attempting provider discovery, Terminal startup or receipt processing.
	s := Session{}
	flags := options{execute: true, timeout: 10, backupTargetUID: "instance-uid", backupUID: "newest-uid"}
	if _, err := s.cloneDatabase("demo-db", "catalog", "catalog-next", flags); err == nil || publicFailure(err).Code != "UNSUPPORTED" {
		t.Fatal("clone execution was not blocked without a local mock profile")
	}
	if _, err := s.runCloneSQL("demo-db", "catalog-next", flags); err == nil || publicFailure(err).Code != "UNSUPPORTED" {
		t.Fatal("clone SQL execution was not blocked without a local mock profile")
	}
}

func TestCloneAndCloneSQLAgainstMockTerminal(t *testing.T) {
	mock := &cloneTerminalMock{t: t, instance: "demo-db", uid: "instance-uid",
		catalog: map[string]mockLogicalDB{"catalog": {oid: 22001, owner: "app_owner"}}}
	base := mock.serve()
	profiles := Profiles{Directory: t.TempDir()}
	t.Setenv("SEALOS_CONSOLE_CONFIG_DIR", profiles.Directory)
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"workspaceId":"ns-demo","workspaceUid":"workspace-uid"}`))
	if err := profiles.Save("mock", Profile{URL: base, LocalTest: true, Token: "mock." + payload + ".synthetic", Workspace: "ns-demo"}); err != nil {
		t.Fatal(err)
	}

	sql := []byte("SELECT 1;\n" + strings.Repeat("-- upload chunk fixture\n", 500))
	file := filepath.Join(t.TempDir(), "migration.sql")
	if err := os.WriteFile(file, sql, 0600); err != nil {
		t.Fatal(err)
	}
	mock.mu.Lock()
	mock.expectedSQL = sql
	mock.mu.Unlock()
	call := func(expectedCode int, arguments ...string) Object {
		t.Helper()
		var out, diagnostic bytes.Buffer
		args := append([]string{"--profile", "mock", "--timeout", "8", "db", "clone"}, arguments...)
		if code := Run(args, strings.NewReader(""), &out, &diagnostic, "test"); code != expectedCode {
			t.Fatalf("unexpected exit code %d for %v: %s%s", code, arguments, out.String(), diagnostic.String())
		}
		if strings.Contains(out.String()+diagnostic.String(), "CLONE_MOCK_PRIVATE") {
			t.Fatal("clone command exposed private transport data")
		}
		var result Object
		if err := json.Unmarshal(append(out.Bytes(), diagnostic.Bytes()...), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	create := func(target, backupUID string) []string {
		return []string{"demo-db", "catalog", target, "--target-uid", "instance-uid", "--backup-uid", backupUID}
	}

	plan := call(0, create("catalog-next", "newest-uid")...)
	if plan["executed"] != false || plan["backupUID"] != "newest-uid" || plan["executionScope"] != "local-mock" || mock.countStarts() != 0 {
		t.Fatal("clone preview did not verify the backup without opening the Terminal")
	}
	stale := call(1, append(create("catalog-next", "older-uid"), "--execute")...)
	if at(stale, "error", "code") != "BACKUP_MISMATCH" || mock.countStarts() != 0 {
		t.Fatal("stale backup UID started the Terminal")
	}
	mock.mu.Lock()
	mock.sourceBusy = true
	mock.mu.Unlock()
	busy := call(1, append(create("catalog-next", "newest-uid"), "--execute")...)
	if at(busy, "error", "code") != "CLONE_PRECONDITION" || !strings.Contains(str(at(busy, "error", "message")), "source-busy") {
		t.Fatal("active source sessions did not stop clone creation")
	}
	mock.mu.Lock()
	mock.sourceBusy = false
	mock.changeBackupAfterStart = true
	mock.changeBackupAt = mock.starts + 1
	mock.mu.Unlock()
	rechecked := call(1, append(create("catalog-next", "newest-uid"), "--execute")...)
	if at(rechecked, "error", "code") != "BACKUP_MISMATCH" || mock.countSessions() != 1 {
		t.Fatal("backup change during Terminal startup did not prevent the upload")
	}
	mock.mu.Lock()
	mock.changeBackupAfterStart = false
	mock.mu.Unlock()
	created := call(0, append(create("catalog-next", "newest-uid"), "--execute")...)
	if created["owner"] != "app_owner" || created["state"] != "cloned" || created["simulation"] != true ||
		at(created, "receipt", "sourceOID") != float64(22001) || at(created, "receipt", "targetOID") != float64(22002) {
		t.Fatalf("clone did not produce the expected owner and receipt: %v", created)
	}
	duplicate := call(1, append(create("catalog-next", "newest-uid"), "--execute")...)
	if at(duplicate, "error", "code") != "CLONE_PRECONDITION" || !strings.Contains(str(at(duplicate, "error", "message")), "target-exists") {
		t.Fatal("clone did not reject the existing target")
	}
	receiptPath := filepath.Join(t.TempDir(), "clone.json")
	data, err := json.Marshal(created)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(receiptPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	migrate := []string{"sql", "demo-db", "catalog-next", "--receipt", receiptPath, "--file", file}
	starts := mock.countStarts()
	migrationPlan := call(0, migrate...)
	if migrationPlan["executed"] != false || migrationPlan["fileBytes"] != float64(len(sql)) || mock.countStarts() != starts {
		t.Fatal("clone SQL preview unexpectedly used the Terminal")
	}
	badTarget := call(1, "sql", "demo-db", "catalog", "--receipt", receiptPath, "--file", file, "--execute")
	if at(badTarget, "error", "code") != "IDENTITY_MISMATCH" || mock.countStarts() != starts {
		t.Fatal("source database received the clone's receipt")
	}
	ok := call(0, append(migrate, "--execute")...)
	if ok["output"] != "rows\n1\n" || ok["state"] != "completed" || ok["transaction"] != "single" || mock.migrations() != 1 {
		t.Fatal("verified clone SQL did not complete one migration")
	}
	mock.mu.Lock()
	mock.catalog["catalog-next"] = mockLogicalDB{oid: 22003, owner: "app_owner"}
	mock.mu.Unlock()
	replaced := call(1, append(migrate, "--execute")...)
	if at(replaced, "error", "code") != "IDENTITY_MISMATCH" || mock.migrations() != 1 {
		t.Fatal("same-name ordinary database received SQL for the former clone")
	}
	mock.mu.Lock()
	mock.dropAfterRelease = true
	mock.mu.Unlock()
	sessions := mock.countSessions()
	unknown := call(1, append(create("another-clone", "newest-uid"), "--execute")...)
	if !strings.Contains(str(at(unknown, "error", "message")), "outcome is unknown") || mock.countSessions() != sessions+1 {
		t.Fatal("disconnect after upload release did not return an uncertain result without retrying")
	}
}

func TestCloneTemporaryInstanceUsesItsOwnBackup(t *testing.T) {
	mock := &cloneTerminalMock{t: t, instance: "sh-dr-0123456789abcdef", uid: "temporary-uid",
		catalog: map[string]mockLogicalDB{"catalog": {oid: 22001, owner: "app_owner"}}}
	base := mock.serve()
	s := backupTestSession(base)
	s.Profile = Profile{URL: base, LocalTest: true}
	s.providers["terminal"] = base
	flags := options{timeout: 8, backupTargetUID: mock.uid, backupUID: "original-backup-uid"}
	if _, err := s.cloneDatabase(mock.instance, "catalog", "catalog-next", flags); err == nil || publicFailure(err).Code != "BACKUP_MISMATCH" {
		t.Fatal("clone used the original instance's backup to authorize a clone of the restored instance")
	}
	flags.backupUID, flags.execute = "newest-uid", true
	if _, err := s.cloneDatabase(mock.instance, "catalog", "catalog-next", flags); err != nil {
		t.Fatal(err)
	}
}

type mockLogicalDB struct {
	oid    uint32
	owner  string
	marker string
}

type cloneTerminalMock struct {
	t                      *testing.T
	mu                     sync.Mutex
	instance, uid          string
	starts, sessions, runs int
	sourceBusy             bool
	changeBackupAfterStart bool
	changeBackupAt         int
	dropAfterRelease       bool
	catalog                map[string]mockLogicalDB
	expectedSQL            []byte
}

func (m *cloneTerminalMock) countStarts() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.starts
}

func (m *cloneTerminalMock) countSessions() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions
}

func (m *cloneTerminalMock) migrations() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runs
}

func (m *cloneTerminalMock) serve() string {
	auth := base64.StdEncoding.EncodeToString([]byte("mock:CLONE_MOCK_PRIVATE"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data any
		pod := m.instance + "-postgresql-0"
		switch r.Method + " " + r.URL.RequestURI() {
		case "GET /api/auth/namespace/list":
			data = Object{"namespaces": []Object{{"id": "ns-demo", "uid": "workspace-uid"}}}
		case "GET /api/auth/getKubeconfig":
			data = Object{"kubeconfig": "contexts:\n- context:\n    namespace: ns-demo\n"}
		case "GET /api/desktop/getInstalledApps":
			data = []Object{
				{"key": "system-terminal", "data": Object{"url": "http://" + r.Host}},
				{"key": "system-dbprovider", "data": Object{"url": "http://" + r.Host}},
			}
		case "GET /api/getDBByName?name=" + m.instance:
			detail := Object{"id": m.uid, "dbName": m.instance, "dbType": "postgresql", "dbVersion": "postgresql-14.8.0",
				"status": Object{"value": "Running"}}
			if temporaryRestoreName.MatchString(m.instance) {
				detail["labels"] = Object{restoreTempLabel: "true", restoreSourceLabel: "demo-db", restoreBackupLabel: "original-backup-uid"}
			}
			data = detail
		case "GET /api/getDBList":
			data = []Object{{"name": m.instance, "id": m.uid, "dbType": "postgresql", "status": Object{"value": "Running"}}}
		case "GET /api/backup/getBackupList?dbName=" + m.instance:
			data = m.backups()
		case "GET /api/pod/getPodsByDBName?name=" + m.instance:
			data = []Object{{"metadata": Object{"name": pod, "namespace": "ns-demo", "uid": "pod-uid",
				"labels": Object{"app.kubernetes.io/instance": m.instance}},
				"spec": Object{"containers": []Object{{"name": "postgresql"}}}, "status": []Object{{"name": "postgresql", "ready": true}},
			}}
		case "POST /api/apply":
			m.mu.Lock()
			m.starts++
			m.mu.Unlock()
			data = "http://" + r.Host + "/?authorization=" + url.QueryEscape(auth)
		case "GET /ws":
			m.terminal(w, r, auth, pod)
			return
		default:
			m.t.Errorf("unexpected API request: %s %s", r.Method, r.URL.RequestURI())
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(Object{"code": 200, "data": data})
	}))
	m.t.Cleanup(srv.Close)
	return srv.URL
}

func (m *cloneTerminalMock) backups() []Object {
	m.mu.Lock()
	defer m.mu.Unlock()
	makeBackup := func(name, uid, phase, completed string) Object {
		return Object{"metadata": Object{"uid": uid, "name": name, "namespace": "ns-demo",
			"labels": Object{"app.kubernetes.io/instance": m.instance}},
			"spec":   Object{"backupMethod": "pg-basebackup", "backupPolicyName": m.instance + "-postgresql-backup-policy"},
			"status": Object{"phase": phase, "completionTimestamp": completed}}
	}
	rows := []Object{makeBackup("newest", "newest-uid", "Completed", "2026-12-14T10:10:00Z"),
		makeBackup("older", "older-uid", "Completed", "2026-12-14T10:00:00Z"), makeBackup("pending", "pending-uid", "Running", "")}
	if m.changeBackupAfterStart && m.starts >= m.changeBackupAt {
		rows = append(rows, makeBackup("raced", "raced-uid", "Completed", "2026-12-14T10:20:00Z"))
	}
	return rows
}

func (m *cloneTerminalMock) terminal(w http.ResponseWriter, r *http.Request, auth, pod string) {
	m.mu.Lock()
	m.sessions++
	m.mu.Unlock()
	if r.Header.Get("Authorization") != "Basic "+auth {
		m.t.Error("mock Terminal did not receive expected authorization")
		w.WriteHeader(http.StatusForbidden)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"tty"}})
	if err != nil {
		m.t.Error(err)
		return
	}
	defer conn.CloseNow()
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if _, _, err := conn.Read(ctx); err != nil {
		m.t.Error(err)
		return
	}
	send := func(data string) bool {
		if err := conn.Write(ctx, websocket.MessageBinary, []byte("0"+data)); err != nil {
			m.t.Error(err)
			return false
		}
		return true
	}
	if !send("mock terminal prompt") {
		return
	}
	_, line, err := conn.Read(ctx)
	fields := strings.Split(string(line), "'")
	if err != nil || len(fields) != 5 {
		m.t.Error("invalid managed Terminal startup line")
		return
	}
	wrapper, err := base64.StdEncoding.DecodeString(fields[3])
	wrapperText := string(wrapper)
	nonce := cloneNoncePatternInScript.FindString(wrapperText)
	args := cloneReceiverArgs.FindStringSubmatch(wrapperText)
	if err != nil || nonce == "" || len(args) != 4 || !strings.Contains(wrapperText, "'"+pod+"' '-c' 'postgresql' '-i'") ||
		!strings.Contains(wrapperText, "' </dev/tty\ncode=$?") {
		m.t.Error("clone command failed to scope the PTY upload to the PostgreSQL Pod")
		return
	}
	if !send("CLONE_MOCK_PRIVATE\x1e"+nonce+"-start\x1f") || !send("\x1e"+nonce+"-ack:0\x1f") {
		return
	}
	var stream strings.Builder
	count, _ := strconv.Atoi(args[3])
	for i := 1; i <= count; i++ {
		_, frame, err := conn.Read(ctx)
		prefix := "0" + strconv.Itoa(i) + ":"
		if err != nil || !bytes.HasPrefix(frame, []byte(prefix)) || !bytes.HasSuffix(frame, []byte("\r")) {
			m.t.Error("clone upload was not acknowledged in order")
			return
		}
		stream.Write(frame[len(prefix) : len(frame)-1])
		if !send("\x1e" + nonce + "-ack:" + strconv.Itoa(i) + "\x1f") {
			return
		}
	}
	_, end, err := conn.Read(ctx)
	hash := sha256.Sum256([]byte(stream.String()))
	decoded, decodeErr := base64.StdEncoding.DecodeString(stream.String())
	if err != nil || decodeErr != nil || string(end) != "0"+nonce+"-end\r" || hex.EncodeToString(hash[:]) != args[2] {
		m.t.Error("clone upload failed verification")
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dropAfterRelease {
		return
	}
	transaction := strings.Contains(wrapperText, "--single-transaction")
	result, exit := m.runSQLStub(string(decoded), args[1], transaction, count)
	send(result + "\x1e" + nonce + "-exit:" + strconv.Itoa(exit) + "\x1f")
}

var (
	cloneNoncePatternInScript = regexp.MustCompile(`cli-[a-f0-9]{24}`)
	cloneReceiverArgs         = regexp.MustCompile(`'sealos-sql' '([^']+)' '([a-f0-9]{64})' 'cli-[a-f0-9]{24}' '([0-9]+)'`)
	cloneMockSet              = regexp.MustCompile(`(?m)^\\set ([a-z_]+) '([^']+)'$`)
)

func (m *cloneTerminalMock) runSQLStub(script, connectionDB string, transaction bool, chunks int) (string, int) {
	m.t.Helper()
	params := map[string]string{}
	for _, found := range cloneMockSet.FindAllStringSubmatch(script, -1) {
		params[found[1]] = found[2]
	}
	source, sourceExists := m.catalog[params["source"]]
	target, targetExists := m.catalog[params["target"]]
	if !transaction {
		if connectionDB == params["source"] || !strings.Contains(script, "FROM pg_catalog.pg_stat_activity WHERE datid = d.oid") ||
			!strings.Contains(script, "FROM pg_catalog.pg_prepared_xacts") || strings.Contains(script, "pg_terminate_backend") ||
			!strings.Contains(script, "WITH TEMPLATE %I OWNER %I ALLOW_CONNECTIONS false") ||
			!strings.Contains(script, "shobj_description") {
			m.t.Error("clone script lacks the expected PostgreSQL and ownership guards")
			return "", 3
		}
		switch {
		case !sourceExists:
			return "source-missing\n", 0
		case targetExists:
			return "target-exists\n", 0
		case m.sourceBusy:
			return "source-busy\n", 0
		}
		newOID := source.oid + 1
		tag := params["marker"] + strconv.FormatUint(uint64(source.oid), 10) + ":" + strconv.FormatUint(uint64(newOID), 10)
		m.catalog[params["target"]] = mockLogicalDB{oid: newOID, owner: source.owner, marker: tag}
		out, _ := json.Marshal(Object{"sourceOID": source.oid, "targetOID": newOID, "owner": source.owner})
		return string(out) + "\n", 0
	}
	guardAt := strings.Index(script, "AS clone_verified")
	sqlAt := strings.Index(script, "pg_catalog.decode(")
	if chunks < 2 || guardAt < 0 || sqlAt <= guardAt || !strings.Contains(script, "pg_catalog.current_database() = :'target'") ||
		!strings.Contains(script, "pg_catalog.shobj_description(dst.oid, 'pg_database') = :'marker'") {
		m.t.Error("migration script did not place its receipt check before the SQL payload")
		return "", 3
	}
	if !sourceExists || !targetExists || connectionDB != params["target"] || params["source_oid"] != strconv.FormatUint(uint64(source.oid), 10) ||
		params["target_oid"] != strconv.FormatUint(uint64(target.oid), 10) || params["marker"] != target.marker {
		return "", 0
	}
	literal := "pg_catalog.decode('"
	start := sqlAt + len(literal)
	end := strings.IndexByte(script[start:], '\'')
	if !strings.HasPrefix(script[sqlAt:], literal) || end < 0 {
		m.t.Error("migration bytes were not encoded as one PostgreSQL literal")
		return "", 3
	}
	received, err := base64.StdEncoding.DecodeString(script[start : start+end])
	if err != nil || !bytes.Equal(received, m.expectedSQL) {
		m.t.Error("verified clone SQL did not preserve the migration file's bytes")
		return "", 3
	}
	m.runs++
	return params["verification"] + "\nrows\n1\n", 0
}
