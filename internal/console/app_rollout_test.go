package console

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const rolloutURL = "jdbc:postgresql://$(POSTGRES_HOST):$(POSTGRES_PORT)/catalog?password=hidden&x='$(secret)'"

func rolloutFixture() Object {
	labels := Object{appNameLabel: "demo"}
	pod := Object{
		"containers": []Object{{"name": "sidecar", "image": "proxy:1"}, {"name": "server", "image": "api:1", "command": []string{"sh", "-c", "hidden"}, "args": []string{"hidden"},
			"env":          []Object{{"name": "KEEP", "value": "hidden"}, {"name": datasource, "value": rolloutURL}},
			"volumeMounts": []Object{{"name": assetsVolume, "mountPath": "/assets"}, {"name": "data", "mountPath": "/data"}}}},
		"initContainers": []Object{{"name": "seed", "image": "seed:1"}},
		"volumes":        []Object{{"name": assetsVolume, "emptyDir": Object{}}, {"name": "data", "persistentVolumeClaim": Object{"claimName": "hidden"}}},
	}
	return obj(clone(Object{"kind": "Deployment", "metadata": Object{"name": "demo", "namespace": "ns-demo", "uid": "u", "resourceVersion": "7", "labels": Object{ManagerLabel: "demo"}},
		"spec": Object{"replicas": 0, "selector": Object{"matchLabels": labels}, "template": Object{"metadata": Object{"labels": labels}, "spec": pod}}}))
}

const rolloutInput = `{"uid":"u","resourceVersion":"7","replicas":2,"containers":[{"name":"server","image":"api:2"}],"initContainers":[{"name":"seed","image":"seed:2"}],"database":{"container":"server","name":"catalog_copy"},"assetsImage":"web:2"}`

func rolloutList(items ...Object) Object {
	if items == nil {
		items = []Object{}
	}
	return obj(clone(Object{"kind": "List", "items": items}))
}

// Decode Terminal frames as data only. Never invoke a shell or a cluster client.
func mockRollout(t *testing.T, respond func(int, string) (string, int)) (*Session, *atomic.Int32) {
	return mockRolloutUpload(t, respond, nil)
}

func mockRolloutUpload(t *testing.T, respond func(int, string) (string, int), upload func(context.Context, *websocket.Conn, int, string)) (*Session, *atomic.Int32) {
	t.Helper()
	auth := base64.StdEncoding.EncodeToString([]byte("test:synthetic"))
	calls := new(atomic.Int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.RequestURI() {
		case "POST /api/apply":
			_ = json.NewEncoder(w).Encode(Object{"code": 200, "data": "http://" + r.Host + "/?authorization=" + url.QueryEscape(auth)})
		case "GET /ws":
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"tty"}})
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.CloseNow()
			ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
			defer cancel()
			_, hello, err := conn.Read(ctx)
			if err != nil || !strings.Contains(string(hello), auth) {
				t.Error("missing hello")
				return
			}
			if err := conn.Write(ctx, websocket.MessageBinary, []byte("0prompt")); err != nil {
				t.Error(err)
				return
			}
			_, frame, err := conn.Read(ctx)
			if err == nil && upload != nil && strings.HasPrefix(string(frame), "0 exec sh -c ") {
				upload(ctx, conn, int(calls.Add(1)), string(frame))
				return
			}
			fields := strings.Split(string(frame), "'")
			if err != nil || len(fields) != 5 || len(frame) > 3800 {
				t.Error("unexpected terminal frame")
				return
			}
			b, err := base64.StdEncoding.DecodeString(fields[3])
			nonce := regexp.MustCompile(`cli-[a-f0-9]{24}`).FindString(string(b))
			if err != nil || nonce == "" {
				t.Error("bad script envelope")
				return
			}
			output, code := respond(int(calls.Add(1)), string(b))
			if code < 0 {
				return
			}
			frame = []byte(fmt.Sprintf("0\x1e%s-start\x1f%s\x1e%s-exit:%d\x1f", nonce, output, nonce, code))
			if err := conn.Write(ctx, websocket.MessageBinary, frame); err != nil {
				t.Error(err)
			}
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	tr := NewTransport()
	tr.LocalTest = true
	return &Session{HTTP: tr, Profile: Profile{URL: srv.URL, LocalTest: true}, Namespace: "ns-demo", kubeconfig: "synthetic", providers: map[string]string{"terminal": srv.URL}}, calls
}

func rolloutJSON(rows ...Object) string {
	var b strings.Builder
	for _, r := range rows {
		_ = json.NewEncoder(&b).Encode(r)
	}
	return b.String()
}

func TestAppRolloutTerminal(t *testing.T) {
	for _, mode := range []string{"inspect", "default", "dry", "execute", "hpa", "stale", "active", "malformed", "rejected", "drift", "lost", "wrongUID", "unchangedVersion", "extraOutput"} {
		t.Run(mode, func(t *testing.T) {
			w := rolloutFixture()
			hpas, pods := rolloutList(), rolloutList()
			if mode == "hpa" {
				hpas = rolloutList(Object{"kind": "HorizontalPodAutoscaler", "metadata": Object{"name": "different", "namespace": "ns-demo"}, "spec": Object{"scaleTargetRef": Object{"name": "demo", "kind": "Deployment"}}})
			}
			if mode == "active" || mode == "inspect" {
				pods = rolloutList(Object{"kind": "Pod", "metadata": Object{"namespace": "ns-demo", "name": "demo-1", "labels": Object{appNameLabel: "demo"}, "deletionTimestamp": "now"}, "status": Object{"phase": "Failed", "containerStatuses": []Object{{"name": "server", "lastState": Object{"terminated": Object{"exitCode": 1, "message": "hidden"}}}}}})
			}
			if mode == "stale" {
				obj(w["metadata"])["resourceVersion"] = "8"
			}
			var plan Object
			if err := json.Unmarshal([]byte(rolloutInput), &plan); err != nil {
				t.Fatal(err)
			}
			s, calls := mockRollout(t, func(i int, script string) (string, int) {
				if i == 1 {
					const read = "kubectl -n ns-demo get deployment.apps demo -o json && kubectl -n ns-demo get hpa -o json && kubectl -n ns-demo get pods -l app=demo -o json && kubectl -n ns-demo get pods -l app.kubernetes.io/name=demo -o json"
					if !strings.Contains(script, "\n"+read+"\ncode=") {
						t.Error("unexpected read commands")
					}
					if mode == "malformed" {
						return "hidden", 0
					}
					return rolloutJSON(w, hpas, rolloutList(), pods), 0
				}
				cmd := "kubectl -n ns-demo patch deployment.apps demo --type=json --patch-file=/dev/stdin -o json"
				if i == 2 {
					cmd += " --dry-run=server"
				}
				_, tail, ok := strings.Cut(script, "\n"+cmd+" <<'ROLLOUT_JSON'\n")
				raw, _, end := strings.Cut(tail, "\nROLLOUT_JSON\ncode=")
				var patch []Object
				if !ok || !end || json.Unmarshal([]byte(raw), &patch) != nil || len(patch) != 7 {
					t.Error("unexpected patch envelope")
					return "", 1
				}
				paths := []string{"/metadata/uid", "/metadata/resourceVersion", "/spec/replicas", podPath + "containers/1/image", podPath + "initContainers/0/image", podPath + "containers/1/env/1/value", podPath + "initContainers/-"}
				values := []any{"u", "7", 2, "api:2", "seed:2", strings.Replace(rolloutURL, "/catalog?", "/catalog_copy?", 1), Object{"name": assetsInit, "image": "web:2", "command": []string{"cp", "-R", "/usr/share/nginx/html/assets/.", "/compatible-web-assets/"}, "volumeMounts": []Object{{"name": assetsVolume, "mountPath": "/compatible-web-assets"}}, "resources": Object{}, "terminationMessagePath": "/dev/termination-log", "terminationMessagePolicy": "File", "imagePullPolicy": "IfNotPresent"}}
				for j, op := range patch {
					want := []string{"test", "test", "replace", "replace", "replace", "replace", "add"}[j]
					if !sameJSON(op, Object{"op": want, "path": paths[j], "value": values[j]}) {
						t.Errorf("unexpected operation %d", j)
					}
				}
				if mode == "rejected" {
					return "hidden", 1
				}
				if mode == "extraOutput" {
					return rolloutJSON(w) + "hidden", 0
				}
				if mode == "lost" && i == 3 {
					return "", -1
				}
				result := obj(clone(w))
				_, spec, err := rolloutPlan(w, plan)
				if err != nil {
					t.Error(err)
					return "", 1
				}
				result["spec"] = spec
				if mode == "drift" {
					spec["replicas"] = 1
				}
				if i == 3 && mode != "unchangedVersion" {
					obj(result["metadata"])["resourceVersion"] = "8"
				}
				if mode == "wrongUID" && i == 3 {
					obj(result["metadata"])["uid"] = "replacement"
				}
				return rolloutJSON(result), 0
			})
			args := []string{"app", "rollout", "demo"}
			if mode != "inspect" {
				args = append(args, "--file", "-")
			}
			expected := 3
			switch mode {
			case "inspect":
				expected = 1
			case "default":
				expected = 2
			case "dry":
				args = append(args, "--dry-run")
				expected = 2
			default:
				args = append(args, "--execute")
			}
			o, pos, err := parse(args)
			if err != nil || commandShape(pos) != nil {
				t.Fatal("invalid CLI shape")
			}
			out, err := s.appRollout("demo", o, strings.NewReader(rolloutInput))
			switch mode {
			case "inspect", "default", "dry", "execute":
				if err != nil || out["executed"] != (mode == "execute") {
					t.Fatalf("unexpected result: %v", err)
				}
				if mode == "inspect" {
					summary := rolloutJSON(out)
					for _, part := range []string{`"database":"catalog"`, `"type":"emptyDir"`, `"type":"persistentVolumeClaim"`, `"terminating":true`, `"exitCode":1`, `"podsGone":false`} {
						if !strings.Contains(summary, part) {
							t.Errorf("missing %s", part)
						}
					}
				} else if out["serverDryRun"] != true {
					t.Error("missing server preview")
				}
			case "hpa", "stale", "active", "malformed":
				expected = 1
			case "drift", "rejected", "extraOutput":
				expected = 2
			default:
				if err == nil || err.(*Failure).Code != "WRITE_UNVERIFIED" {
					t.Error("expected uncertain write")
				}
			}
			if mode != "inspect" && mode != "default" && mode != "dry" && mode != "execute" && err == nil {
				t.Error("unexpected success")
			}
			if calls.Load() != int32(expected) {
				t.Errorf("got %d commands, expected %d", calls.Load(), expected)
			}
			printed := rolloutJSON(out) + fmt.Sprint(err)
			for _, secret := range []string{"hidden", "jdbc:", "POSTGRES_HOST", "$(secret)"} {
				if strings.Contains(printed, secret) {
					t.Error("sensitive output")
				}
			}
		})
	}
}

func TestAppRolloutRejectUnsafePlan(t *testing.T) {
	for _, field := range []string{
		`"replicas":3`, `"replicas":-1`, `"replicas":1.5`, `"replicas":"0"`, `"replicas":null`,
		`"patch":[]`, `"yaml":"apiVersion"`, `"command":"sh"`, `"annotations":{}`, `"volumes":[]`,
		`"containers":[]`, `"containers":[{"name":"server","env":[]}]`,
		`"containers":[{"name":"server","image":"a:1","args":[]}]`,
		`"containers":[{"name":"server","image":"a:1"},{"name":"server","image":"a:2"}]`,
		`"initContainers":[{"name":"server","image":"a:2"}]`,
		`"containers":[{"name":"missing","image":"a:2"}]`,
		`"containers":[{"name":"server","image":"a:1;id"}]`,
		`"database":{"container":"server","name":"new?host=bad"}`,
		`"database":{"container":"server","name":"new","value":"hidden"}`,
		`"database":{"container":"seed","name":"new"}`,
		`"assetsImage":"untagged"`, `"assetsImage":"a:1$(whoami)"`, `"assetsImage":{"command":"cp"}`,
	} {
		var plan Object
		if err := json.Unmarshal([]byte(`{"uid":"u","resourceVersion":"7",`+field+`}`), &plan); err != nil {
			t.Fatal(err)
		}
		if _, _, err := rolloutPlan(rolloutFixture(), plan); err == nil {
			t.Errorf("accepted %s", field)
		}
	}
	for _, scenario := range []string{"uid", "missingVersion", "missingVolume", "pvc", "mixedVolume", "duplicateVolume", "duplicateInit", "missingEnv", "duplicateEnv", "reference", "wrongScheme", "ambiguous", "noChange"} {
		t.Run(scenario, func(t *testing.T) {
			w := rolloutFixture()
			var plan Object
			if err := json.Unmarshal([]byte(rolloutInput), &plan); err != nil {
				t.Fatal(err)
			}
			pod := obj(at(w, "spec", "template", "spec"))
			c := obj(arr(pod["containers"])[1])
			env := obj(arr(c["env"])[1])
			volume := obj(arr(pod["volumes"])[0])
			switch scenario {
			case "uid":
				plan["uid"] = "another"
			case "missingVersion":
				delete(plan, "resourceVersion")
			case "missingVolume":
				delete(pod, "volumes")
			case "pvc", "mixedVolume":
				if scenario == "pvc" {
					delete(volume, "emptyDir")
				}
				volume["persistentVolumeClaim"] = Object{"claimName": "data"}
			case "duplicateVolume":
				pod["volumes"] = append(arr(pod["volumes"]), volume)
			case "duplicateInit":
				pod["initContainers"] = append(arr(pod["initContainers"]), Object{"name": assetsInit})
			case "missingEnv":
				delete(c, "env")
			case "duplicateEnv":
				c["env"] = append(arr(c["env"]), env)
			case "reference":
				env["valueFrom"] = Object{"secretKeyRef": Object{}}
			case "wrongScheme":
				env["value"] = "jdbc:mysql://db/catalog"
			case "ambiguous":
				pod["containers"] = append(arr(pod["containers"]), c)
			case "noChange":
				plan = Object{"uid": "u", "resourceVersion": "7", "replicas": 0}
			}
			if _, _, err := rolloutPlan(w, plan); err == nil {
				t.Fatal("unsafe or empty edit accepted")
			}
		})
	}
}

func TestAppRolloutPreservation(t *testing.T) {
	w := rolloutFixture()
	spec := obj(w["spec"])
	spec["replicas"] = 1
	pod := obj(at(spec, "template", "spec"))
	delete(pod, "initContainers")
	original := clone(w)
	patch, expected, err := rolloutPlan(w, Object{"uid": "u", "resourceVersion": "7", "assetsImage": "registry.test:5000/project/web:2", "replicas": 0})
	if err != nil {
		t.Fatal(err)
	}
	if len(patch) != 4 || patch[3]["path"] != podPath+"initContainers" || !sameJSON(original, w) {
		t.Fatal("incorrect add or input mutated")
	}
	delete(obj(at(expected, "template", "spec")), "initContainers")
	expected["replicas"] = 1
	if !sameJSON(expected, spec) {
		t.Fatal("unexpected change outside approved fields")
	}
	spec["replicas"] = 2
	if _, _, err := rolloutPlan(w, Object{"uid": "u", "resourceVersion": "7", "replicas": 1}); err != nil {
		t.Fatal(err)
	}
}

func TestAppRolloutInventory(t *testing.T) {
	w := rolloutFixture()
	labels := Object{"app": "demo"}
	obj(at(w, "spec", "selector"))["matchLabels"] = labels
	obj(at(w, "spec", "template", "metadata"))["labels"] = labels
	empty := rolloutList()
	out, err := rolloutSummary(w, empty, empty, empty)
	if err != nil || out["podsGone"] != true || out["podSelector"] != "app=demo" {
		t.Fatal("legacy selector")
	}
	labels["app"] = "other"
	obj(w["spec"])["paused"] = true
	out, err = rolloutSummary(w, empty, empty, empty)
	if err != nil || out["podsGone"] != false || out["scalingRisk"] != true {
		t.Fatal("unverified selector or paused deployment")
	}
	for _, bad := range []Object{nil, {"kind": "PodList", "items": []any{}}, {"kind": "List", "metadata": Object{"continue": "next"}, "items": []any{}}, rolloutList(Object{"metadata": Object{"namespace": "other"}}), rolloutList(Object{"metadata": Object{"namespace": "ns-demo"}})} {
		if _, err := rolloutSummary(w, bad, empty, empty); err == nil {
			t.Fatal("accepted incomplete HPA response")
		}
	}
}

func TestAppRolloutRejectBeforeTerminal(t *testing.T) {
	s := Session{Namespace: "ns-demo"}
	for _, args := range [][]string{{"--execute"}, {"--dry-run"}, {"--file", "-", "--execute", "--dry-run"}, {"--file", "-", "--image", "api:2"}, {"--replicas", "0"}, {"--timeout", "0"}} {
		o, _, err := parse(append([]string{"app", "rollout", "demo"}, args...))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.appRollout("demo", o, strings.NewReader(rolloutInput)); err == nil || err.(*Failure).Code != "INPUT" {
			t.Error(args)
		}
	}
	if _, err := s.rolloutTerminal(context.Background(), "demo;id", nil, false); err == nil {
		t.Error("invalid target")
	}
	if _, err := s.rolloutTerminal(context.Background(), "demo", []Object{{"value": strings.Repeat("x", 4000)}}, true); err == nil || err.(*Failure).Code != "INPUT" {
		t.Error("oversize frame")
	}
}
