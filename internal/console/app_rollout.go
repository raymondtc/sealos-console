package console

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

const (
	appNameLabel = "app.kubernetes.io/name"
	assetsVolume = "compatible-web-assets"
	assetsInit   = "copy-compatible-web-assets"
	datasource   = "SPRING_DATASOURCE_URL"
	podPath      = "/spec/template/spec/"
)

var (
	rolloutImage = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]*(:[0-9]+/[a-z0-9][a-z0-9._/-]*)?(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?(@sha256:[a-f0-9]{64})?$`)
	databaseName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,62}$`)
	jdbcParts    = regexp.MustCompile(`^(jdbc:postgresql://[^/?#[:space:]]+/)([A-Za-z_][A-Za-z0-9_-]{0,62})(\?[^#[:space:]]*)?$`)
)

func rolloutEntry(rows any, name string) (int, Object, error) {
	idx := -1
	for i, v := range arr(rows) {
		if at(v, "name") == name {
			if idx >= 0 {
				return -1, nil, fail("INPUT", "Ambiguous rollout target.")
			}
			idx = i
		}
	}
	if idx < 0 || name == "" {
		return -1, nil, fail("INPUT", "Missing rollout target.")
	}
	return idx, obj(arr(rows)[idx]), nil
}

func rolloutDB(c Object) (int, []string, error) {
	i, e, err := rolloutEntry(c["env"], datasource)
	parts := jdbcParts.FindStringSubmatch(str(e["value"]))
	if err != nil || e["valueFrom"] != nil || parts == nil {
		return -1, nil, fail("INPUT", "Expected one literal PostgreSQL SPRING_DATASOURCE_URL.")
	}
	return i, parts, nil
}

func rolloutPlan(w, plan Object) ([]Object, Object, error) {
	if err := checkFields(plan, []string{"uid", "resourceVersion", "replicas", "containers", "initContainers", "database", "assetsImage"}, []string{"uid", "resourceVersion"}); err != nil {
		return nil, nil, fail("INPUT", "Expected uid, resourceVersion and only supported rollout fields.")
	}
	return rolloutChanges(w, plan, false)
}

func rolloutChanges(w, plan Object, allowEmpty bool) ([]Object, Object, error) {
	var patch []Object
	for _, k := range []string{"uid", "resourceVersion"} {
		if str(plan[k]) == "" || at(w, "metadata", k) != plan[k] {
			return nil, nil, fail("CONFLICT", "Deployment identity or resourceVersion changed.")
		}
		patch = append(patch, Object{"op": "test", "path": "/metadata/" + k, "value": plan[k]})
	}
	spec := obj(clone(w["spec"]))
	pod := obj(at(spec, "template", "spec"))
	replace := func(row Object, key, path string, value any) {
		if !sameJSON(row[key], value) {
			patch = append(patch, Object{"op": "replace", "path": path, "value": value})
			row[key] = value
		}
	}
	if n, ok := plan["replicas"]; ok {
		if numeric(n, "replicas", 0, 2, true) != nil || spec["replicas"] == nil {
			return nil, nil, fail("INPUT", "Expected existing replicas and target 0, 1 or 2.")
		}
		replace(spec, "replicas", "/spec/replicas", n)
	}
	for _, g := range []string{"containers", "initContainers"} {
		edits, ok := plan[g]
		if !ok {
			continue
		}
		if len(arr(edits)) == 0 {
			return nil, nil, fail("INPUT", "Expected nonempty image edits.")
		}
		seen := map[string]bool{}
		for _, edit := range arr(edits) {
			name, image := str(at(edit, "name")), str(at(edit, "image"))
			i, c, err := rolloutEntry(pod[g], name)
			if err != nil || !dnsName(name) || strings.Contains(name, ".") || len(obj(edit)) != 2 || seen[name] || str(c["image"]) == "" || validImage(image) != nil || !rolloutImage.MatchString(image) {
				return nil, nil, fail("INPUT", "Expected unique existing container names and tagged images or digests.")
			}
			seen[name] = true
			replace(c, "image", fmt.Sprintf("%s%s/%d/image", podPath, g, i), image)
		}
	}
	if db, ok := plan["database"]; ok {
		name := str(at(db, "name"))
		i, c, err := rolloutEntry(pod["containers"], str(at(db, "container")))
		if err != nil || !dnsName(str(at(db, "container"))) || len(obj(db)) != 2 || !databaseName.MatchString(name) {
			return nil, nil, fail("INPUT", "Specify database container and database name only.")
		}
		j, p, err := rolloutDB(c)
		if err != nil {
			return nil, nil, err
		}
		replace(obj(arr(c["env"])[j]), "value", fmt.Sprintf("%scontainers/%d/env/%d/value", podPath, i, j), p[1]+name+p[3])
	}
	if image, ok := plan["assetsImage"]; ok {
		_, vol, err := rolloutEntry(pod["volumes"], assetsVolume)
		_, empty := vol["emptyDir"].(Object)
		if err != nil || !empty || len(vol) != 2 || validImage(str(image)) != nil || !rolloutImage.MatchString(str(image)) {
			return nil, nil, fail("INPUT", "A Web image and existing compatible-web-assets emptyDir are required.")
		}
		for _, g := range []string{"containers", "initContainers"} {
			for _, c := range arr(pod[g]) {
				if at(c, "name") == assetsInit {
					return nil, nil, fail("INPUT", "Assets copier already exists.")
				}
			}
		}
		copier := Object{"name": assetsInit, "image": image, "command": []string{"cp", "-R", "/usr/share/nginx/html/assets/.", "/compatible-web-assets/"},
			"volumeMounts":    []Object{{"name": assetsVolume, "mountPath": "/compatible-web-assets"}},
			"imagePullPolicy": "IfNotPresent", "terminationMessagePath": "/dev/termination-log", "terminationMessagePolicy": "File", "resources": Object{}}
		path := podPath + "initContainers"
		var value any = []Object{copier}
		if old, exists := pod["initContainers"]; exists {
			if arr(old) == nil {
				return nil, nil, fail("PROTOCOL", "Invalid initContainers.")
			}
			path += "/-"
			value = copier
		}
		patch = append(patch, Object{"op": "add", "path": path, "value": value})
		pod["initContainers"] = append(arr(pod["initContainers"]), copier)
	}
	if len(patch) == 2 && !allowEmpty {
		return nil, nil, fail("INPUT", "No rollout changes.")
	}
	return patch, spec, nil
}

// Only the managed Terminal receives these fixed invocations. No local process,
// free-form arguments, raw endpoints or Launchpad update handler are involved.
func (s *Session) rolloutTerminal(ctx context.Context, name string, patch []Object, execute bool) ([]Object, error) {
	return s.managedTerminal(ctx, name, patch, execute, false)
}

// Only fixed commands and resource kinds cross the Terminal boundary.
func (s *Session) managedTerminal(ctx context.Context, name string, patch []Object, execute, service bool) ([]Object, error) {
	if validName(name) != nil || validName(s.Namespace) != nil {
		return nil, fail("INPUT", "Invalid Deployment or namespace.")
	}
	nonce, err := devboxNonce()
	if err != nil {
		return nil, err
	}
	prefix := "kubectl -n " + s.Namespace + " "
	cmd := prefix + "get deployment.apps " + name + " -o json && " + prefix + "get hpa -o json && " + prefix + "get pods -l app=" + name + " -o json && " + prefix + "get pods -l " + appNameLabel + "=" + name + " -o json"
	kind := "deployment.apps"
	count := 4
	if service {
		kind = "service"
		count = 1
		cmd = prefix + "get service " + name + " -o json"
	}
	if len(patch) > 0 {
		count = 1
		cmd = prefix + "patch " + kind + " " + name + " --type=json --patch-file=/dev/stdin -o json"
		if !execute {
			cmd += " --dry-run=server"
		}
		// Compact JSON cannot contain a literal newline. Quoted here-doc prevents
		// interpolation of the existing JDBC value and keeps it out of patch argv.
		b, err := json.Marshal(patch)
		if err != nil {
			return nil, fail("INPUT", "Invalid patch.")
		}
		cmd += " <<'ROLLOUT_JSON'\n" + string(b) + "\nROLLOUT_JSON"
	}
	// The PTY combines stdout and stderr. Keep kubectl warnings out of the JSON stream.
	script := "exec 2>/dev/null\nstty -opost </dev/tty 2>/dev/null || true\nprintf '\\036%s\\037' '" + nonce + "-start'\n" + cmd + "\ncode=$?\nprintf '\\036%s:%s\\037' '" + nonce + "-exit' \"$code\"\n"
	line := "0 printf '%s' '" + base64.StdEncoding.EncodeToString([]byte(script)) + "' | base64 -d | sh; exit\r"
	if len(line) > 3800 {
		return nil, fail("INPUT", "Rollout exceeds the Terminal input limit.")
	}
	endpoint, err := s.openAppTerminal(ctx)
	if err != nil {
		return nil, err
	}
	result, err := s.runAppTerminal(ctx, endpoint, nonce, []byte(line))
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(result.data))
	rows := make([]Object, count)
	for i := range rows {
		if result.code != 0 || dec.Decode(&rows[i]) != nil || rows[i] == nil {
			return nil, fail("TERMINAL", "Rollout command failed or returned invalid data. Output withheld.")
		}
	}
	if dec.Decode(new(any)) != io.EOF {
		return nil, fail("PROTOCOL", "Unexpected Terminal output.")
	}
	return rows, nil
}

// Show only a recognized executable. Arguments and script bodies can contain
// credentials, even when they look like options or paths.
func rolloutCommand(c Object) string {
	command := arr(c["command"])
	if len(command) == 0 {
		return "[image default]"
	}
	switch exe := str(command[0]); exe {
	case "sh", "/bin/sh", "bash", "/bin/bash", "cp", "/bin/cp", "nginx", "java":
		if len(command) > 1 || len(arr(c["args"])) > 0 {
			return exe + " [redacted]"
		}
		return exe
	}
	return "[redacted]"
}

func rolloutSummary(w, hpas, legacyPods, namedPods Object) (Object, error) {
	meta := obj(w["metadata"])
	out := Object{"name": meta["name"], "namespace": meta["namespace"], "uid": meta["uid"], "resourceVersion": meta["resourceVersion"], "replicas": at(w, "spec", "replicas"), "executed": false}
	// Only report absence for a selector present on both the Deployment and template.
	key, pods := "app", legacyPods
	matchesLabel := func(k string) bool {
		return at(w, "spec", "selector", "matchLabels", k) == meta["name"] && at(w, "spec", "template", "metadata", "labels", k) == meta["name"]
	}
	if matchesLabel(appNameLabel) {
		key, pods = appNameLabel, namedPods
	}
	for kind, list := range map[string]Object{"HorizontalPodAutoscalerList": hpas, "PodList": pods} {
		if (list["kind"] != "List" && list["kind"] != kind) || arr(list["items"]) == nil || str(at(list, "metadata", "continue")) != "" {
			return nil, fail("PROTOCOL", "Incomplete HPA or Pod inventory.")
		}
		for _, item := range arr(list["items"]) {
			if at(item, "metadata", "namespace") != meta["namespace"] {
				return nil, fail("PROTOCOL", "Unexpected namespace.")
			}
		}
	}
	targets := []string{}
	for _, h := range arr(hpas["items"]) {
		ref := at(h, "spec", "scaleTargetRef")
		if h == nil || at(h, "kind") != "HorizontalPodAutoscaler" || str(at(ref, "name")) == "" || str(at(ref, "kind")) == "" {
			return nil, fail("PROTOCOL", "Invalid HPA inventory.")
		}
		if strings.EqualFold(str(at(ref, "kind")), "Deployment") && at(ref, "name") == meta["name"] {
			targets = append(targets, str(at(h, "metadata", "name")))
		}
	}
	out["hpas"] = targets
	out["scalingRisk"] = len(targets) > 0 || hpaConfigurationRisk(w) || at(w, "spec", "paused") == true
	remaining := []Object{}
	for _, p := range arr(pods["items"]) {
		if at(p, "kind") != "Pod" || at(p, "metadata", "labels", key) != meta["name"] {
			return nil, fail("PROTOCOL", "Unexpected Pod.")
		}
		exits := []Object{}
		for _, group := range []string{"containerStatuses", "initContainerStatuses"} {
			for _, c := range arr(at(p, "status", group)) {
				for _, state := range []string{"state", "lastState"} {
					if t := at(c, state, "terminated"); t != nil {
						exits = append(exits, Object{"container": at(c, "name"), "state": state, "exitCode": at(t, "exitCode")})
					}
				}
			}
		}
		remaining = append(remaining, Object{"name": at(p, "metadata", "name"), "phase": at(p, "status", "phase"), "terminating": at(p, "metadata", "deletionTimestamp") != nil, "exits": exits})
	}
	out["pods"] = remaining
	out["podSelector"] = key + "=" + str(meta["name"])
	out["selectorVerified"] = matchesLabel(key)
	out["podsGone"] = len(remaining) == 0 && matchesLabel(key)
	pod := obj(at(w, "spec", "template", "spec"))
	types := map[string]string{}
	for _, v := range arr(pod["volumes"]) {
		for k := range obj(v) {
			if k != "name" {
				types[str(at(v, "name"))] = k
			}
		}
	}
	for _, g := range []string{"containers", "initContainers"} {
		rows := []Object{}
		for _, c := range arr(pod[g]) {
			mounts := []Object{}
			for _, m := range arr(at(c, "volumeMounts")) {
				mounts = append(mounts, Object{"name": at(m, "name"), "mountPath": at(m, "mountPath"), "type": types[str(at(m, "name"))], "readOnly": at(m, "readOnly") == true})
			}
			row := Object{"name": at(c, "name"), "image": at(c, "image"), "mounts": mounts, "command": rolloutCommand(obj(c)), "commandCount": len(arr(at(c, "command"))), "argsCount": len(arr(at(c, "args")))}
			if _, p, err := rolloutDB(obj(c)); err == nil {
				row["database"] = p[2]
			}
			rows = append(rows, row)
		}
		out[g] = rows
	}
	return out, nil
}

func (s *Session) inspectDeployment(ctx context.Context, name string) (Object, Object, error) {
	rows, err := s.rolloutTerminal(ctx, name, nil, false)
	if err != nil {
		return nil, nil, err
	}
	w := rows[0]
	if !s.matchesDeployment(name, w) {
		return nil, nil, fail("PROTOCOL", "Expected a managed Deployment with the requested identity.")
	}
	out, err := rolloutSummary(w, rows[1], rows[2], rows[3])
	return w, out, err
}

func (s *Session) matchesDeployment(name string, d Object) bool {
	return at(d, "metadata", "deletionTimestamp") == nil && d["kind"] == "Deployment" && at(d, "metadata", "name") == name && at(d, "metadata", "namespace") == s.Namespace && str(at(d, "metadata", "uid")) != "" && str(at(d, "metadata", "resourceVersion")) != "" && managedAppWorkload(d) == nil
}

func (s *Session) appRollout(name string, o options, stdin io.Reader) (Object, error) {
	if o.timeout <= 0 || o.execute && o.dryRun || o.file == "" && (o.execute || o.dryRun) || o.replicas != -1 || o.resourceVersion != "" || o.image != "" || o.container != "" || o.wait != 0 || len(o.command) > 0 {
		return nil, fail("INPUT", "Use app rollout NAME for inspection or --file PLAN.json with either --dry-run or --execute.")
	}
	var plan Object
	var err error
	if o.file != "" {
		plan, err = readConfig(o.file, stdin)
		if err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(o.timeout)*time.Second)
	defer cancel()
	w, out, err := s.inspectDeployment(ctx, name)
	if err != nil || plan == nil {
		return out, err
	}
	if sameJSON(plan["replicas"], 0) && out["selectorVerified"] != true {
		return nil, fail("UNSUPPORTED", "Scale to zero requires a verified Deployment and Pod label.")
	}
	if out["scalingRisk"] == true {
		return nil, fail("HPA_RISK", "Deployment is paused or autoscaling may interfere.")
	}
	patch, expected, err := rolloutPlan(w, plan)
	if err != nil {
		return nil, err
	}
	if _, changingDB := plan["database"]; changingDB && o.execute && (!sameJSON(out["replicas"], 0) || out["podsGone"] != true) {
		return nil, fail("INPUT", "Database switch requires zero replicas and verified Pod exit.")
	}
	// A successful preview never authorizes a different patch. Both requests
	// carry the original UID and resourceVersion tests, including after approval.
	return s.submitDeployment(ctx, name, w, plan, patch, expected, o.execute, nil, "app.rollout", out)
}

func (s *Session) submitDeployment(ctx context.Context, name string, w, plan Object, patch []Object, expected Object, execute bool, beforeWrite func() error, operation string, out Object) (Object, error) {
	verify := func(actual Object) bool {
		return s.matchesDeployment(name, actual) && at(actual, "metadata", "uid") == plan["uid"] && sameJSON(actual["spec"], expected) &&
			sameJSON(at(actual, "metadata", "labels"), at(w, "metadata", "labels")) &&
			sameJSON(at(actual, "metadata", "annotations"), at(w, "metadata", "annotations"))
	}
	response, err := s.rolloutTerminal(ctx, name, patch, false)
	if err != nil {
		return nil, err
	}
	if !verify(response[0]) {
		return nil, fail("PROTOCOL", "Server dry-run returned a different Deployment or configuration. No write sent.")
	}
	if execute {
		if beforeWrite != nil {
			if err := beforeWrite(); err != nil {
				return nil, err
			}
		}
		response, err = s.rolloutTerminal(ctx, name, patch, true)
		if err != nil || !verify(response[0]) || at(response[0], "metadata", "resourceVersion") == plan["resourceVersion"] {
			return nil, fail("WRITE_UNVERIFIED", "Rollout could not be verified. Inspect before any further write.")
		}
	}
	actual := response[0]
	paths := []string{}
	for _, op := range patch[2:] {
		paths = append(paths, str(op["path"]))
	}
	return Object{"operation": operation, "before": out, "paths": paths, "plan": plan, "executed": execute, "serverDryRun": true, "resourceVersion": at(actual, "metadata", "resourceVersion")}, nil
}
