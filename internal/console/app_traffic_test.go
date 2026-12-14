package console

import (
	"strings"
	"testing"
)

func TestServiceTraffic(t *testing.T) {
	for _, mode := range []string{"inspect", "preview", "hold", "resume", "wrong-uid", "stale", "foreign", "mixed-selector", "drift", "lost", "bad-input", "unchanged", "other-space", "extra"} {
		t.Run(mode, func(t *testing.T) {
			selector := Object{appNameLabel: "demo"}
			meta := Object{"name": "demo", "namespace": "ns-demo", "uid": "u", "resourceVersion": "7", "labels": Object{ManagerLabel: "demo"}}
			spec := Object{"type": "ClusterIP", "clusterIP": "10.0.0.1", "selector": selector}
			service := Object{"apiVersion": "v1", "kind": "Service", "metadata": meta, "spec": spec}
			desired := "true"
			switch mode {
			case "resume":
				selector[maintenanceSelector] = "u"
				desired = "false"
			case "foreign":
				selector[maintenanceSelector] = "somebody"
			case "mixed-selector":
				selector["env"] = "other"
			case "wrong-uid":
				meta["uid"] = "wrong"
			case "stale":
				meta["resourceVersion"] = "6"
			case "other-space":
				meta["namespace"] = "ns-other"
			case "bad-input":
				desired = "1"
			case "unchanged":
				desired = "false"
			case "extra":
				desired = "true,\"selector\":{}"
			}
			session, calls := mockRollout(t, func(i int, script string) (string, int) {
				if !strings.Contains(script, "exec 2>/dev/null") {
					t.Error("terminal warnings may corrupt command JSON")
				}
				if i == 1 {
					if !strings.Contains(script, "get service demo -o json") || strings.Contains(script, "patch ") {
						t.Error("unexpected inspection")
					}
					return rolloutJSON(service), 0
				}
				if !strings.Contains(script, "patch service demo --type=json") || strings.Contains(script, "--dry-run=server") != (i == 2) || strings.Count(script, "\"op\":\"test\"") != 3 || strings.Count(script, "\"op\":\"replace\"") != 1 || !strings.Contains(script, "/spec/selector") {
					t.Error("unsafe patch")
				}
				if i == 3 && mode == "lost" {
					return "", -1
				}
				if mode == "resume" {
					delete(selector, maintenanceSelector)
				} else {
					selector[maintenanceSelector] = "u"
				}
				if mode == "drift" {
					spec["clusterIP"] = "10.0.0.2"
				}
				if i == 3 {
					meta["resourceVersion"] = "8"
				}
				return rolloutJSON(service), 0
			})
			o := options{file: "-", replicas: -1, timeout: 5, execute: mode != "preview"}
			if mode == "inspect" {
				o.file = ""
				o.execute = false
			}
			out, err := session.appTraffic("demo", o, strings.NewReader(`{"uid":"u","resourceVersion":"7","held":`+desired+"}"))
			n := int32(1)
			switch mode {
			case "inspect":
				if err != nil || out["held"] != false {
					t.Fatal(err)
				}
			case "hold", "resume", "preview":
				n = 3
				if mode == "preview" {
					n = 2
				}
				if err != nil || out["executed"] != o.execute || at(out, "after", "held") != (mode != "resume") {
					t.Fatal(err, out)
				}
			default:
				if err == nil {
					t.Fatal("expected rejection")
				}
				switch mode {
				case "lost":
					n = 3
				case "drift":
					n = 2
				case "bad-input", "extra":
					n = 0
				}
			}
			if calls.Load() != n {
				t.Fatalf("%d requests, want %d", calls.Load(), n)
			}
		})
	}
}
