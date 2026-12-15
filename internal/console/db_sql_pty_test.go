package console

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"
)

func TestRestoreSQLWithPTY(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a Unix PTY")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("requires Python 3 for the local PTY harness")
	}
	const nonce = "cli-0123456789abcdef01234567"
	sql := []byte("SELECT '测试';\n" + string(bytes.Repeat([]byte("-- PTY upload fixture\n"), 500)))
	encoded := base64.StdEncoding.EncodeToString(sql)
	upload := terminalUpload{encoded: encoded}
	hash := sha256.Sum256([]byte(encoded))
	line, err := terminalCommandInput("ns-demo", "sh-dr-test-pod", "postgresql", nonce,
		[]string{"sh", "-c", restoreSQLReceiver, "sealos-sql", "catalog", hex.EncodeToString(hash[:]), nonce, strconv.Itoa(upload.chunks())}, true)
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name string
		mode string
		exit int
	}{
		{"valid frames reach psql", "valid", 0},
		{"corrupt frames stop before psql", "corrupt", 82},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			mockKubectl := `#!/bin/sh
[ "$1 $2 $3 $4 $5 $6 $7 $8" = "-n ns-demo exec sh-dr-test-pod -c postgresql -i --" ] || exit 90
[ -t 0 ] || exit 91
shift 8
exec "$@"
`
			mockPSQL := `#!/bin/sh
exec "$TEST_PYTHON" "$TEST_PSQL" "$@"
`
			for _, file := range []struct {
				name, content string
				mode          os.FileMode
			}{
				{"kubectl", mockKubectl, 0700}, {"psql", mockPSQL, 0700},
				{"psql.py", psqlPTYFixture, 0600},
				{"expected.sql", string(sql), 0600},
			} {
				if err := os.WriteFile(filepath.Join(dir, file.name), []byte(file.content), file.mode); err != nil {
					t.Fatal(err)
				}
			}
			var chunks []string
			for at := 0; at < len(encoded); at += terminalUploadChunk {
				chunk := encoded[at:min(at+terminalUploadChunk, len(encoded))]
				if at == 0 && test.mode == "corrupt" {
					chunk = "X" + chunk[1:]
				}
				chunks = append(chunks, chunk)
			}
			configuration, err := json.Marshal(Object{"nonce": nonce, "line": string(line[1:]), "chunks": chunks, "exit": test.exit})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, python, "-c", uploadPTYHarness)
			cmd.Dir = dir
			cmd.Env = []string{
				"PATH=" + dir + ":/usr/bin:/bin:/sbin", "TEST_PYTHON=" + python, "TEST_PSQL=" + filepath.Join(dir, "psql.py"),
				"TMPDIR=" + dir, "PS1=fixture> ", "TERM=dumb",
				"PGHOST=synthetic.invalid", "PGHOSTADDR=203.0.113.8", "PGSERVICE=outside",
				"PGUSER_SUPERUSER=postgres", "PGPASSWORD_SUPERUSER=spilo-mock-private",
			}
			cmd.Stdin = bytes.NewReader(configuration)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("PTY mock failed: %v\n%s", err, out)
			}
			got, err := os.ReadFile(filepath.Join(dir, "psql-ran"))
			if test.exit == 0 && (err != nil || string(got) != "once") {
				t.Fatal("expected one mock psql invocation after the complete upload")
			}
			if test.exit != 0 && !os.IsNotExist(err) {
				t.Fatal("corrupted SQL reached the psql stub")
			}
		})
	}
}

const uploadPTYHarness = `
import json, os, pty, select, signal, sys, termios, time
cfg = json.load(sys.stdin)
nonce = cfg["nonce"].encode()
start = b"\x1e" + nonce + b"-start\x1f"
ack = b"\x1e" + nonce + b"-ack:"
exit_marker = b"\x1e" + nonce + b"-exit:"
pid, fd = pty.fork()
if pid == 0:
    settings = termios.tcgetattr(0)
    settings[3] &= ~(termios.ICANON | termios.ECHO)
    if cfg.get("secret"): settings[3] |= termios.ECHO | termios.ECHONL
    settings[6][termios.VMIN] = 1
    settings[6][termios.VTIME] = 0
    termios.tcsetattr(0, termios.TCSANOW, settings)
    os.execl("/bin/sh", "sh", "-c", 'printf "fixture> "; IFS= read -r starter; eval "$starter"')

buf = b""
deadline = time.monotonic() + 8
def receive(marker):
    global buf
    while marker not in buf:
        left = deadline - time.monotonic()
        if left <= 0 or not select.select([fd], [], [], left)[0]:
            raise RuntimeError("PTY marker missing: %r (received %d bytes)" % (marker, len(buf)))
        frame = os.read(fd, 16384)
        if not frame:
            raise RuntimeError("PTY closed before acknowledgement")
        buf += frame
        if exit_marker in buf and marker != exit_marker:
            raise RuntimeError("Receiver exited before the expected acknowledgement")
    before, buf = buf.split(marker, 1)
    return before

def send(data):
    while data:
        data = data[os.write(fd, data):]

try:
    receive(b"fixture> ")
    send(cfg["line"].encode())
    receive(start)
    receive(ack + b"0\x1f")
    if cfg.get("secret") and termios.tcgetattr(fd)[3] & (termios.ECHO | termios.ECHONL):
        raise RuntimeError("echo enabled before secret upload")
    for i, chunk in enumerate(cfg["chunks"], 1):
        send(str(i).encode() + b":" + chunk.encode() + b"\r")
        echoed = receive(ack + str(i).encode() + b"\x1f")
        if cfg.get("secret") and echoed:
            raise RuntimeError("unexpected output during secret upload")
    send(nonce + b"-end\r")
    out = receive(exit_marker)
    exit_code = int(receive(b"\x1f"))
    if exit_code != cfg["exit"]:
        raise RuntimeError("receiver exit status did not match: %d" % exit_code)
    if b"spilo-mock-private" in out or b"fake psql stderr" in out:
        raise RuntimeError("Terminal exposed password or psql stderr")
    if cfg.get("secret"):
        if out != cfg["expected"].encode(): raise RuntimeError("unexpected secret receiver output")
    elif exit_code == 0 and out != b"count\n1\n":
        raise RuntimeError("unexpected successful output from psql stub")
finally:
    os.close(fd)
    try:
        os.kill(pid, signal.SIGKILL)
    except ProcessLookupError:
        pass
    os.waitpid(pid, 0)
`

const psqlPTYFixture = `
import base64, os, pathlib, re, sys
required = {"-X", "-w", "--csv", "--single-transaction", "--set=ON_ERROR_STOP=on",
            "--host=/var/run/postgresql", "--username=postgres", "--dbname=catalog",
            "--command=SET standard_conforming_strings = on"}
assert required.issubset(sys.argv)
assert "PGHOSTADDR" not in os.environ and "PGSERVICE" not in os.environ
assert os.getenv("PGPASSWORD") == "spilo-mock-private"
query = pathlib.Path(next(arg[7:] for arg in sys.argv if arg.startswith("--file="))).read_bytes()
match = re.fullmatch(rb"SELECT pg_catalog.convert_from\(pg_catalog.decode\('([A-Za-z0-9+/=]+)', 'base64'\), 'UTF8'\)\n\\gexec\n", query)
assert match and base64.b64decode(match[1], validate=True) == pathlib.Path("expected.sql").read_bytes()
with pathlib.Path("psql-ran").open("x") as marker:
    marker.write("once")
sys.stderr.write("fake psql stderr spilo-mock-private\n")
sys.stdout.write("count\n1\n")
`
