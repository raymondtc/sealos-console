package console

import (
	"net/url"
	"path"
	"regexp"
)

var literalIngressPath = regexp.MustCompile(`^/[A-Za-z0-9._~/-]*$`)

type appRouteTarget struct {
	work, ingress Object
	host          string
	ruleIndex     int
}

func (o Operations) appRouteTarget(app, host string) (appRouteTarget, error) {
	target := appRouteTarget{host: host}
	if err := validName(app); err != nil {
		return target, err
	}
	if normalizeDomain(host) != host || !dnsName(host) {
		return target, fail("INPUT", "Specify the exact lowercase public --host without a scheme or port.")
	}
	data, err := o.call("applaunchpad", "GET", "/api/getAppByAppName?appName="+url.QueryEscape(app), nil, true)
	if err != nil {
		return target, err
	}
	resources, ok := at(data, "crYamlList").([]any)
	if at(data, "appName") != app || !ok {
		return target, fail("PROTOCOL", "App Launchpad did not return the requested app's resource list.")
	}
	for _, resource := range resources {
		switch at(resource, "kind") {
		case "Deployment", "StatefulSet":
			if at(resource, "metadata", "name") == app && at(resource, "metadata", "namespace") == o.Namespace {
				if target.work != nil {
					return target, fail("CONFLICT", "App Launchpad returned more than one workload for this app.")
				}
				target.work = obj(resource)
			}
		case "Ingress":
			for i, rule := range arr(at(resource, "spec", "rules")) {
				if at(rule, "host") != host {
					continue
				}
				if target.ingress != nil {
					return target, fail("CONFLICT", "The host appears in more than one Ingress rule for this app.")
				}
				target.ingress, target.ruleIndex = obj(resource), i
			}
		}
	}
	if target.ingress == nil {
		return target, fail("NOT_FOUND", "The host is not bound to an Ingress on this app.")
	}
	meta := obj(target.ingress["metadata"])
	if target.ingress["apiVersion"] != "networking.k8s.io/v1" || meta["namespace"] != o.Namespace ||
		at(meta, "labels", ManagerLabel) != app || !dnsName(str(meta["name"])) ||
		str(meta["uid"]) == "" || str(meta["resourceVersion"]) == "" {
		return target, fail("PROTOCOL", "The bound Ingress is missing its managed app, identity or version.")
	}
	if target.work == nil || managedAppWorkload(target.work) != nil || str(at(target.work, "metadata", "uid")) == "" {
		return target, fail("PROTOCOL", "The bound Ingress's managed workload was not identified.")
	}
	for _, network := range arr(at(data, "networks")) {
		if at(network, "networkName") == meta["name"] && at(network, "openPublicDomain") == true {
			return target, nil
		}
	}
	return target, fail("UNSUPPORTED", "The bound host is not registered as a public network in App Launchpad.")
}

func (t appRouteTarget) paths(rules []any) ([]any, error) {
	paths, ok := at(rules[t.ruleIndex], "http", "paths").([]any)
	if !ok || len(paths) == 0 {
		return nil, fail("UNSUPPORTED", "The selected host does not have HTTP paths.")
	}
	return paths, nil
}

func appRouteSummary(p any) Object {
	return Object{"path": at(p, "path"), "pathType": at(p, "pathType"),
		"service": at(p, "backend", "service", "name"),
		"port":    selectFields(at(p, "backend", "service", "port"), "name", "number")}
}

func (t appRouteTarget) summary() (Object, error) {
	paths, err := t.paths(arr(at(t.ingress, "spec", "rules")))
	if err != nil {
		return nil, err
	}
	items := make([]Object, 0, len(paths))
	for _, p := range paths {
		items = append(items, appRouteSummary(p))
	}
	tls := false
	for _, entry := range arr(at(t.ingress, "spec", "tls")) {
		for _, host := range arr(at(entry, "hosts")) {
			tls = tls || host == t.host
		}
	}
	meta := obj(t.ingress["metadata"])
	annotations := obj(meta["annotations"])
	restricted := str(annotations["nginx.ingress.kubernetes.io/whitelist-source-range"]) != "" ||
		str(annotations["nginx.ingress.kubernetes.io/allowlist-source-range"]) != ""
	return Object{"namespace": meta["namespace"], "app": at(t.work, "metadata", "name"), "host": t.host, "ingress": meta["name"],
		"resourceVersion": meta["resourceVersion"], "tls": tls, "sourceRestricted": restricted, "routes": items}, nil
}

func (o Operations) validateRouteBackend(service string, port int) error {
	data, err := o.call("applaunchpad", "GET", "/api/listBackendServices", nil, true)
	if err != nil {
		return err
	}
	services, ok := data.([]any)
	if !ok {
		return fail("PROTOCOL", "App Launchpad did not return its workspace backend service list.")
	}
	names, ports := 0, 0
	for _, svc := range services {
		if at(svc, "name") != service {
			continue
		}
		names++
		for _, p := range arr(at(svc, "ports")) {
			if num(at(p, "port")) == float64(port) && at(p, "protocol") == "TCP" {
				ports++
			}
		}
	}
	if names != 1 || ports != 1 {
		return fail("INPUT", "App Launchpad did not identify exactly one TCP port %d on service %q in this workspace.", port, service)
	}
	return nil
}

type appRouteEdit struct {
	app, host, path, service, resourceVersion string
	port                                      int
	execute                                   bool
}

func (o Operations) setAppRoute(edit appRouteEdit) (Object, error) {
	if err := validName(edit.service); err != nil || edit.port < 1 || edit.port > 65535 {
		return nil, fail("INPUT", "Specify a valid --service and numeric --port between 1 and 65535.")
	}
	if !literalIngressPath.MatchString(edit.path) || len(edit.path) > 1024 || path.Clean(edit.path) != edit.path {
		return nil, fail("INPUT", "Specify a canonical literal --path starting with /.")
	}
	current, err := o.appRouteTarget(edit.app, edit.host)
	if err != nil {
		return nil, err
	}
	result, err := current.summary()
	if err != nil {
		return nil, err
	}
	version := result["resourceVersion"]
	if edit.resourceVersion != "" && version != edit.resourceVersion {
		return nil, fail("CONFLICT", "Ingress resourceVersion does not match the preview. No write sent.")
	}
	if err := o.validateRouteBackend(edit.service, edit.port); err != nil {
		return nil, err
	}
	rules := arr(clone(at(current.ingress, "spec", "rules")))
	paths, _ := current.paths(rules)
	var previous Object
	for _, item := range paths {
		if at(item, "path") != edit.path {
			continue
		}
		if previous != nil {
			return nil, fail("CONFLICT", "The requested path appears more than once.")
		}
		previous = obj(item)
	}
	if previous != nil && previous["pathType"] != "Prefix" {
		return nil, fail("UNSUPPORTED", "Only existing Prefix paths can be edited.")
	}
	backend := Object{"service": Object{"name": edit.service, "port": Object{"number": edit.port}}}
	desired := Object{"path": edit.path, "pathType": "Prefix", "backend": backend}
	result["operation"], result["executed"], result["state"] = "app.route.set", false, "planned"
	result["desired"] = appRouteSummary(desired)
	if previous != nil {
		result["current"] = appRouteSummary(previous)
		if sameJSON(previous["backend"], backend) {
			result["state"] = "unchanged"
			return result, nil
		}
		previous["backend"] = backend
	} else {
		obj(at(rules[current.ruleIndex], "http"))["paths"] = append(paths, desired)
	}
	patch := Object{"metadata": Object{"name": result["ingress"], "namespace": o.Namespace, "resourceVersion": version},
		"spec": Object{"rules": rules}}
	body := Object{"appName": edit.app, "patch": []any{Object{"type": "patch", "kind": "Ingress", "value": patch}}}
	pod := obj(at(current.work, "spec", "template", "spec"))
	if len(arr(pod["containers"])) == 0 {
		return nil, fail("PROTOCOL", "App Launchpad did not return enough workload data to check storage safety.")
	}
	for _, volume := range arr(pod["volumes"]) {
		if at(volume, "ephemeral", "volumeClaimTemplate") != nil {
			return nil, fail("UNSUPPORTED", "Ingress updates with inline volume claim templates cannot safely reconcile storage.")
		}
	}
	if err := preserveAppClaimTemplates(body, current.work, nil); err != nil {
		return nil, err
	}
	if !edit.execute {
		return result, nil
	}
	latest, err := o.appRouteTarget(edit.app, edit.host)
	if err != nil {
		return nil, err
	}
	if !sameIngressIdentity(current.ingress, latest.ingress) ||
		at(latest.ingress, "metadata", "resourceVersion") != version ||
		at(latest.work, "metadata", "uid") != at(current.work, "metadata", "uid") ||
		!sameJSON(latest.work["spec"], current.work["spec"]) {
		return nil, fail("CONFLICT", "Ingress or workload changed while planning. No write sent.")
	}
	if _, err := o.call("applaunchpad", "POST", updateAppPath, body, true); err != nil {
		return nil, err
	}
	expectedSpec := obj(clone(current.ingress["spec"]))
	expectedSpec["rules"] = rules
	after, err := o.appRouteTarget(edit.app, edit.host)
	if err != nil || !sameIngressIdentity(current.ingress, after.ingress) ||
		at(after.ingress, "metadata", "resourceVersion") == version ||
		!sameJSON(after.ingress["spec"], expectedSpec) || !sameJSON(ingressStableMetadata(after.ingress), ingressStableMetadata(current.ingress)) {
		return nil, fail("WRITE_UNVERIFIED", "Write accepted but exact Ingress read-back did not match. Inspect before retrying.")
	}
	verified, err := after.summary()
	if err != nil {
		return nil, err
	}
	result["executed"], result["state"] = true, "updated-and-verified"
	result["after"] = verified
	return result, nil
}

func sameIngressIdentity(before, after Object) bool {
	return at(before, "metadata", "uid") == at(after, "metadata", "uid") &&
		at(before, "metadata", "name") == at(after, "metadata", "name")
}

func ingressStableMetadata(ingress Object) Object {
	return selectFields(ingress["metadata"], "labels", "annotations", "ownerReferences", "finalizers")
}
