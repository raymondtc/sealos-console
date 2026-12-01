package console

import (
	"encoding/json"
	"strings"
	"testing"
)

const testRouteHost = "demo.apps.example.test"

type routeMock struct {
	t                   *testing.T
	work, ingress, body Object
	reads, writes       int
	fault               string
}

func routeFixture(t *testing.T) *routeMock {
	work := fixture()
	obj(work["metadata"])["uid"] = "work-uid"
	path := func(path, service string, port int) Object {
		return Object{"path": path, "pathType": "Prefix", "backend": Object{
			"service": Object{"name": service, "port": Object{"number": port}},
		}}
	}
	return &routeMock{t: t, work: work, ingress: Object{
		"apiVersion": "networking.k8s.io/v1", "kind": "Ingress",
		"metadata": Object{"name": "network-demo", "namespace": "ns-demo", "uid": "ingress-uid", "resourceVersion": "10",
			"labels":          Object{ManagerLabel: "demo", "other-label": "keep"},
			"annotations":     Object{"nginx.ingress.kubernetes.io/whitelist-source-range": "192.0.2.1/32", "unrelated": "private-value"},
			"ownerReferences": []any{Object{"uid": "work-uid"}}},
		"spec": Object{"ingressClassName": "nginx", "tls": []any{Object{"hosts": []any{testRouteHost}, "secretName": "private-cert"}},
			"rules": []any{
				Object{"host": testRouteHost, "http": Object{"paths": []any{path("/", "demo-service", 80), path("/downloads", "downloads", 8080)}}},
				Object{"host": "other.apps.example.test", "http": Object{"paths": []any{path("/", "demo-service", 80)}}},
			}},
	}}
}

func (f *routeMock) Provider(service, method, path string, body any, envelope bool) (any, error) {
	f.t.Helper()
	if service != "applaunchpad" || !envelope {
		f.t.Fatal("routes must use the App Launchpad Console provider")
	}
	switch method + " " + path {
	case "GET /api/getAppByAppName?appName=demo":
		f.reads++
		if f.fault == "stale" && f.reads == 2 {
			obj(f.ingress["metadata"])["resourceVersion"] = "11"
		}
		return clone(Object{"appName": "demo", "crYamlList": []any{f.work, f.ingress},
			"networks": []any{Object{"networkName": "network-demo", "openPublicDomain": true}}}), nil
	case "GET /api/listBackendServices":
		return clone([]any{
			Object{"name": "downloads", "ports": []any{Object{"port": 8080, "protocol": "TCP"}, Object{"port": 8081, "protocol": "TCP"}}},
			Object{"name": "other", "ports": []any{Object{"port": 8080, "protocol": "UDP"}}},
		}), nil
	case "POST /api/updateApp":
		f.writes++
		f.body = obj(clone(body))
		patches := arr(at(f.body, "patch"))
		if at(f.body, "appName") != "demo" || len(patches) != 1 ||
			at(patches[0], "type") != "patch" || at(patches[0], "kind") != "Ingress" {
			f.t.Fatal("expected one Ingress patch through updateApp")
		}
		p := obj(at(patches[0], "value"))
		if len(p) != 2 || len(obj(p["metadata"])) != 3 || len(obj(p["spec"])) != 1 ||
			at(p, "metadata", "resourceVersion") != at(f.ingress, "metadata", "resourceVersion") ||
			at(p, "metadata", "namespace") != "ns-demo" || at(p, "metadata", "name") != "network-demo" ||
			at(p, "spec", "rules") == nil {
			f.t.Fatal("expected only versioned rules replacement")
		}
		if f.fault == "write-conflict" {
			return nil, &Failure{Code: "CONFLICT", Status: 409, Message: "conflict"}
		}
		f.ingress = obj(mergePatch(f.ingress, p))
		obj(f.ingress["metadata"])["resourceVersion"] = "11"
		if f.fault == "readback-mismatch" {
			delete(obj(f.ingress["spec"]), "tls")
		}
		return nil, nil
	default:
		f.t.Fatalf("unexpected provider request %s %s", method, path)
		return nil, nil
	}
}

func TestAppRouteAddsAndUpdatesOnePath(t *testing.T) {
	f := routeFixture(t)
	initial := obj(clone(f.ingress))
	ops := Operations{Session: f, Namespace: "ns-demo"}
	edit := appRouteEdit{app: "demo", host: testRouteHost, path: "/doc", service: "downloads", port: 8080}
	preview, err := ops.setAppRoute(edit)
	if err != nil || preview["executed"] != false || preview["tls"] != true || preview["sourceRestricted"] != true || f.writes != 0 {
		t.Fatalf("incorrect preview: %v, %v", preview, err)
	}
	b, _ := json.Marshal(preview)
	for _, secret := range []string{"private-cert", "192.0.2.1", "private-value", "SENSITIVE_FIXTURE_VALUE"} {
		if strings.Contains(string(b), secret) {
			t.Fatal("preview exposes private resource metadata")
		}
	}
	edit.resourceVersion, edit.execute = "10", true
	applied, err := ops.setAppRoute(edit)
	if err != nil || applied["state"] != "updated-and-verified" || at(applied, "after", "resourceVersion") != "11" || f.writes != 1 {
		t.Fatalf("update not verified: %v, %v", applied, err)
	}
	beforeRules := arr(at(initial, "spec", "rules"))
	afterRules := arr(at(f.ingress, "spec", "rules"))
	beforePaths := arr(at(beforeRules[0], "http", "paths"))
	afterPaths := arr(at(afterRules[0], "http", "paths"))
	if len(afterPaths) != 3 || !sameJSON(afterPaths[:2], beforePaths) || !sameJSON(afterRules[1], beforeRules[1]) ||
		!sameJSON(at(initial, "spec", "tls"), at(f.ingress, "spec", "tls")) ||
		!sameJSON(ingressStableMetadata(initial), ingressStableMetadata(f.ingress)) {
		t.Fatal("other paths, hosts, TLS or Ingress metadata changed")
	}
	edit.resourceVersion = "11"
	noOp, err := ops.setAppRoute(edit)
	if err != nil || noOp["state"] != "unchanged" || f.writes != 1 {
		t.Fatal("identical route must be a no-op")
	}
	edit.port = 8081
	obj(f.ingress["metadata"])["resourceVersion"] = "12"
	edit.resourceVersion = "12"
	updated, err := ops.setAppRoute(edit)
	if err != nil || updated["state"] != "updated-and-verified" || f.writes != 2 {
		t.Fatalf("existing path was not updated: %v", err)
	}
	afterPaths = arr(at(arr(at(f.ingress, "spec", "rules"))[0], "http", "paths"))
	if len(afterPaths) != 3 || !sameJSON(afterPaths[:2], beforePaths) || num(at(afterPaths[2], "backend", "service", "port", "number")) != 8081 {
		t.Fatal("route update changed sibling paths")
	}
}

func TestAppRouteRejectsUnsafeOrUnverifiedUpdates(t *testing.T) {
	for _, tt := range []struct {
		fault, code string
		writes      int
	}{
		{"stale", "CONFLICT", 0},
		{"stale-preview", "CONFLICT", 0},
		{"write-conflict", "CONFLICT", 1},
		{"readback-mismatch", "WRITE_UNVERIFIED", 1},
		{"explicit-pvc", "UNSUPPORTED", 0},
		{"wrong-port", "INPUT", 0},
	} {
		t.Run(tt.fault, func(t *testing.T) {
			f := routeFixture(t)
			f.fault = tt.fault
			edit := appRouteEdit{app: "demo", host: testRouteHost, path: "/doc", service: "downloads", port: 8080, execute: true}
			switch tt.fault {
			case "explicit-pvc":
				obj(at(f.work, "spec", "template", "spec"))["volumes"] = []any{Object{"persistentVolumeClaim": Object{"claimName": "data"}}}
			case "stale-preview":
				edit.resourceVersion = "9"
			case "wrong-port":
				edit.service = "other"
			}
			_, err := (Operations{Session: f, Namespace: "ns-demo"}).setAppRoute(edit)
			if err == nil || publicFailure(err).Code != tt.code || f.writes != tt.writes {
				t.Fatalf("error=%v, writes=%d", err, f.writes)
			}
		})
	}
}

func TestAppRouteCarriesStatefulClaimTemplates(t *testing.T) {
	f := routeFixture(t)
	f.work["kind"] = "StatefulSet"
	claims := []any{Object{"metadata": Object{"name": "data", "annotations": Object{"path": "/data", "value": "5"}},
		"spec": Object{"resources": Object{"requests": Object{"storage": "5Gi"}}}}}
	obj(f.work["spec"])["volumeClaimTemplates"] = claims
	edit := appRouteEdit{app: "demo", host: testRouteHost, path: "/doc", service: "downloads", port: 8080, execute: true}
	_, err := (Operations{Session: f, Namespace: "ns-demo"}).setAppRoute(edit)
	if err != nil {
		t.Fatal(err)
	}
	var preserve Object
	if err := json.Unmarshal([]byte(str(f.body["stateFulSetYaml"])), &preserve); err != nil ||
		!sameJSON(at(preserve, "spec", "volumeClaimTemplates"), claims) {
		t.Fatal("Ingress-only update omitted the existing StatefulSet claim templates")
	}
}
