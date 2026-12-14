package console

import (
	"context"
	"io"
	"time"
)

// Use a selector reserved for this command. A resume must never drop another
// operator's selector or widen the service to unrelated pods.
const maintenanceSelector = "sealos-console.io/hold"

func trafficState(service Object, namespace, name string) (Object, error) {
	meta := obj(service["metadata"])
	uid, rv := str(meta["uid"]), str(meta["resourceVersion"])
	if service["kind"] != "Service" || service["apiVersion"] != "v1" || meta["name"] != name || meta["namespace"] != namespace || meta["deletionTimestamp"] != nil || at(meta, "labels", ManagerLabel) != name || uid == "" || rv == "" || at(service, "spec", "type") != "ClusterIP" || at(service, "spec", "clusterIP") == "None" {
		return nil, fail("UNSUPPORTED", "Expected the named managed ClusterIP Service in this workspace.")
	}
	sel := at(service, "spec", "selector")
	held := sameJSON(sel, Object{appNameLabel: name, maintenanceSelector: uid})
	if !held && !sameJSON(sel, Object{appNameLabel: name}) {
		return nil, fail("UNSUPPORTED", "Service selector is not the exact managed app selector or our hold.")
	}
	return Object{"name": name, "namespace": namespace, "uid": uid, "resourceVersion": rv, "held": held}, nil
}

func (s *Session) appTraffic(name string, o options, stdin io.Reader) (Object, error) {
	if validName(name) != nil || validName(s.Namespace) != nil || o.timeout <= 0 || o.execute && o.dryRun || o.file == "" && (o.execute || o.dryRun) || o.replicas != -1 || o.wait != 0 || o.resourceVersion != "" || o.image != "" || o.container != "" || len(o.command) > 0 {
		return nil, fail("INPUT", "Use app traffic NAME [--file PLAN.json [--dry-run | --execute]].")
	}
	var plan Object
	var err error
	if o.file != "" {
		plan, err = readConfig(o.file, stdin)
		fields := []string{"uid", "resourceVersion", "held"}
		if _, ok := plan["held"].(bool); err != nil || !ok || checkFields(plan, fields, fields) != nil {
			return nil, fail("INPUT", "Expected uid, resourceVersion and a boolean held.")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(o.timeout)*time.Second)
	defer cancel()
	rows, err := s.managedTerminal(ctx, name, nil, false, true)
	if err != nil {
		return nil, err
	}
	svc := rows[0]
	before, err := trafficState(svc, s.Namespace, name)
	if err != nil || plan == nil {
		return before, err
	}
	if before["uid"] != plan["uid"] || before["resourceVersion"] != plan["resourceVersion"] || before["held"] == plan["held"] {
		return nil, fail("CONFLICT", "Service changed or already in the requested state. Inspect again.")
	}
	expected := obj(clone(svc["spec"]))
	sel := Object{appNameLabel: name}
	if plan["held"] == true {
		sel[maintenanceSelector] = before["uid"]
	}
	expected["selector"] = sel
	patch := []Object{
		{"op": "test", "path": "/metadata/uid", "value": before["uid"]},
		{"op": "test", "path": "/metadata/resourceVersion", "value": before["resourceVersion"]},
		{"op": "test", "path": "/spec/selector", "value": at(svc, "spec", "selector")},
		{"op": "replace", "path": "/spec/selector", "value": sel},
	}
	verify := func(v Object) bool {
		state, e := trafficState(v, s.Namespace, name)
		return e == nil && state["uid"] == before["uid"] && state["held"] == plan["held"] && sameJSON(v["spec"], expected) && sameJSON(at(v, "metadata", "annotations"), at(svc, "metadata", "annotations")) && sameJSON(at(v, "metadata", "labels"), at(svc, "metadata", "labels"))
	}
	rows, err = s.managedTerminal(ctx, name, patch, false, true)
	if err != nil {
		return nil, err
	}
	if !verify(rows[0]) {
		return nil, fail("PROTOCOL", "Unexpected dry-run result. No write sent.")
	}
	if o.execute {
		rows, err = s.managedTerminal(ctx, name, patch, true, true)
		if err != nil || !verify(rows[0]) || at(rows[0], "metadata", "resourceVersion") == before["resourceVersion"] {
			return nil, fail("WRITE_UNVERIFIED", "Inspect traffic before any further write.")
		}
	}
	after, _ := trafficState(rows[0], s.Namespace, name)
	return Object{"operation": "app.traffic", "before": before, "after": after, "executed": o.execute, "serverDryRun": true, "warning": "Holding interrupts new traffic through this Service. Existing connections and other routes may remain."}, nil
}
