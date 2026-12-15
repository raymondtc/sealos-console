package console

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/coder/websocket"
)

func filePlan() Object {
	return obj(clone(Object{"uid": "u", "resourceVersion": "7", "container": "server", "secretName": "api-key", "key": "key.json", "mountPath": "/run/keys/key.json", "env": "KEY_FILE", "containers": []Object{{"name": "server", "image": "api:2"}}, "initContainers": []Object{{"name": "seed", "image": "seed:2"}}}))
}

func TestAppSecretFilePlan(t *testing.T) {
	w, p := rolloutFixture(), filePlan()
	patch, spec, err := secretFilePlan(w, p)
	if err != nil || len(patch) != 7 || !sameJSON(w, rolloutFixture()) {
		t.Fatal("plan failed or mutated source")
	}
	pod := obj(at(spec, "template", "spec"))
	if !sameJSON(pod["initContainers"], p["initContainers"]) || !sameJSON(arr(pod["containers"])[0], Object{"name": "sidecar", "image": "proxy:1"}) {
		t.Fatal("unexpected init or sidecar change")
	}
	for i, op := range patch {
		if op["op"] != []string{"test", "test", "replace", "replace", "add", "add", "add"}[i] || op["path"] != []string{"/metadata/uid", "/metadata/resourceVersion", podPath + "containers/1/image", podPath + "initContainers/0/image", podPath + "volumes/-", podPath + "containers/1/volumeMounts/-", podPath + "containers/1/env/-"}[i] {
			t.Fatal("unexpected patch")
		}
	}
	if !sameJSON(patch[5]["value"], Object{"name": "api-key", "readOnly": true, "mountPath": p["mountPath"], "subPath": "key.json"}) || !sameJSON(patch[6]["value"], Object{"name": "KEY_FILE", "value": p["mountPath"]}) || !sameJSON(patch[4]["value"], Object{"name": "api-key", "secret": Object{"secretName": "api-key", "items": []Object{{"key": "key.json", "path": "key.json"}}, "defaultMode": 0444}}) {
		t.Fatal("invalid single file projection")
	}
	for field, bad := range map[string]string{"uid": "other", "resourceVersion": "9", "container": "seed", "key": "../x", "secretName": "data", "mountPath": "/data/config", "env": "KEEP", "database": "hidden", "extra": "hidden"} {
		q := filePlan()
		q[field] = bad
		if _, _, err := secretFilePlan(w, q); err == nil {
			t.Errorf("accepted invalid %s", field)
		}
	}
	delete(p, "containers")
	delete(p, "initContainers")
	p["container"] = "sidecar"
	if patch, _, err := secretFilePlan(w, p); err != nil || len(patch) != 5 || patch[4]["path"] != podPath+"containers/0/env" {
		t.Fatal("missing-array case")
	}
	init := obj(arr(at(w, "spec", "template", "spec", "initContainers"))[0])
	init["envFrom"] = []any{Object{"secretRef": Object{"name": "api-key", "optional": true}}}
	if _, _, err := secretFilePlan(w, p); err == nil {
		t.Fatal("accepted existing init reference")
	}
}

func TestAppSecretFilePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes")
	}
	f := filepath.Join(t.TempDir(), "fixture")
	if os.WriteFile(f, []byte("sample"), 0600) != nil || os.Symlink(f, f+"link") != nil {
		t.Fatal("fixture")
	}
	if _, err := readSecretFile(f + "link"); err == nil {
		t.Fatal("accepted symlink")
	}
	for _, mode := range []os.FileMode{0644, 0400, 0700, 0600} {
		if err := os.Chmod(f, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := readSecretFile(f); (err == nil) != (mode == 0600) {
			t.Fatal("wrong permission check")
		}
	}
}

func TestAppSecretFilePTY(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix PTY")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required")
	}
	dir := t.TempDir()
	stub := `#!/bin/sh
exec "$TEST_PYTHON" -c '
import json,base64,sys,os
a=sys.argv[1:]
assert a[:2]==["-n","ns-demo"]
data=base64.b64encode(b"synthetic!"*600).decode()
assert data not in str(a)
if "--ignore-not-found" in a:
    assert a[2:]==["get","secret","api-key","--ignore-not-found","-o","name"]
    if os.environ["MODE"] in ["retry","mismatch"]: print("secret/api-key")
    sys.exit(0)
assert "go-template=" in str(a) and "sealos-console.io/secret-file" in str(a)
if a[2]=="create":
    assert a[3:5]==["-f","-"] and ("--dry-run=server" in a)==(os.environ["MODE"]=="preview")
    obj=json.load(sys.stdin)
    assert obj["immutable"] and obj["data"]=={"key.json":data} and obj["type"]=="Opaque"
    assert "annotations" not in obj["metadata"]
else:
    assert a[2:5]==["get","secret","api-key"]
print(data,file=sys.stderr)
print(data if os.environ["MODE"]!="mismatch" else "wrong")
' "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"preview", "create", "retry", "existing", "mismatch", "corrupt"} {
		t.Run(mode, func(t *testing.T) {
			action, expected, code := mode, mode, 0
			if mode == "retry" {
				action, expected = "preview", "existing"
			}
			if mode == "mismatch" || mode == "corrupt" {
				action, expected, code = "preview", "", 1
			}
			data := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("synthetic!"), 600))
			payload := fmt.Sprintf("%x:", sha256.Sum256([]byte(data))) + data
			if mode == "corrupt" {
				payload = payload[:100] + "!" + payload[101:]
			}
			var chunks []string
			for len(payload) > 0 {
				n := min(len(payload), terminalUploadChunk)
				chunks = append(chunks, payload[:n])
				payload = payload[n:]
			}
			nonce := "cli-0123456789abcdef01234567"
			line := secretCommand(nonce, "ns-demo", "api-key", "key.json", strings.Repeat("a", 48), action, len(chunks))
			if len(line) > 3800 || strings.Contains(line, data[:32]) {
				t.Fatal("invalid receiver envelope")
			}
			cfg, _ := json.Marshal(Object{"nonce": nonce, "line": line[1:], "chunks": chunks, "exit": code, "secret": true, "expected": expected})
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, python, "-c", uploadPTYHarness)
			cmd.Dir = dir
			cmd.Stdin = bytes.NewReader(cfg)
			cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin:/sbin", "TEST_PYTHON=" + python, "MODE=" + mode}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("mock PTY failed %v %s", err, out)
			}
		})
	}
}

func TestAppSecretFileTerminal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes")
	}
	input := strings.Repeat("SYNTHETIC-CONTENT\x00\n", 360)
	filename := filepath.Join(t.TempDir(), "input")
	if err := os.WriteFile(filename, []byte(input), 0600); err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(input))
	payload := fmt.Sprintf("%x:", sha256.Sum256([]byte(encoded))) + encoded
	for mode, count := range map[string]int{"preview": 3, "execute": 5, "retry": 5, "stale": 1, "mismatch": 2, "noAck": 2, "echo": 2, "drift": 3, "lost": 4, "badVersion": 5} {
		t.Run(mode, func(t *testing.T) {
			w, p := rolloutFixture(), filePlan()
			patch, spec, err := secretFilePlan(w, p)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "stale" {
				p["uid"] = "changed"
			}
			args := []string{"app", "secret-file", "demo", "--file", "-", "--secret-file", filename}
			if mode != "preview" {
				args = append(args, "--execute")
			}
			o, pos, err := parse(args)
			if err != nil || commandShape(pos) != nil {
				t.Fatal("CLI contract")
			}
			s, calls := mockRolloutUpload(t, func(i int, script string) (string, int) {
				if strings.Contains(script, "SYNTHETIC") || strings.Contains(script, encoded[:32]) {
					t.Error("file in command")
				}
				if i == 1 {
					return rolloutJSON(w, rolloutList(), rolloutList(), rolloutList()), 0
				}
				if i != 3 && i != 5 || strings.Contains(script, "--dry-run=server") != (i == 3) {
					t.Error("unexpected patch order")
				}
				raw, _ := json.Marshal(patch)
				if !strings.Contains(script, string(raw)) {
					t.Error("unexpected patch")
				}
				actual := obj(clone(w))
				if mode != "drift" {
					actual["spec"] = spec
				}
				if i == 5 && mode != "badVersion" {
					obj(actual["metadata"])["resourceVersion"] = "8"
				}
				return rolloutJSON(actual), 0
			}, func(ctx context.Context, c *websocket.Conn, i int, line string) {
				nonce := regexp.MustCompile(`cli-[a-f0-9]{24}`).FindString(line)
				action := "preview"
				if i == 4 {
					action = "create"
					if mode == "retry" {
						action = "existing"
					}
				} else if i != 2 {
					t.Error("unexpected secret request")
				}
				if nonce == "" || !strings.Contains(line, " "+action+" ") || strings.Contains(line, "SYNTHETIC") || strings.Contains(line, encoded[:32]) || strings.Contains(line, payload[:64]) {
					t.Error("unsafe command")
					return
				}
				send := func(data string) {
					if err := c.Write(ctx, websocket.MessageBinary, []byte("0"+data)); err != nil {
						t.Error("mock socket write")
					}
				}
				send("\x1e" + nonce + "-start\x1f")
				if mode == "echo" {
					send("echo\x1e" + nonce + "-ack:0\x1f")
					return
				}
				if mode == "noAck" {
					send("\x1e" + nonce + "-exit:0\x1f")
					return
				}
				rest := payload
				for n := 0; ; n++ {
					send(fmt.Sprintf("\x1e%s-ack:%d\x1f", nonce, n))
					_, frame, err := c.Read(ctx)
					if err != nil {
						t.Error("missing upload frame")
						return
					}
					if rest == "" {
						if string(frame) != "0"+nonce+"-end\r" {
							t.Error("bad end")
						}
						break
					}
					size := min(len(rest), terminalUploadChunk)
					if string(frame) != fmt.Sprintf("0%d:%s\r", n+1, rest[:size]) {
						t.Error("bad upload")
					}
					rest = rest[size:]
				}
				if i == 4 && mode == "lost" {
					return
				}
				if mode == "retry" {
					action = "existing"
				}
				if mode == "mismatch" {
					action = encoded
				}
				send(action + "\x1e" + nonce + "-exit:0\x1f")
			})
			result, err := s.appSecretFile("demo", o, strings.NewReader(rolloutJSON(p)))
			ok := mode == "preview" || mode == "execute" || mode == "retry"
			if ok != (err == nil) || int(calls.Load()) != count {
				t.Fatalf("unexpected result or call count %d", calls.Load())
			}
			if ok && (result["secretExisted"] != (mode == "retry") || result["executed"] != o.execute || result["serverDryRun"] != true) {
				t.Fatal("incorrect summary")
			}
			output := rolloutJSON(result) + fmt.Sprint(err)
			for _, value := range []string{encoded[:32], "SYNTHETIC", filename, "hidden", payload[:64]} {
				if strings.Contains(output, value) {
					t.Error("sensitive output")
				}
			}
		})
	}
}

// Exercise the exact Go template passed to the mock kubectl printer.
func TestAppSecretFilePrinter(t *testing.T) {
	_, tail, _ := strings.Cut(secretReceiver, "template='")
	src, _, _ := strings.Cut(tail, "'\n")
	src = strings.NewReplacer("'$name'", "api-key", "'$ns'", "ns-demo", "'$plan'", "abc", "'$key'", "key.json").Replace(src)
	tmpl, err := template.New("check").Parse(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"valid", "annotations", "ownerReferences", "deletionTimestamp", "name", "namespace", "labels", "immutable", "type", "extra", "key"} {
		meta := Object{"name": "api-key", "namespace": "ns-demo", "labels": Object{"sealos-console.io/secret-file": "abc"}}
		data := Object{"key.json": "sample"}
		obj := Object{"metadata": meta, "kind": "Secret", "immutable": true, "type": "Opaque", "data": data}
		switch mode {
		case "valid":
		case "labels":
			meta["labels"] = Object{"sealos-console.io/secret-file": "another"}
		case "immutable":
			obj["immutable"] = false
		case "type":
			obj["type"] = "other"
		case "extra":
			data["other"] = "extra"
		case "key":
			obj["data"] = Object{"other": "sample"}
		default:
			meta[mode] = "other"
		}
		var out bytes.Buffer
		if err := tmpl.Execute(&out, obj); err != nil {
			t.Fatal(err)
		}
		if (out.String() == "sample") != (mode == "valid") {
			t.Errorf("unexpected printer result for %s", mode)
		}
	}
}
