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
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestRestoreSQLInput(t *testing.T) {
	for _, test := range []struct {
		sql   string
		valid bool
	}{
		{"SELECT 'COMMIT; \\connect', E'\\\\'; -- BEGIN\nSELECT 1;", true},
		{"/* start /* nested */ end */ SELECT $$BEGIN; END;$$, $sql$ROLLBACK;$sql$;", true},
		{"CREATE FUNCTION test() RETURNS int LANGUAGE plpgsql AS $$BEGIN RETURN 1; END$$;", true},
		{"SELECT 1; -- comment\n/* comment */ CoMmIt;", false},
		{"START TRANSACTION;", false},
		{"SELECT 1; PREPARE TRANSACTION 'id';", false},
		{"SELECT 1;\n\\connect other", false},
		{"\\! command", false},
		{"SELECT 'unfinished", false},
		{"-- nothing", false},
	} {
		if err := validateRestoreSQL([]byte(test.sql)); (err == nil) != test.valid {
			t.Errorf("validateRestoreSQL(%q) returned %v", test.sql, err)
		}
	}
}

func TestRestoreSQLThroughTerminalMock(t *testing.T) {
	const (
		target = "sh-dr-0123456789abcdef"
		dbName = "catalog"
	)
	sql := []byte("SELECT '字';\n" + strings.Repeat("-- text to split across upload chunks\n", 450))
	file := filepath.Join(t.TempDir(), "migration.sql")
	if err := os.WriteFile(file, sql, 0600); err != nil {
		t.Fatal(err)
	}
	var starts, sessions, runs atomic.Int32
	var replace, sqlFailure, brokenUpload atomic.Bool
	auth := base64.StdEncoding.EncodeToString([]byte("mock:terminal-private"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data any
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
		case "GET /api/getDBByName?name=" + target:
			uid := "target-uid"
			if replace.Load() && starts.Load() > 0 {
				uid = "replacement-uid"
			}
			data = Object{"id": uid, "dbName": target, "dbType": "postgresql", "dbVersion": "postgresql-14.8.0",
				"status": Object{"value": "Running"}, "labels": Object{
					restoreSourceLabel: "demo-db", restoreBackupLabel: "backup-uid", restoreTempLabel: "true",
				}}
		case "GET /api/getDBList":
			data = []Object{{"name": target, "id": "target-uid", "dbType": "postgresql", "status": Object{"value": "Running"}}}
		case "GET /api/pod/getPodsByDBName?name=" + target:
			data = []Object{{"metadata": Object{"name": target + "-postgresql-0", "namespace": "ns-demo", "uid": "pod-uid",
				"labels": Object{"app.kubernetes.io/instance": target}},
				"spec":   Object{"containers": []Object{{"name": "postgresql"}}},
				"status": []Object{{"name": "postgresql", "ready": true}},
			}}
		case "POST /api/apply":
			starts.Add(1)
			data = "http://" + r.Host + "/?authorization=" + url.QueryEscape(auth)
		case "GET /ws":
			sessions.Add(1)
			if r.Header.Get("Authorization") != "Basic "+auth || r.Header.Get("Origin") != "http://"+r.Host {
				t.Error("wrong managed Terminal authorization")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"tty"}})
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.CloseNow()
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			defer cancel()
			_, hello, err := conn.Read(ctx)
			var handShake Object
			if err != nil || json.Unmarshal(hello, &handShake) != nil || handShake["AuthToken"] != auth {
				t.Error("wrong Terminal handshake")
				return
			}
			exerciseSQLFrames(t, ctx, conn, target, sql, &runs, sqlFailure.Load(), brokenUpload.Load())
			return
		default:
			t.Errorf("unexpected API request: %s %s", r.Method, r.URL.RequestURI())
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(Object{"code": 200, "data": data})
	}))
	defer server.Close()

	t.Setenv("SEALOS_CONSOLE_CONFIG_DIR", t.TempDir())
	profiles, err := DefaultProfiles()
	if err != nil {
		t.Fatal(err)
	}
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"workspaceId":"ns-demo","workspaceUid":"workspace-uid"}`))
	if err := profiles.Save("mock", Profile{URL: server.URL, LocalTest: true, Token: "mock." + payload + ".synthetic", Workspace: "ns-demo"}); err != nil {
		t.Fatal(err)
	}
	call := func(uid string, execute bool) (Object, int) {
		t.Helper()
		args := []string{"--profile", "mock", "db", "backup", "sql", target,
			"--source", "demo-db", "--target-uid", uid, "--backup-uid", "backup-uid",
			"--database", dbName, "--file", file, "--timeout", "8"}
		if execute {
			args = append(args, "--execute")
		}
		var out, diagnostic bytes.Buffer
		code := Run(args, strings.NewReader(""), &out, &diagnostic, "test")
		if strings.Contains(out.String()+diagnostic.String(), "terminal-private") ||
			strings.Contains(out.String()+diagnostic.String(), "simulated-sensitive") {
			t.Fatal("SQL command exposed sensitive diagnostics")
		}
		var result Object
		raw := out.Bytes()
		if len(raw) == 0 {
			raw = diagnostic.Bytes()
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		return result, code
	}
	preview, code := call("target-uid", false)
	if code != 0 || preview["executed"] != false || preview["podUID"] != "pod-uid" || preview["fileBytes"] != float64(len(sql)) || starts.Load() != 0 {
		t.Fatalf("unexpected SQL preview: %v, code %d", preview, code)
	}
	badUID, code := call("stale-uid", true)
	if code == 0 || at(badUID, "error", "code") != "IDENTITY_MISMATCH" || starts.Load() != 0 {
		t.Fatal("stale identity started the Terminal")
	}
	result, code := call("target-uid", true)
	if code != 0 || result["simulation"] != true || result["output"] != "rows\n1\n" || result["state"] != "completed" ||
		sessions.Load() != 1 || runs.Load() != 1 {
		t.Fatalf("unexpected SQL result: %v, code %d", result, code)
	}
	sqlFailure.Store(true)
	result, code = call("target-uid", true)
	if code != 3 || result["state"] != "failed" || result["output"] != "" {
		t.Fatalf("failed SQL returned the wrong status: %v, code %d", result, code)
	}
	brokenUpload.Store(true)
	result, code = call("target-uid", true)
	if code == 0 || at(result, "error", "code") != "WRITE_UNVERIFIED" || runs.Load() != 2 || sessions.Load() != 3 {
		t.Fatal("broken upload ran or retried SQL")
	}
	replace.Store(true)
	result, code = call("target-uid", true)
	if code == 0 || at(result, "error", "code") != "IDENTITY_MISMATCH" || sessions.Load() != 3 {
		t.Fatal("replacement during Terminal setup received SQL")
	}
}

func exerciseSQLFrames(t *testing.T, ctx context.Context, conn *websocket.Conn, target string, sql []byte, runs *atomic.Int32, failSQL, breakUpload bool) {
	t.Helper()
	send := func(output string) bool {
		if err := conn.Write(ctx, websocket.MessageBinary, []byte("0"+output)); err != nil {
			t.Error(err)
			return false
		}
		return true
	}
	if !send("mock prompt") {
		return
	}
	_, line, err := conn.Read(ctx)
	fields := strings.Split(string(line), "'")
	if err != nil || len(fields) != 5 {
		t.Error("invalid SQL Terminal startup line")
		return
	}
	script, err := base64.StdEncoding.DecodeString(fields[3])
	nonce := regexp.MustCompile(`cli-[0-9a-f]{24}`).FindString(string(script))
	if err != nil || nonce == "" || !strings.Contains(string(script), "'"+target+"-postgresql-0' '-c' 'postgresql' '-i'") ||
		!strings.Contains(string(script), "' </dev/tty\ncode=$?") {
		t.Error("SQL must use the scoped managed Terminal exec with explicit PTY stdin")
		return
	}
	encoded := base64.StdEncoding.EncodeToString(sql)
	digest := sha256.Sum256([]byte(encoded))
	if !strings.Contains(string(script), hex.EncodeToString(digest[:])) || bytes.Contains(script, sql) {
		t.Error("SQL should be staged by checksum without embedding it in the startup line")
		return
	}

	if !send("simulated-sensitive\x1e"+nonce) || !send("-start\x1f\x1e"+nonce+"-ack:") || !send("0\x1f") {
		return
	}
	var received strings.Builder
	for seq := 1; received.Len() < len(encoded); seq++ {
		_, frame, err := conn.Read(ctx)
		prefix := "0" + strconv.Itoa(seq) + ":"
		if err != nil || !bytes.HasPrefix(frame, []byte(prefix)) || !bytes.HasSuffix(frame, []byte("\r")) || len(frame) > terminalUploadChunk+16 {
			t.Error("unexpected SQL chunk")
			return
		}
		received.Write(frame[len(prefix) : len(frame)-1])
		if breakUpload {
			return
		}
		if !send("\x1e" + nonce + "-ack:" + strconv.Itoa(seq) + "\x1f") {
			return
		}
	}
	_, end, err := conn.Read(ctx)
	if err != nil || string(end) != "0"+nonce+"-end\r" || received.String() != encoded {
		t.Error("SQL upload did not preserve the full byte stream")
		return
	}
	runs.Add(1)
	if failSQL {
		send("simulated-sensitive\x1e" + nonce + "-exit:3\x1f")
	} else {
		send("rows\n1\n\x1e" + nonce + "-exit:0\x1f")
	}
}
