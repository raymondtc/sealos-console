package console

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRegistryManagementCLI(t *testing.T) {
	const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const host = "hub.example.test:5443"
	regional := jwt("ns-demo")
	app := strings.Replace(regional, "header.", "app.", 1)
	var created atomic.Int32
	var wrongRegistryWorkspace atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(status int, data any) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(data)
		}
		desktop := func(data any) { write(200, Object{"code": 200, "data": data}) }
		if strings.HasPrefix(r.URL.Path, "/api/v1/") && (r.Header.Get("Authorization-Bearer") != app || r.Header.Get("Authorization") != "") {
			t.Error("registry endpoint did not use the workspace app token alone")
			write(403, Object{"error": "invalid authorization"})
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/auth/namespace/list":
			desktop(Object{"namespaces": []Object{{"id": "ns-demo", "uid": "workspace-demo"}}})
		case "POST /api/auth/namespace/switch":
			var input Object
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input["ns_uid"] != "workspace-demo" {
				t.Error("wrong workspace switch")
			}
			desktop(Object{"token": regional, "appToken": app})
		case "GET /api/desktop/getInstalledApps":
			desktop([]Object{{"key": "system-sealos-registry", "data": Object{"url": "http://" + r.Host}}})
		case "GET /api/runtime/config":
			if r.Header.Get("Authorization-Bearer") != "" || r.Header.Get("Authorization") != "" {
				t.Error("public runtime config received credentials")
			}
			write(200, Object{"dataSource": "api", "pullHost": host})
		case "GET /api/v1/user-context":
			workspace := "ns-demo"
			if wrongRegistryWorkspace.Load() {
				workspace = "ns-other"
			}
			write(200, Object{"workspace_id": workspace})
		case "GET /api/v1/repositories":
			q := r.URL.Query()
			page := 1
			if q.Get("page") == "2" {
				page = 2
			}
			if q.Get("page_size") != "2" {
				t.Error("incorrect provider pagination")
			}
			write(200, Object{"page": page, "page_size": 2, "total": 4,
				"items": []Object{{"name": "ns-demo/team/web"}, {"name": "ns-other/foreign"}}})
		case "GET /api/v1/repositories/ns-demo/team/web":
			write(200, Object{"name": "ns-demo/team/web", "images": []Object{
				{"tag": "v1", "digest": digest, "architecture": "linux/amd64", "secret": "SYNTHETIC_PRIVATE"},
				{"tag": "old", "digest": "", "architecture": "linux/amd64"},
			}})
		case "GET /api/v1/repositories/ns-demo/new-repo":
			if created.Load() > 0 {
				write(200, Object{"name": "ns-demo/new-repo", "annotation": "Frontend", "images": []Object{}})
			} else {
				write(404, Object{"error": "missing"})
			}
		case "POST /api/v1/repositories":
			var input Object
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input["name"] != "ns-demo/new-repo" || input["annotation"] != "Frontend" {
				t.Error("incorrect registry creation request")
			}
			created.Add(1)
			write(201, Object{"repository": Object{"name": "ns-demo/new-repo"}})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			write(400, Object{"error": "unexpected request"})
		}
	}))
	defer server.Close()

	t.Setenv("SEALOS_CONSOLE_CONFIG_DIR", t.TempDir())
	profiles, err := DefaultProfiles()
	if err != nil {
		t.Fatal(err)
	}
	if err = profiles.Save("registry-test", Profile{URL: server.URL, Token: regional, LocalTest: true}); err != nil {
		t.Fatal(err)
	}
	run := func(success bool, args ...string) string {
		t.Helper()
		var output, diagnostics bytes.Buffer
		args = append([]string{"--profile", "registry-test", "--workspace", "ns-demo", "registry"}, args...)
		code := Run(args, strings.NewReader(""), &output, &diagnostics, "test")
		if (code == 0) != success {
			t.Fatalf("unexpected command result %d: %s%s", code, diagnostics.String(), output.String())
		}
		return output.String() + diagnostics.String()
	}
	if out := run(true, "list", "--limit", "2"); !strings.Contains(out, `"nextPage": 2`) || strings.Contains(out, "foreign") {
		t.Fatal(out)
	}
	if out := run(true, "list", "--page", "2", "--limit", "2"); strings.Contains(out, `"nextPage"`) {
		t.Fatal(out)
	}
	if out := run(true, "get", "ns-demo/team/web", "--tag", "v1"); !strings.Contains(out, host+"/ns-demo/team/web@"+digest) || strings.Contains(out, "SYNTHETIC_PRIVATE") || strings.Contains(out, `"old"`) {
		t.Fatal(out)
	}
	if out := run(false, "get", "team/web", "--tag", "missing"); !strings.Contains(out, "NOT_FOUND") {
		t.Fatal(out)
	}
	if out := run(true, "guide", "team/web", "--tag", "v2"); !strings.Contains(out, "docker push "+host+"/ns-demo/team/web:v2") || !strings.Contains(out, "--password-stdin") || strings.Contains(out, app) {
		t.Fatal(out)
	}
	run(false, "push", "team/web")
	run(false, "guide", "team/web", "--tag", "v2;bad")
	run(false, "create", "new-repo", "--tag", "v1")
	run(false, "create", "new-repo", "--dry-run", "--execute")
	if out := run(true, "create", "new-repo"); !strings.Contains(out, `"executed": false`) || created.Load() != 0 {
		t.Fatal(out)
	}
	if out := run(true, "create", "new-repo", "--description", "Frontend", "--execute"); !strings.Contains(out, "created-and-visible") {
		t.Fatal(out)
	}
	if out := run(false, "create", "new-repo", "--execute"); !strings.Contains(out, "ALREADY_EXISTS") || created.Load() != 1 {
		t.Fatal(out)
	}
	wrongRegistryWorkspace.Store(true)
	if out := run(false, "create", "new-repo", "--execute"); !strings.Contains(out, "confirmed a different workspace") || created.Load() != 1 {
		t.Fatal(out)
	}
}

func TestRegistryProviderIsolation(t *testing.T) {
	transport := NewTransport()
	transport.Client.Transport = roundTripper(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/desktop/getInstalledApps" {
			t.Fatalf("request to invalid provider: %s", r.URL)
		}
		return response(200, `{"code":200,"data":[{"key":"system-sealos-registry","data":{"url":"https://external.example.net"}},{"key":"system-applaunchpad","data":{"url":"https://apps.cloud.example.com"}}]}`), nil
	})
	s, err := NewSession(Profile{URL: "https://cloud.example.com", Token: jwt("ns-demo")}, transport)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.openRegistry("ns-demo", "workspace-demo"); err == nil {
		t.Fatal("accepted a registry provider outside the platform domain")
	}
	if providers, err := s.Providers(); err != nil || providers["applaunchpad"] != "https://apps.cloud.example.com" {
		t.Fatal("invalid registry affected other providers", err)
	}
}
