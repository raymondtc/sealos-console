package console

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const registryRepositories = "/api/v1/repositories"

var registryName = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*$`)
var registryTag = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

type imageRegistry struct {
	session   *Session
	namespace string
	origin    string
	host      string
	token     string
}

func registryCommandShape(pos []string) error {
	if len(pos) == 2 && (pos[1] == "status" || pos[1] == "list") {
		return nil
	}
	if len(pos) == 3 && (pos[1] == "get" || pos[1] == "create" || pos[1] == "guide") {
		return nil
	}
	return fail("INPUT", "Use registry status, list, get NAME, create NAME or guide NAME; use --help for flags.")
}

func (s *Session) openRegistry(namespace, uid string) (*imageRegistry, error) {
	apps, err := s.installedApps()
	if err != nil {
		return nil, err
	}
	var origin string
	for _, app := range apps {
		if at(app, "key") != "system-sealos-registry" {
			continue
		}
		if origin != "" {
			return nil, fail("PROTOCOL", "Desktop advertises more than one image registry service.")
		}
		origin, err = s.providerOrigin(str(at(app, "data", "url")))
		if err != nil {
			return nil, err
		}
	}
	if origin == "" {
		return nil, fail("UNSUPPORTED", "The image registry service is unavailable on this platform.")
	}
	config, err := s.HTTP.Send(origin, http.MethodGet, "/api/runtime/config", "", nil, false)
	if err != nil {
		return nil, err
	}
	if at(config, "dataSource") != "api" {
		return nil, fail("UNSUPPORTED", "The image registry service has no live API configured.")
	}
	host := strings.TrimSpace(str(at(config, "pullHost")))
	dns, port, hasPort := strings.Cut(host, ":")
	if !dnsName(dns) || (hasPort && !registryPort(port)) || (!hasPort && dns != "localhost" && !strings.Contains(dns, ".")) {
		return nil, fail("PROTOCOL", "Image registry returned an invalid Docker registry host.")
	}
	token, err := s.workspaceAppToken(namespace, uid)
	if err != nil {
		return nil, err
	}
	r := &imageRegistry{session: s, namespace: namespace, origin: origin, host: host, token: token}
	data, err := r.request(http.MethodGet, "/api/v1/user-context", nil)
	if err != nil {
		return nil, err
	}
	if at(data, "workspace_id") != namespace {
		return nil, fail("PROTOCOL", "Image registry confirmed a different workspace.")
	}
	return r, nil
}

func registryPort(port string) bool {
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535 && strconv.Itoa(n) == port
}

func (r *imageRegistry) request(method, path string, body any) (any, error) {
	httpClient := r.session.HTTP
	response, err := httpClient.request(httpClient.Client, r.origin, method, path, "", r.token, body)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	return decodeResponse(response, method, path, false)
}

func (r *imageRegistry) repository(name string) (string, error) {
	repository := r.namespace + "/" + strings.TrimPrefix(name, r.namespace+"/")
	if !registryName.MatchString(repository) || len(r.host)+1+len(repository) > 255 {
		return "", fail("INPUT", "Use a lowercase OCI repository name within the selected workspace.")
	}
	return repository, nil
}

func (r *imageRegistry) summary(name string, metadata any) Object {
	out := selectFields(metadata, "created_at", "updated_at", "image_count", "total_size_bytes")
	out["name"] = strings.TrimPrefix(name, r.namespace+"/")
	out["repository"] = name
	out["imagePrefix"] = r.host + "/" + name
	out["description"] = str(at(metadata, "annotation"))
	return out
}

func (r *imageRegistry) list(page, limit int) (Object, error) {
	query := url.Values{"page": {strconv.Itoa(page)}, "page_size": {strconv.Itoa(limit)}}
	data, err := r.request(http.MethodGet, registryRepositories+"?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	rows, ok := at(data, "items").([]any)
	pageSize, total := at(data, "page_size"), at(data, "total")
	if !ok || at(data, "page") != float64(page) || numeric(pageSize, "page_size", 1, 1000, true) != nil ||
		numeric(total, "total", 0, 1<<53-1, true) != nil || len(rows) > int(num(pageSize)) {
		return nil, fail("PROTOCOL", "Unexpected image repository list.")
	}
	items := []Object{}
	for _, row := range rows {
		name := str(at(row, "name"))
		if strings.HasPrefix(name, r.namespace+"/") && registryName.MatchString(name) {
			items = append(items, r.summary(name, row))
		}
	}
	out := Object{"namespace": r.namespace, "page": page, "pageSize": pageSize, "items": items}
	if num(total) > float64(page)*num(pageSize) {
		out["nextPage"] = page + 1
	}
	return out, nil
}

func (r *imageRegistry) get(name, tag string) (Object, error) {
	data, err := r.request(http.MethodGet, registryRepositories+"/"+name, nil)
	if err != nil {
		return nil, err
	}
	if at(data, "name") != name {
		return nil, fail("PROTOCOL", "Image registry returned a different repository.")
	}
	rows, ok := at(data, "images").([]any)
	if !ok {
		return nil, fail("PROTOCOL", "Unexpected image tag list.")
	}
	images := []Object{}
	prefix := r.host + "/" + name
	for _, row := range rows {
		version := str(at(row, "tag"))
		if tag != "" && version != tag {
			continue
		}
		entry := selectFields(row, "tag", "digest", "architecture", "size_bytes", "uploaded_at")
		if registryTag.MatchString(version) {
			entry["taggedImage"] = prefix + ":" + version
		}
		if pinned := prefix + "@" + str(at(row, "digest")); validImage(pinned) == nil {
			entry["deploymentImage"] = pinned
		}
		images = append(images, entry)
	}
	if tag != "" && len(images) == 0 {
		return nil, fail("NOT_FOUND", "The requested image tag does not exist in this repository.")
	}
	if tag != "" && len(images) > 1 {
		return nil, fail("PROTOCOL", "Image registry returned more than one record for the requested tag.")
	}
	out := r.summary(name, data)
	out["namespace"], out["images"] = r.namespace, images
	return out, nil
}

func (r *imageRegistry) create(name, description string, execute bool) (Object, error) {
	path := registryRepositories + "/" + name
	_, err := r.request(http.MethodGet, path, nil)
	if err == nil {
		return nil, fail("ALREADY_EXISTS", "Image repository already exists.")
	}
	var failure *Failure
	if !errors.As(err, &failure) || failure.Status != http.StatusNotFound || failure.Code == "PROTOCOL" {
		return nil, err
	}
	plan := Object{"operation": "registry.create", "namespace": r.namespace, "repository": name,
		"description": description, "imagePrefix": r.host + "/" + name, "executed": false}
	if !execute {
		return plan, nil
	}
	if _, err = r.request(http.MethodPost, registryRepositories, Object{"name": name, "annotation": description}); err != nil {
		return nil, err
	}
	data, err := r.request(http.MethodGet, path, nil)
	if err != nil || at(data, "name") != name || (description != "" && at(data, "annotation") != description) {
		return nil, fail("WRITE_UNVERIFIED", "Repository creation could not be verified. Inspect the repository before retrying.")
	}
	plan["executed"], plan["state"] = true, "created-and-visible"
	return plan, nil
}

func (r *imageRegistry) guide(repository, tag string) Object {
	image := r.host + "/" + repository + ":" + tag
	return Object{
		"namespace": r.namespace, "registryConsole": r.origin, "registryHost": r.host, "image": image,
		"access":           "Open Image Service → Access Keys for this workspace. Run Docker from a machine that can reach the registry host.",
		"dockerLogin":      `printf '%s' "$REGISTRY_PASSWORD" | docker login --username "$REGISTRY_USERNAME" --password-stdin ` + r.host,
		"dockerTag":        `docker tag "$LOCAL_IMAGE" ` + image,
		"dockerPush":       "docker push " + image,
		"dockerBuildxPush": `docker buildx build --platform "$TARGET_PLATFORM" --tag ` + image + " --push .",
		"deploy":           "After pushing, use registry get NAME --tag TAG and pass deploymentImage to the app command.",
	}
}

func runRegistry(s *Session, o options, pos []string) (Object, error) {
	command := pos[1]
	if o.execute && (command != "create" || o.dryRun) {
		return nil, fail("INPUT", "--execute applies only to registry create and cannot be combined with --dry-run.")
	}
	if o.tag != "" && command != "get" && command != "guide" {
		return nil, fail("INPUT", "--tag applies only to registry get and registry guide.")
	}
	if o.description != "" && command != "create" {
		return nil, fail("INPUT", "--description applies only to registry create.")
	}
	if (o.tag != "" && !registryTag.MatchString(o.tag)) || (command == "guide" && o.tag == "") {
		return nil, fail("INPUT", "Provide a valid OCI tag using --tag.")
	}
	if command == "list" && (o.page < 1 || o.limit < 1 || o.limit > 1000) {
		return nil, fail("INPUT", "Use a positive --page and a --limit between 1 and 1000.")
	}
	namespace, uid, err := s.selectWorkspace(o.workspace, command == "create")
	if err != nil {
		return nil, err
	}
	r, err := s.openRegistry(namespace, uid)
	if err != nil {
		return nil, err
	}
	switch command {
	case "status":
		return Object{"namespace": namespace, "registryConsole": r.origin, "registryHost": r.host}, nil
	case "list":
		return r.list(o.page, o.limit)
	}
	name, err := r.repository(pos[2])
	if err != nil {
		return nil, err
	}
	switch command {
	case "create":
		return r.create(name, strings.TrimSpace(o.description), o.execute)
	case "guide":
		return r.guide(name, o.tag), nil
	default:
		return r.get(name, o.tag)
	}
}
