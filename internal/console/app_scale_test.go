package console

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestAppScaleCLI(t *testing.T) {
	base, _ := localServer(t, "none")
	t.Setenv("SEALOS_CONSOLE_CONFIG_DIR", t.TempDir())
	call := func(input string, expected int, args ...string) Object {
		t.Helper()
		var out, stderr bytes.Buffer
		code := Run(append([]string{"--profile", "mock"}, args...), strings.NewReader(input), &out, &stderr, "test")
		if code != expected {
			t.Fatalf("exit %d, want %d: %s", code, expected, stderr.String())
		}
		raw := out.String() + stderr.String()
		if strings.Contains(raw, "SIMULATED_PRIVATE_VALUE") {
			t.Fatal("inspection exposed private values")
		}
		var result Object
		if err := json.Unmarshal([]byte(raw), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	call("demo\n", 0, "auth", "login", "--url", base, "--username", "demo", "--password-stdin", "--local-test", "--workspace", "ns-demo")
	before := call("", 0, "app", "inspect", "worker")
	if len(arr(before["initContainers"])) != 1 || len(arr(at(arr(before["containers"])[0], "volumeMounts"))) != 1 ||
		at(before, "hpa", "sameNamePresent") != false {
		t.Fatal("inspection omitted init containers, volume mounts or HPA state")
	}
	version := str(before["resourceVersion"])
	preview := call("", 0, "app", "scale", "worker", "--replicas", "0")
	if preview["executed"] != false || preview["resourceVersion"] != version {
		t.Fatal("preview did not preserve the source version")
	}
	stale := call("", 1, "app", "scale", "worker", "--replicas", "0", "--resource-version", "stale", "--execute")
	if at(stale, "error", "code") != "CONFLICT" {
		t.Fatal("stale resource version was accepted")
	}
	stopped := call("", 0, "app", "scale", "worker", "--replicas", "0", "--resource-version", version, "--execute", "--wait", "1")
	if stopped["state"] != "stopped" || stopped["remainingPods"] != float64(0) || stopped["simulation"] != true {
		t.Fatal("scale did not wait for Pod inventory to drain")
	}
	up := call("", 0, "app", "scale", "worker", "--replicas", "2", "--resource-version", str(stopped["resourceVersion"]), "--execute", "--wait")
	if up["state"] != "ready" {
		t.Fatal("scale up did not verify readiness")
	}
	after := call("", 0, "app", "inspect", "worker")
	if before["uid"] != after["uid"] || !sameJSON(before["containers"], after["containers"]) || !sameJSON(before["initContainers"], after["initContainers"]) {
		t.Fatal("scale changed the Deployment or its container configuration")
	}
}

func TestAppScaleFailsClosed(t *testing.T) {
	provider := scaleProvider(func(_ string, method, path string, _ any, _ bool) (any, error) {
		if method != "GET" || path != "/api/v1alpha/getAppByAppName?appName=worker" {
			t.Fatalf("unexpected request: %s %s", method, path)
		}
		return []any{Object{"kind": "Deployment", "metadata": Object{"name": "worker", "namespace": "ns-demo",
			"uid": "worker-uid", "resourceVersion": "1", "labels": Object{ManagerLabel: "worker"}}},
			Object{"kind": "HorizontalPodAutoscaler", "metadata": Object{"name": "worker", "namespace": "ns-demo"},
				"spec": Object{"minReplicas": 1, "maxReplicas": 3, "scaleTargetRef": Object{"kind": "Deployment", "name": "worker"}}}}, nil
	})
	ops := Operations{Session: provider, Namespace: "ns-demo"}
	flags := options{replicas: 1, resourceVersion: "1", execute: true}
	inspected, err := ops.inspectDeployment("worker")
	if err != nil || at(inspected, "hpa", "sameNamePresent") != true {
		t.Fatal("inspection did not detect the HPA")
	}
	if _, err := ops.scaleDeployment("worker", flags, true, 0); err == nil || publicFailure(err).Code != "HPA_RISK" {
		t.Fatal("scale did not reject the HPA")
	}
	if _, err := ops.scaleDeployment("worker", flags, false, 0); err == nil || publicFailure(err).Code != "UNSUPPORTED" {
		t.Fatal("scale did not block live execution")
	}
}

func TestAppScaleZeroDoesNotClaimSuccessEarly(t *testing.T) {
	for _, test := range []struct {
		name, errorCode string
		podsRemain      bool
		hpaAfterDrain   bool
		malformedStatus bool
	}{
		{name: "terminating pod remains in inventory", podsRemain: true, errorCode: "WAIT_TIMEOUT"},
		{name: "HPA races with final empty inventory", hpaAfterDrain: true, errorCode: "HPA_RISK"},
		{name: "malformed replica count cannot establish scale to zero", malformedStatus: true, errorCode: "WAIT_TIMEOUT"},
	} {
		t.Run(test.name, func(t *testing.T) {
			writes, podReads := 0, 0
			makeApp := func() Object {
				rv, generation, replicas := "1", float64(1), float64(1)
				if writes > 0 {
					rv, generation, replicas = "2", 2, 0
				}
				status := Object{"observedGeneration": generation, "replicas": replicas}
				if writes > 0 && test.malformedStatus {
					status["replicas"] = "unknown"
				}
				return Object{"kind": "Deployment", "metadata": Object{"name": "worker", "namespace": "ns-demo", "uid": "worker-uid",
					"resourceVersion": rv, "generation": generation, "labels": Object{ManagerLabel: "worker"}},
					"spec": Object{"replicas": replicas, "selector": Object{"matchLabels": Object{"app": "worker"}},
						"template": Object{"metadata": Object{"labels": Object{"app": "worker"}}}},
					"status": status}
			}
			provider := scaleProvider(func(_ string, method, path string, body any, _ bool) (any, error) {
				switch method + " " + path {
				case "GET /api/v1alpha/getAppByAppName?appName=worker":
					detail := []any{makeApp()}
					if test.hpaAfterDrain && podReads > 0 {
						detail = append(detail, Object{"kind": "HorizontalPodAutoscaler",
							"metadata": Object{"name": "worker", "namespace": "ns-demo"}})
					}
					return detail, nil
				case "POST /api/updateApp":
					expected := Object{"appName": "worker", "patch": []Object{{"type": "patch", "kind": "Deployment",
						"value": Object{"metadata": Object{"name": "worker", "namespace": "ns-demo", "resourceVersion": "1"},
							"spec": Object{"replicas": 0}}}}}
					if !sameJSON(expected, body) {
						t.Fatalf("unexpected scale patch: %v", body)
					}
					writes++
					return nil, nil
				case "GET /api/getApps":
					return []any{makeApp()}, nil
				case "GET /api/getAppPodsByAppName?name=worker":
					podReads++
					if test.podsRemain {
						return []any{Object{"metadata": Object{"name": "worker-pod", "namespace": "ns-demo",
							"deletionTimestamp": "2026-12-14T00:00:00Z"}}}, nil
					}
					return []any{}, nil
				default:
					t.Fatalf("unexpected provider request %s %s", method, path)
					return nil, nil
				}
			})
			ops := Operations{Session: provider, Namespace: "ns-demo"}
			_, err := ops.scaleDeployment("worker", options{replicas: 0, resourceVersion: "1", execute: true}, true, 5*time.Millisecond)
			if err == nil || publicFailure(err).Code != test.errorCode || writes != 1 {
				t.Fatalf("unexpected scale outcome: %v with %d writes", err, writes)
			}
			if !test.malformedStatus && podReads == 0 || test.malformedStatus && podReads != 0 {
				t.Fatal("scale used the Pod list at the wrong point")
			}
		})
	}
}

func TestAppInspectProjectsOnlyReferenceMetadata(t *testing.T) {
	containers := []any{Object{"name": "worker", "image": "example/worker:1",
		"env": []any{
			Object{"name": "LITERAL", "value": "SENSITIVE_LITERAL"},
			Object{"name": "TOKEN", "valueFrom": Object{"secretKeyRef": Object{"name": "secret-ref", "key": "token", "value": "SENSITIVE_REF"}}},
		},
		"envFrom":      []any{Object{"secretRef": Object{"name": "secret-bundle", "data": "SENSITIVE_BUNDLE"}}},
		"volumeMounts": []any{Object{"name": "config", "mountPath": "/config", "readOnly": true}},
	}}
	provider := scaleProvider(func(_ string, method, _ string, _ any, _ bool) (any, error) {
		if method != "GET" {
			t.Fatal("inspection attempted a write")
		}
		return []any{Object{"kind": "Deployment", "metadata": Object{"name": "worker", "namespace": "ns-demo"},
			"spec": Object{"template": Object{"spec": Object{"initContainers": containers}}}},
			Object{"kind": "Secret", "data": Object{"token": "SENSITIVE_SECRET"}}}, nil
	})
	result, err := (Operations{Session: provider, Namespace: "ns-demo"}).inspectDeployment("worker")
	if err != nil {
		t.Fatal(err)
	}
	jsonResult, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	output := string(jsonResult)
	if strings.Contains(output, "SENSITIVE_") || !strings.Contains(output, "secret-ref") ||
		!strings.Contains(output, "secret-bundle") || !strings.Contains(output, "/config") {
		t.Fatal("inspection exposed private data or omitted allowed reference metadata")
	}
}

type scaleProvider func(string, string, string, any, bool) (any, error)

func (p scaleProvider) Provider(service, method, path string, body any, envelope bool) (any, error) {
	return p(service, method, path, body, envelope)
}
