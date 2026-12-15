package console

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"strings"
	"time"
)

const secretFileLimit = 1 << 20

func readSecretFile(filename string) ([]byte, error) {
	invalid := fail("INPUT", "Expected a nonempty regular 0600 secret file of at most 1 MiB, without symlinks.")
	info, err := os.Lstat(filename)
	if err != nil || info.Mode() != 0600 || info.Size() < 1 || info.Size() > secretFileLimit {
		return nil, invalid
	}
	f, err := os.Open(filename)
	if err != nil {
		return nil, invalid
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || opened.Mode() != 0600 || !os.SameFile(info, opened) {
		return nil, invalid
	}
	b, err := io.ReadAll(io.LimitReader(f, secretFileLimit+1))
	if err != nil || int64(len(b)) != info.Size() {
		return nil, invalid
	}
	return b, nil
}

// Creating a previously missing Secret can activate optional references even
// before the Deployment patch succeeds. Reject those anywhere in this Pod.
func referencesSecret(v any, name string) bool {
	switch x := v.(type) {
	case Object:
		for k, child := range x {
			if (k == "secretName" && child == name) || (strings.Contains(strings.ToLower(k), "secret") && at(child, "name") == name) {
				return true
			}
			if k == "imagePullSecrets" {
				for _, ref := range arr(child) {
					if at(ref, "name") == name {
						return true
					}
				}
			}
			if referencesSecret(child, name) {
				return true
			}
		}
	case []any:
		for _, item := range x {
			if referencesSecret(item, name) {
				return true
			}
		}
	}
	return false
}

func secretFilePlan(w, p Object) ([]Object, Object, error) {
	required := []string{"uid", "resourceVersion", "container", "secretName", "key", "mountPath", "env"}
	name, key, mount, env, target := str(p["secretName"]), str(p["key"]), str(p["mountPath"]), str(p["env"]), str(p["container"])
	if checkFields(p, append(required, "containers", "initContainers"), required) != nil || validName(name) != nil || !dnsName(target) || strings.Contains(target, ".") ||
		!regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,253}$`).MatchString(key) || key == "." || strings.HasPrefix(key, "..") ||
		!regexp.MustCompile(`^/[a-zA-Z0-9_./-]+$`).MatchString(mount) || path.Clean(mount) != mount ||
		!regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`).MatchString(env) {
		return nil, nil, fail("INPUT", "Invalid secret-file plan. Specify uid, resourceVersion, container, secretName, key, absolute mountPath and env, plus optional image edits.")
	}
	patch, spec, err := rolloutChanges(w, p, true)
	if err != nil {
		return nil, nil, err
	}
	pod := obj(at(spec, "template", "spec"))
	i, c, err := rolloutEntry(pod["containers"], target)
	if err != nil {
		return nil, nil, err
	}
	conflict := fail("CONFLICT", "Secret reference, volume, mount path or environment variable already in use.")
	if referencesSecret(pod, name) {
		return nil, nil, conflict
	}
	for _, v := range arr(pod["volumes"]) {
		if at(v, "name") == name {
			return nil, nil, conflict
		}
	}
	for _, e := range arr(c["env"]) {
		if at(e, "name") == env {
			return nil, nil, conflict
		}
	}
	for _, group := range []string{"containers", "initContainers", "ephemeralContainers"} {
		for j, row := range arr(pod[group]) {
			for _, m := range arr(at(row, "volumeMounts")) {
				if at(m, "name") == name {
					return nil, nil, conflict
				}
				if group == "containers" && j == i {
					old := path.Clean(str(at(m, "mountPath")))
					if old == "/" || strings.HasPrefix(old+"/", mount+"/") || strings.HasPrefix(mount+"/", old+"/") {
						return nil, nil, conflict
					}
				}
			}
		}
	}
	add := func(parent Object, base, field string, item Object) error {
		dest := base + field
		var value any = []Object{item}
		if old, exists := parent[field]; exists {
			if arr(old) == nil {
				return fail("PROTOCOL", "Invalid Deployment array.")
			}
			dest += "/-"
			value = item
		}
		patch = append(patch, Object{"op": "add", "path": dest, "value": value})
		parent[field] = append(arr(parent[field]), item)
		return nil
	}
	base := fmt.Sprintf("%scontainers/%d/", podPath, i)
	volume := Object{"name": name, "secret": Object{"secretName": name, "defaultMode": 0444, "items": []Object{{"key": key, "path": key}}}}
	if err = add(pod, podPath, "volumes", volume); err != nil {
		return nil, nil, err
	}
	if err = add(c, base, "volumeMounts", Object{"name": name, "mountPath": mount, "subPath": key, "readOnly": true}); err != nil {
		return nil, nil, err
	}
	if err = add(c, base, "env", Object{"name": env, "value": mount}); err != nil {
		return nil, nil, err
	}
	return patch, spec, nil
}

func (s *Session) appSecretFile(name string, o options, stdin io.Reader) (Object, error) {
	if o.timeout <= 0 || o.execute && o.dryRun || o.secretFile == "" || o.replicas != -1 || o.resourceVersion != "" || o.image != "" || o.container != "" || o.wait != 0 || len(o.command) > 0 {
		return nil, fail("INPUT", "Use app secret-file NAME --file PLAN.json --secret-file PATH [--dry-run | --execute].")
	}
	p, err := readConfig(o.file, stdin)
	if err != nil {
		return nil, err
	}
	data, err := readSecretFile(o.secretFile)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(o.timeout)*time.Second)
	defer cancel()

	w, before, err := s.inspectDeployment(ctx, name)
	if err != nil {
		return nil, err
	}
	if before["scalingRisk"] == true {
		return nil, fail("HPA_RISK", "Deployment is paused or autoscaling may interfere.")
	}
	patch, spec, err := secretFilePlan(w, p)
	if err != nil {
		return nil, err
	}
	// A refreshed concurrency token does not change the desired configuration.
	identity := obj(clone(p))
	delete(identity, "resourceVersion")
	raw, _ := json.Marshal(identity)
	label := fmt.Sprintf("%x", sha256.Sum256(raw))[:48]
	encoded := base64.StdEncoding.EncodeToString(data)
	payload := fmt.Sprintf("%x:", sha256.Sum256([]byte(encoded))) + encoded
	check := func(action string) (string, error) {
		return s.secretTerminal(ctx, str(p["secretName"]), str(p["key"]), label, payload, action)
	}
	state, err := check("preview")
	if err != nil {
		return nil, err
	}
	write := func() error {
		action := "create"
		if state == "existing" {
			action = "existing"
		}
		_, err := check(action)
		if err != nil {
			return fail("WRITE_UNVERIFIED", "Secret creation or verification failed. Deployment patch withheld. Inspect before retrying.")
		}
		return nil
	}
	result, err := s.submitDeployment(ctx, name, w, p, patch, spec, o.execute, write, "app.secret-file", before)
	if err != nil {
		return nil, err
	}
	result["secretExisted"] = state == "existing"
	return result, nil
}

// The outer shell is replaced before sending any payload. Only the fixed
// receiver runs on this tty. A failed stty never generates an upload ACK.
// Keep kubectl's template output in a shell variable, including on conflicts.
// printf must be a builtin so no payload can enter a process argument.
const secretReceiver = `set +x
exec 2>/dev/null
set -eu
unset buf line data actual sum
n=$1 ns=$2 name=$3 key=$4 plan=$5 mode=$6
[ "$(command -v printf)" = printf ] || exit 1
stty -echo -echonl -opost -icanon min 1 time 0 icrnl -igncr || exit 1
printf '\036%s-start\037' "$n"
receive(){
i=0
buf=
while :; do
 printf '\036%s-ack:%s\037' "$n" "$i"
 IFS= read -r line || exit 1
 [ "$i" -lt "$7" ] || break
 i=$((i+1))
 case "$line" in "$i:"*) buf=$buf${line#*:};; *) exit 1;; esac
done
[ "$line" = "$n-end" ] || exit 1
data=${buf#*:}
sum=$(printf %s "$data" | sha256sum) || exit 1
case "$sum" in "${buf%%:*} "*) ;; *) exit 1;; esac
template='{{if and (eq .kind "Secret") (eq .metadata.name "'$name'") (eq .metadata.namespace "'$ns'") (not .metadata.deletionTimestamp) (not .metadata.annotations) (not .metadata.ownerReferences) (eq (index .metadata.labels "sealos-console.io/secret-file") "'$plan'") (eq .type "Opaque") (eq .immutable true) (eq (len .data) 1)}}{{index .data "'$key'"}}{{end}}'
k(){ kubectl -n "$ns" "$@" </dev/null; }
if [ "$mode" = preview ]; then
 found=$(k get secret "$name" --ignore-not-found -o name) || exit 1
 if [ -n "$found" ]; then mode=existing; fi
fi
if [ "$mode" = existing ]; then
 actual=$(k get secret "$name" -o go-template="$template") || exit 1
else
 set -- create -f - -o go-template="$template"
 if [ "$mode" = preview ]; then set -- "$@" --dry-run=server; fi
 actual=$(printf '{"apiVersion":"v1","kind":"Secret","metadata":{"name":"%s","namespace":"%s","labels":{"sealos-console.io/secret-file":"%s"}},"type":"Opaque","immutable":true,"data":{"%s":"%s"}}' "$name" "$ns" "$plan" "$key" "$data" | kubectl -n "$ns" "$@") || exit 1
fi
case "$actual" in "$data") printf %s "$mode";; *) exit 1;; esac
}
code=0
(receive "$@") || code=$?
printf '\036%s-exit:%s\037' "$n" "$code"
`

func (s *Session) secretTerminal(ctx context.Context, name, key, label, payload, action string) (string, error) {
	nonce, err := devboxNonce()
	if err != nil {
		return "", err
	}
	upload := terminalUpload{encoded: payload, quiet: true}
	// All positional parameters are validated DNS labels, a Secret key, or
	// internally generated constants. Neither file data nor its hash is here.
	line := secretCommand(nonce, s.Namespace, name, key, label, action, upload.chunks())
	if len(line) > 3800 {
		return "", fail("INPUT", "Secret command exceeds the Terminal input limit.")
	}
	endpoint, err := s.openAppTerminal(ctx)
	if err != nil {
		return "", err
	}
	result, err := s.runTerminal(ctx, endpoint, nonce, []byte(line), &upload)
	if err != nil {
		return "", err
	}
	state := string(result.data)
	if result.code != 0 || (state != action && !(action == "preview" && state == "existing")) {
		return "", fail("TERMINAL", "Secret command failed or existing Secret did not match. Output withheld.")
	}
	return state, nil
}

func secretCommand(nonce, namespace, name, key, label, action string, chunks int) string {
	return fmt.Sprintf("0 exec sh -c \"$(printf '%%s' '%s' | base64 -d)\" sh %s %s %s %s %s %s %d\r", base64.StdEncoding.EncodeToString([]byte(secretReceiver)), nonce, namespace, name, key, label, action, chunks)
}
