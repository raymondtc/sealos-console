package console

import (
	"net/url"
	"strconv"
	"time"
)

const appScaleBlocked = "Scale execution is available only against the local mock. The upstream update handler can delete app-labeled PVCs before applying the Deployment patch."

func (o Operations) deploymentDetail(name string) (deployment, hpa Object, err error) {
	if err = validName(name); err != nil {
		return
	}
	data, err := o.call("applaunchpad", "GET", "/api/v1alpha/getAppByAppName?appName="+url.QueryEscape(name), nil, true)
	if err != nil {
		return
	}
	rows, ok := data.([]any)
	if !ok {
		err = fail("PROTOCOL", "Console did not return Deployment and HPA resources.")
		return
	}
	for _, row := range rows {
		kind := str(at(row, "kind"))
		switch kind {
		case "Deployment", "StatefulSet", "HorizontalPodAutoscaler":
			if at(row, "metadata", "name") != name || at(row, "metadata", "namespace") != o.Namespace {
				return nil, nil, fail("PROTOCOL", "Console detail contained a different app or workspace.")
			}
		}
		switch kind {
		case "Deployment":
			if deployment != nil {
				return nil, nil, fail("PROTOCOL", "Console returned duplicate Deployments.")
			}
			deployment = obj(row)
		case "StatefulSet":
			return nil, nil, fail("UNSUPPORTED", "This command requires a Deployment.")
		case "HorizontalPodAutoscaler":
			if hpa != nil {
				return nil, nil, fail("PROTOCOL", "Console returned duplicate autoscalers.")
			}
			hpa = obj(row)
		}
	}
	if deployment == nil {
		err = fail("NOT_FOUND", "Console detail did not contain the Deployment.")
	}
	return
}

func hpaConfigurationRisk(deployment Object) bool {
	const prefix = "deploy.cloud.sealos.io/"
	annotations := obj(at(deployment, "metadata", "annotations"))
	if annotations[prefix+"pause"] != nil {
		return true
	}
	minReplicas, maxReplicas := annotations[prefix+"minReplicas"], annotations[prefix+"maxReplicas"]
	if minReplicas == nil && maxReplicas == nil {
		return false
	}
	minimum, minErr := strconv.Atoi(str(minReplicas))
	maximum, maxErr := strconv.Atoi(str(maxReplicas))
	return minErr != nil || maxErr != nil || minimum != maximum || minimum < 0
}

func (o Operations) inspectDeployment(name string) (Object, error) {
	w, hpa, err := o.deploymentDetail(name)
	if err != nil {
		return nil, err
	}
	pod := obj(at(w, "spec", "template", "spec"))
	app := Object{
		"name": name, "namespace": o.Namespace, "uid": at(w, "metadata", "uid"), "resourceVersion": at(w, "metadata", "resourceVersion"),
		"kind": "Deployment", "replicas": at(w, "spec", "replicas"), "containers": inspectedContainers(pod["containers"]),
		"initContainers": inspectedContainers(pod["initContainers"]),
	}
	scaling := Object{"sameNamePresent": hpa != nil, "workloadScalingHint": hpaConfigurationRisk(w)}
	if hpa != nil {
		target := at(hpa, "spec", "scaleTargetRef")
		scaling["target"] = Object{"kind": at(target, "kind"), "name": at(target, "name")}
		scaling["minReplicas"], scaling["maxReplicas"] = at(hpa, "spec", "minReplicas"), at(hpa, "spec", "maxReplicas")
		scaling["currentReplicas"], scaling["desiredReplicas"] = at(hpa, "status", "currentReplicas"), at(hpa, "status", "desiredReplicas")
	}
	app["hpa"] = scaling
	return app, nil
}

func inspectedContainers(containers any) []Object {
	out := []Object{}
	for _, container := range arr(containers) {
		mounts, refs, variables := []Object{}, []Object{}, []string{}
		for _, mount := range arr(at(container, "volumeMounts")) {
			projected := Object{"name": at(mount, "name"), "mountPath": at(mount, "mountPath"), "readOnly": at(mount, "readOnly") == true}
			if subPath := str(at(mount, "subPath")); subPath != "" {
				projected["subPath"] = subPath
			}
			if subPath := str(at(mount, "subPathExpr")); subPath != "" {
				projected["subPathExpr"] = subPath
			}
			mounts = append(mounts, projected)
		}
		for _, env := range arr(at(container, "env")) {
			name := str(at(env, "name"))
			variables = append(variables, name)
			for _, kind := range []string{"secretKeyRef", "configMapKeyRef", "fieldRef", "resourceFieldRef"} {
				if ref := at(env, "valueFrom", kind); ref != nil {
					projected := Object{"variable": name, "kind": kind}
					for _, key := range []string{"name", "key", "fieldPath", "resource", "containerName", "optional"} {
						if value := at(ref, key); value != nil {
							projected[key] = value
						}
					}
					refs = append(refs, projected)
				}
			}
		}
		for _, env := range arr(at(container, "envFrom")) {
			for _, kind := range []string{"configMapRef", "secretRef"} {
				if ref := at(env, kind); ref != nil {
					refs = append(refs, Object{"kind": kind, "name": at(ref, "name"), "prefix": str(at(env, "prefix"))})
				}
			}
		}
		out = append(out, Object{"name": at(container, "name"), "image": at(container, "image"), "volumeMounts": mounts,
			"environmentNames": variables, "environmentReferences": refs})
	}
	return out
}

func (o Operations) scaleDeployment(name string, flags options, localMock bool, wait time.Duration) (Object, error) {
	if flags.replicas < 0 || flags.replicas > 2 || flags.execute && (flags.resourceVersion == "" || flags.dryRun) {
		return nil, fail("INPUT", "Use --replicas 0, 1 or 2. Execution requires --resource-version and cannot use --dry-run.")
	}
	if flags.execute && !localMock {
		return nil, fail("UNSUPPORTED", appScaleBlocked)
	}
	before, hpa, err := o.deploymentDetail(name)
	if err != nil {
		return nil, err
	}
	if err := managedAppWorkload(before); err != nil {
		return nil, err
	}
	uid, version := str(at(before, "metadata", "uid")), str(at(before, "metadata", "resourceVersion"))
	if uid == "" || version == "" {
		return nil, fail("PROTOCOL", "Deployment has no UID or resource version.")
	}
	if flags.resourceVersion != "" && flags.resourceVersion != version {
		return nil, fail("CONFLICT", "Deployment resource version differs from --resource-version.")
	}
	if hpa != nil || hpaConfigurationRisk(before) {
		return nil, fail("HPA_RISK", "Console reports an HPA or autoscaling/pause settings for this Deployment.")
	}
	if flags.replicas == 0 &&
		(at(before, "spec", "selector", "matchLabels", "app") != name || at(before, "spec", "template", "metadata", "labels", "app") != name) {
		return nil, fail("UNSUPPORTED", "Scale to zero requires the app label on both the Deployment selector and Pod template.")
	}

	if n, ok := at(before, "spec", "replicas").(float64); !ok || n < 0 {
		return nil, fail("PROTOCOL", "Console did not return the Deployment replica count.")
	}
	plan := Object{"operation": "app.scale", "name": name, "namespace": o.Namespace, "uid": uid, "resourceVersion": version,
		"replicasBefore": at(before, "spec", "replicas"), "replicas": flags.replicas, "executed": false, "executionScope": "local-mock"}
	if !flags.execute {
		return plan, nil
	}

	expected := obj(clone(before["spec"]))
	expected["replicas"] = flags.replicas
	if !sameJSON(before["spec"], expected) {
		patch := Object{"metadata": Object{"name": name, "namespace": o.Namespace, "resourceVersion": version},
			"spec": Object{"replicas": flags.replicas}}
		body := Object{"appName": name, "patch": []Object{{"type": "patch", "kind": "Deployment", "value": patch}}}
		if _, err := o.call("applaunchpad", "POST", updateAppPath, body, true); err != nil {
			return nil, err
		}
		plan["executed"] = true
	}
	if flags.replicas == 0 && wait == 0 {
		wait = 120 * time.Second
	}
	end := time.Now().Add(wait)
	verify := func() (Object, error) {
		current, autoscaler, err := o.deploymentDetail(name)
		if err != nil || at(current, "metadata", "uid") != uid || !sameJSON(current["spec"], expected) ||
			!sameJSON(at(current, "metadata", "annotations"), at(before, "metadata", "annotations")) ||
			!sameJSON(at(current, "metadata", "labels"), at(before, "metadata", "labels")) {
			return nil, fail("WRITE_UNVERIFIED", "Deployment identity or configuration could not be verified after scaling.")
		}
		if autoscaler != nil || hpaConfigurationRisk(current) {
			return nil, fail("HPA_RISK", "Autoscaling appeared during verification. No further scale request was sent.")
		}
		return current, nil
	}
	for {
		current, err := verify()
		if err != nil {
			return nil, err
		}
		plan["resourceVersion"] = at(current, "metadata", "resourceVersion")
		plan["state"] = "configuration-observed"
		if wait == 0 {
			return plan, nil
		}
		if observedDeploymentScale(current, flags.replicas) {
			if flags.replicas > 0 {
				plan["state"] = "ready"
				return plan, nil
			}
			pods, err := o.pods("app", name)
			if err != nil {
				return nil, err
			}
			if len(pods) == 0 {
				// Read the Deployment again after the empty Pod list so a
				// concurrent change cannot turn that list into a stale success.
				final, err := verify()
				if err != nil {
					return nil, err
				}
				if observedDeploymentScale(final, 0) {
					plan["resourceVersion"], plan["state"], plan["remainingPods"] = at(final, "metadata", "resourceVersion"), "stopped", 0
					return plan, nil
				}
			}
		}
		if !time.Now().Before(end) {
			return nil, fail("WAIT_TIMEOUT", "Deployment and Pod inventory did not reach the requested scale. No retry or rollback sent.")
		}
		sleepUntil(end)
	}
}

func observedDeploymentScale(work Object, replicas int) bool {
	status := obj(work["status"])
	generation := num(at(work, "metadata", "generation"))
	if generation <= 0 || num(status["observedGeneration"]) < generation {
		return false
	}
	for _, name := range []string{"replicas", "readyReplicas", "updatedReplicas", "availableReplicas", "terminatingReplicas"} {
		expected := float64(replicas)
		if name == "terminatingReplicas" {
			expected = 0
		}
		value, present := status[name]
		if !present && expected == 0 {
			continue
		}
		if count, valid := value.(float64); !valid || count != expected {
			return false
		}
	}
	return true
}
