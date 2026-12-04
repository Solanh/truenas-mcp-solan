package tools

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/truenas/truenas-mcp/mcp"
	"github.com/truenas/truenas-mcp/truenas"
)

var targetOCILabelKeys = []string{
	"org.opencontainers.image.revision",
	"org.opencontainers.image.source",
	"org.opencontainers.image.version",
}

type appImageRecord struct {
	ID              string
	RepoTags        []string
	RepoDigests     []string
	ParsedRepoTags  []parsedRepoTag
	Created         string
	Size            int64
	Dangling        bool
	UpdateAvailable *bool
	Labels          map[string]string
}

type parsedRepoTag struct {
	Reference         string `json:"reference"`
	Image             string `json:"image"`
	Tag               string `json:"tag"`
	Registry          string `json:"registry"`
	CompleteTag       string `json:"complete_tag"`
	ReferenceIsDigest bool   `json:"reference_is_digest"`
}

type appContainerImageDetail struct {
	ServiceName                string            `json:"service_name"`
	ContainerID                string            `json:"container_id,omitempty"`
	ContainerState             string            `json:"container_state,omitempty"`
	ConfiguredImage            string            `json:"configured_image,omitempty"`
	ContainerImageReference    string            `json:"container_image_reference,omitempty"`
	ImageID                    string            `json:"image_id,omitempty"`
	ImageMatchMethod           string            `json:"image_match_method"`
	MultipleLocalImagesForRepo bool              `json:"multiple_local_images_for_repo,omitempty"`
	RepoTags                   []string          `json:"repo_tags,omitempty"`
	RepoDigests                []string          `json:"repo_digests,omitempty"`
	OCILabels                  map[string]string `json:"oci_labels,omitempty"`
	ImageCreated               string            `json:"image_created,omitempty"`
	ImageSizeBytes             int64             `json:"image_size_bytes,omitempty"`
	ImageUpdateAvailable       *bool             `json:"image_update_available,omitempty"`
	ContainerStartedAt         string            `json:"container_started_at,omitempty"`
	UnavailableFields          map[string]string `json:"unavailable_fields,omitempty"`
}

func registerAppImageInspectionTools(r *Registry) {
	r.tools["get_app_image_details"] = Tool{
		Definition: mcp.Tool{
			Name:        "get_app_image_details",
			Description: "Inspect image and container build details for a TrueNAS app (service name, configured image reference, image ID/digest, repo digests, OCI labels when exposed, image created time, and container start time when exposed). Strictly read-only.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"app_name": map[string]interface{}{
						"type":        "string",
						"description": "TrueNAS application name",
					},
				},
				"required": []string{"app_name"},
			},
		},
		Handler: handleGetAppImageDetails,
	}
}

func handleGetAppImageDetails(client *truenas.Client, args map[string]interface{}) (string, error) {
	appName, err := requiredString(args, "app_name")
	if err != nil {
		return "", err
	}

	appResult, err := client.Call(
		"app.query",
		[]interface{}{[]interface{}{"name", "=", appName}},
		map[string]interface{}{
			"limit": 1,
			"extra": map[string]interface{}{"retrieve_config": true},
		},
	)
	if err != nil {
		return "", fmt.Errorf("failed to query app %q: %w", appName, err)
	}
	var apps []map[string]interface{}
	if err := json.Unmarshal(appResult, &apps); err != nil {
		return "", fmt.Errorf("failed to parse app query: %w", err)
	}
	if len(apps) == 0 {
		return "", fmt.Errorf("app not found: %s", appName)
	}
	app := apps[0]
	methodsUsed := []string{"app.query"}

	appState := stringField(app, "state")
	customApp, _ := app["custom_app"].(bool)
	configuredImages := extractConfiguredServiceImages(client, app["config"])
	containerDetails := extractContainerDetails(app)

	if len(containerDetails) == 0 && !strings.EqualFold(appState, "STOPPED") {
		if fallback, ok := fetchFallbackContainerDetails(client, appName); ok {
			containerDetails = fallback
			methodsUsed = append(methodsUsed, "app.container_ids")
		}
	}

	images, imageQueryErr := queryCachedAppImages(client)
	methodsUsed = append(methodsUsed, "app.image.query")

	details := buildContainerImageDetails(client, appState, containerDetails, configuredImages, images, imageQueryErr)
	limitations := summarizeImageInspectionLimitations(appState, details, imageQueryErr)

	response := map[string]interface{}{
		"app_name":                appName,
		"app_state":               appState,
		"custom_app":              customApp,
		"app_version":             stringField(app, "version"),
		"human_version":           stringField(app, "human_version"),
		"image_updates_available": boolField(app, "image_updates_available"),
		"container_count":         len(details),
		"containers":              details,
		"middleware_methods_used": methodsUsed,
	}
	if len(limitations) > 0 {
		response["limitations"] = limitations
	}
	return marshalJSON(response)
}

func extractConfiguredServiceImages(client *truenas.Client, rawConfig interface{}) map[string]string {
	result := map[string]string{}
	configMap, ok := rawConfig.(map[string]interface{})
	if !ok {
		return result
	}
	services, ok := configMap["services"].(map[string]interface{})
	if !ok {
		return result
	}
	for serviceName, rawService := range services {
		serviceMap, ok := rawService.(map[string]interface{})
		if !ok {
			continue
		}
		if image := strings.TrimSpace(stringField(serviceMap, "image")); image != "" {
			result[serviceName] = client.SanitizeLogText(image)
		}
	}
	return result
}

func extractContainerDetails(app map[string]interface{}) []map[string]interface{} {
	workloads, ok := app["active_workloads"].(map[string]interface{})
	if !ok {
		return nil
	}
	rawList, ok := workloads["container_details"].([]interface{})
	if !ok {
		return nil
	}
	containers := make([]map[string]interface{}, 0, len(rawList))
	for _, item := range rawList {
		if m, ok := item.(map[string]interface{}); ok {
			containers = append(containers, m)
		}
	}
	return containers
}

func fetchFallbackContainerDetails(client *truenas.Client, appName string) ([]map[string]interface{}, bool) {
	raw, err := client.Call("app.container_ids", appName, map[string]interface{}{"alive_only": false})
	if err != nil {
		return nil, false
	}
	var containerMap map[string]interface{}
	if err := json.Unmarshal(raw, &containerMap); err != nil {
		return nil, false
	}
	containers := make([]map[string]interface{}, 0, len(containerMap))
	for id, item := range containerMap {
		m, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		if stringField(m, "id") == "" {
			copyMap := make(map[string]interface{}, len(m)+1)
			for k, v := range m {
				copyMap[k] = v
			}
			copyMap["id"] = id
			m = copyMap
		}
		containers = append(containers, m)
	}
	return containers, true
}

func queryCachedAppImages(client *truenas.Client) ([]appImageRecord, string) {
	raw, err := client.Call(
		"app.image.query",
		[]interface{}{},
		map[string]interface{}{
			"extra": map[string]interface{}{"parse_tags": true},
		},
	)
	if err != nil {
		return nil, client.SanitizeLogText(err.Error())
	}
	var rawImages []map[string]interface{}
	if err := json.Unmarshal(raw, &rawImages); err != nil {
		return nil, fmt.Sprintf("failed to parse app.image.query response: %v", err)
	}
	images := make([]appImageRecord, 0, len(rawImages))
	for _, item := range rawImages {
		images = append(images, parseAppImageRecord(client, item))
	}
	return images, ""
}

func parseAppImageRecord(client *truenas.Client, item map[string]interface{}) appImageRecord {
	record := appImageRecord{
		ID:          client.SanitizeLogText(stringField(item, "id")),
		RepoTags:    sanitizeStringSlice(client, stringSliceField(item, "repo_tags")),
		RepoDigests: sanitizeStringSlice(client, stringSliceField(item, "repo_digests")),
		Created:     client.SanitizeLogText(stringField(item, "created")),
		Labels:      extractOCILabels(client, item),
	}
	if size, ok := int64Field(item, "size"); ok {
		record.Size = size
	}
	if dangling, ok := item["dangling"].(bool); ok {
		record.Dangling = dangling
	}
	if updateAvail, ok := item["update_available"].(bool); ok {
		val := updateAvail
		record.UpdateAvailable = &val
	}
	if rawParsed, ok := item["parsed_repo_tags"].([]interface{}); ok {
		for _, entry := range rawParsed {
			if encoded, err := json.Marshal(entry); err == nil {
				var parsed parsedRepoTag
				if err := json.Unmarshal(encoded, &parsed); err == nil {
					parsed.Reference = client.SanitizeLogText(parsed.Reference)
					parsed.CompleteTag = client.SanitizeLogText(parsed.CompleteTag)
					record.ParsedRepoTags = append(record.ParsedRepoTags, parsed)
				}
			}
		}
	}
	return record
}

func buildContainerImageDetails(
	client *truenas.Client,
	appState string,
	containerDetails []map[string]interface{},
	configuredImages map[string]string,
	images []appImageRecord,
	imageQueryErr string,
) []appContainerImageDetail {
	details := make([]appContainerImageDetail, 0)
	seenServices := map[string]bool{}

	for _, c := range containerDetails {
		serviceName := client.SanitizeLogText(firstNonEmpty(stringField(c, "service_name"), stringField(c, "service")))
		if serviceName != "" {
			seenServices[serviceName] = true
		}
		containerID := client.SanitizeLogText(stringField(c, "id"))
		containerState := client.SanitizeLogText(stringField(c, "state"))
		containerImageRef := client.SanitizeLogText(stringField(c, "image"))
		configuredImage := configuredImages[serviceName]
		if configuredImage == "" {
			configuredImage = containerImageRef
		}

		directImageID := client.SanitizeLogText(firstNonEmpty(
			stringField(c, "image_id"),
			stringField(c, "ImageID"),
			stringField(c, "image_sha"),
		))
		startedAt := client.SanitizeLogText(firstNonEmpty(
			stringField(c, "started_at"),
			stringField(c, "StartedAt"),
		))
		containerLabels := extractOCILabels(client, c)

		lookupRef := containerImageRef
		if lookupRef == "" {
			lookupRef = configuredImage
		}

		detail := buildSingleContainerDetail(
			serviceName,
			containerID,
			containerState,
			configuredImage,
			containerImageRef,
			directImageID,
			startedAt,
			containerLabels,
			lookupRef,
			images,
			imageQueryErr,
		)
		details = append(details, detail)
	}

	// Include configured compose services that have no container entry (e.g. stopped app).
	missingServices := make([]string, 0)
	for serviceName := range configuredImages {
		if !seenServices[serviceName] {
			missingServices = append(missingServices, serviceName)
		}
	}
	sort.Strings(missingServices)
	for _, serviceName := range missingServices {
		configuredImage := configuredImages[serviceName]
		state := "not_created"
		if strings.EqualFold(appState, "STOPPED") {
			state = "stopped"
		}
		details = append(details, buildSingleContainerDetail(
			serviceName,
			"",
			state,
			configuredImage,
			"",
			"",
			"",
			nil,
			configuredImage,
			images,
			imageQueryErr,
		))
	}

	sort.Slice(details, func(i, j int) bool {
		if details[i].ServiceName != details[j].ServiceName {
			return details[i].ServiceName < details[j].ServiceName
		}
		return details[i].ContainerID < details[j].ContainerID
	})
	return details
}

func buildSingleContainerDetail(
	serviceName string,
	containerID string,
	containerState string,
	configuredImage string,
	containerImageRef string,
	directImageID string,
	startedAt string,
	containerLabels map[string]string,
	lookupRef string,
	images []appImageRecord,
	imageQueryErr string,
) appContainerImageDetail {
	detail := appContainerImageDetail{
		ServiceName:        serviceName,
		ContainerID:        containerID,
		ContainerState:     containerState,
		ConfiguredImage:    configuredImage,
		ContainerStartedAt: startedAt,
		ImageMatchMethod:   "unmatched",
	}
	if containerImageRef != "" && containerImageRef != configuredImage {
		detail.ContainerImageReference = containerImageRef
	}

	matched, matchMethod, multipleRepoImages := matchImageRecord(directImageID, lookupRef, images)
	if directImageID != "" && matchMethod == "unmatched" {
		detail.ImageID = directImageID
		detail.ImageMatchMethod = "container_image_id"
	}
	if matched != nil {
		detail.ImageID = matched.ID
		detail.ImageMatchMethod = matchMethod
		detail.MultipleLocalImagesForRepo = multipleRepoImages
		if len(matched.RepoTags) > 0 {
			detail.RepoTags = matched.RepoTags
		}
		if len(matched.RepoDigests) > 0 {
			detail.RepoDigests = matched.RepoDigests
		}
		detail.ImageCreated = matched.Created
		detail.ImageSizeBytes = matched.Size
		detail.ImageUpdateAvailable = matched.UpdateAvailable
	}

	mergedLabels := map[string]string{}
	if matched != nil {
		for k, v := range matched.Labels {
			mergedLabels[k] = v
		}
	}
	for k, v := range containerLabels {
		mergedLabels[k] = v
	}
	if len(mergedLabels) > 0 {
		detail.OCILabels = mergedLabels
	}

	unavailable := map[string]string{}
	if detail.ImageID == "" {
		if imageQueryErr != "" {
			unavailable["image_id"] = "app.image.query failed: " + imageQueryErr
		} else if lookupRef == "" {
			unavailable["image_id"] = "no image reference reported for container"
		} else {
			unavailable["image_id"] = fmt.Sprintf("no cached image in app.image.query matched %q", lookupRef)
		}
	}
	if len(detail.RepoDigests) == 0 {
		if imageQueryErr != "" {
			unavailable["repo_digests"] = "app.image.query failed: " + imageQueryErr
		} else if matched == nil {
			unavailable["repo_digests"] = "no matching cached image found in app.image.query"
		} else {
			unavailable["repo_digests"] = "matched image has no repo_digests recorded"
		}
	}
	if detail.ImageCreated == "" {
		if imageQueryErr != "" {
			unavailable["image_created"] = "app.image.query failed: " + imageQueryErr
		} else {
			unavailable["image_created"] = "no matching cached image found in app.image.query"
		}
	}
	if len(detail.OCILabels) == 0 {
		unavailable["oci_labels"] = "TrueNAS SCALE 25.x middleware (app.query / app.image.query) does not expose container or image OCI labels (org.opencontainers.image.revision, .source, .version) read-only"
	}
	if detail.ContainerStartedAt == "" {
		if detail.ContainerID == "" {
			unavailable["container_started_at"] = "no active container present (app or service is stopped)"
		} else {
			unavailable["container_started_at"] = "TrueNAS SCALE 25.x middleware (app.query / app.container_ids) does not expose container State.StartedAt read-only"
		}
	}
	if len(unavailable) > 0 {
		detail.UnavailableFields = unavailable
	}
	return detail
}

func matchImageRecord(directImageID, ref string, images []appImageRecord) (*appImageRecord, string, bool) {
	if directImageID != "" {
		for i := range images {
			if images[i].ID == directImageID {
				return &images[i], "container_image_id", false
			}
		}
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, "unmatched", false
	}
	if strings.HasPrefix(ref, "sha256:") {
		for i := range images {
			if images[i].ID == ref {
				return &images[i], "image_id", false
			}
		}
	}

	parsed := parseImageRef(ref)
	if parsed.digest != "" {
		for i := range images {
			for _, rd := range images[i].RepoDigests {
				rdParsed := parseImageRef(rd)
				if rdParsed.digest == parsed.digest && (parsed.repo == "" || rdParsed.repo == parsed.repo) {
					return &images[i], "digest", false
				}
			}
			for _, pt := range images[i].ParsedRepoTags {
				if pt.ReferenceIsDigest && pt.Tag == parsed.digest {
					ptParsed := parseImageRef(pt.CompleteTag)
					if parsed.repo == "" || ptParsed.repo == parsed.repo {
						return &images[i], "digest", false
					}
				}
			}
		}
		// Fallback to unique digest match in repo_digests if repository string differed.
		var digestMatches []*appImageRecord
		for i := range images {
			for _, rd := range images[i].RepoDigests {
				if parseImageRef(rd).digest == parsed.digest {
					digestMatches = append(digestMatches, &images[i])
					break
				}
			}
		}
		if len(digestMatches) == 1 {
			return digestMatches[0], "digest", false
		}
	}

	repoCount := countImagesForRepo(parsed.repo, images)
	for i := range images {
		if imageHasTagMatch(parsed, images[i]) {
			return &images[i], "tag", repoCount > 1
		}
	}
	return nil, "unmatched", repoCount > 1
}

func countImagesForRepo(canonicalRepo string, images []appImageRecord) int {
	if canonicalRepo == "" {
		return 0
	}
	count := 0
	for _, img := range images {
		matched := false
		for _, tag := range img.RepoTags {
			if parseImageRef(tag).repo == canonicalRepo {
				matched = true
				break
			}
		}
		if !matched {
			for _, rd := range img.RepoDigests {
				if parseImageRef(rd).repo == canonicalRepo {
					matched = true
					break
				}
			}
		}
		if matched {
			count++
		}
	}
	return count
}

func imageHasTagMatch(target normalizedImageRef, img appImageRecord) bool {
	if target.canonicalTag == "" {
		return false
	}
	for _, tag := range img.RepoTags {
		if tag == "<none>:<none>" {
			continue
		}
		if parseImageRef(tag).canonicalTag == target.canonicalTag {
			return true
		}
	}
	for _, pt := range img.ParsedRepoTags {
		if pt.ReferenceIsDigest {
			continue
		}
		if pt.Reference != "" && parseImageRef(pt.Reference).canonicalTag == target.canonicalTag {
			return true
		}
		if pt.CompleteTag != "" && parseImageRef(pt.CompleteTag).canonicalTag == target.canonicalTag {
			return true
		}
	}
	return false
}

type normalizedImageRef struct {
	repo         string
	tag          string
	digest       string
	canonicalTag string
}

func parseImageRef(raw string) normalizedImageRef {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return normalizedImageRef{}
	}
	var digest string
	namePart := raw
	if atIdx := strings.Index(raw, "@"); atIdx != -1 {
		namePart = raw[:atIdx]
		digest = raw[atIdx+1:]
	}

	var tag string
	repoPart := namePart
	lastSlash := strings.LastIndex(namePart, "/")
	lastColon := strings.LastIndex(namePart, ":")
	if lastColon > lastSlash {
		repoPart = namePart[:lastColon]
		tag = namePart[lastColon+1:]
	}
	if digest == "" && tag == "" {
		tag = "latest"
	}

	canonicalRepo := canonicalizeImageRepo(repoPart)
	canonicalTag := ""
	if tag != "" {
		canonicalTag = canonicalRepo + ":" + tag
	}
	return normalizedImageRef{
		repo:         canonicalRepo,
		tag:          tag,
		digest:       digest,
		canonicalTag: canonicalTag,
	}
}

func canonicalizeImageRepo(repo string) string {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return ""
	}
	slashIdx := strings.Index(repo, "/")
	registry := "docker.io"
	path := repo
	if slashIdx != -1 {
		first := repo[:slashIdx]
		if first == "localhost" || strings.ContainsAny(first, ".:") {
			registry = first
			path = repo[slashIdx+1:]
		}
	}
	if registry == "registry-1.docker.io" || registry == "index.docker.io" {
		registry = "docker.io"
	}
	if registry == "docker.io" && !strings.Contains(path, "/") {
		path = "library/" + path
	}
	return registry + "/" + path
}

func extractOCILabels(client *truenas.Client, obj map[string]interface{}) map[string]string {
	candidates := []interface{}{obj["labels"], obj["Labels"]}
	if cfg, ok := obj["config"].(map[string]interface{}); ok {
		candidates = append(candidates, cfg["labels"], cfg["Labels"])
	}
	if cfg, ok := obj["Config"].(map[string]interface{}); ok {
		candidates = append(candidates, cfg["labels"], cfg["Labels"])
	}

	found := map[string]string{}
	for _, candidate := range candidates {
		rawMap, ok := candidate.(map[string]interface{})
		if !ok {
			continue
		}
		sanitized, ok := redactSensitive(rawMap).(map[string]interface{})
		if !ok {
			continue
		}
		for _, key := range targetOCILabelKeys {
			if value, ok := sanitized[key].(string); ok && strings.TrimSpace(value) != "" {
				found[key] = client.SanitizeLogText(strings.TrimSpace(value))
			}
		}
	}
	if len(found) == 0 {
		return nil
	}
	return found
}

func summarizeImageInspectionLimitations(appState string, details []appContainerImageDetail, imageQueryErr string) []string {
	var notes []string
	if imageQueryErr != "" {
		notes = append(notes, "app.image.query failed ("+imageQueryErr+"); cached image IDs, repo digests, and created timestamps could not be resolved.")
	}
	if len(details) == 0 {
		if strings.EqualFold(appState, "STOPPED") {
			notes = append(notes, "App is STOPPED and TrueNAS middleware returns empty active_workloads.container_details while stopped.")
		} else {
			notes = append(notes, "No containers or compose service definitions were returned for this app.")
		}
		return notes
	}

	var hasTagMatch, hasMultipleForRepo, hasMissingOCI, hasMissingStart bool
	for _, d := range details {
		if d.ImageMatchMethod == "tag" {
			hasTagMatch = true
		}
		if d.MultipleLocalImagesForRepo {
			hasMultipleForRepo = true
		}
		if len(d.OCILabels) == 0 {
			hasMissingOCI = true
		}
		if d.ContainerID != "" && d.ContainerStartedAt == "" {
			hasMissingStart = true
		}
	}
	if hasTagMatch {
		msg := "TrueNAS middleware (app.query / app.container_ids) does not expose container.Image ID; tag-based matches resolve the image currently holding that tag in app.image.query rather than guaranteeing a running container was recreated after a pull."
		if hasMultipleForRepo {
			msg += " One or more services also have multiple local cached images for the same repository."
		}
		notes = append(notes, msg)
	}
	if hasMissingOCI {
		notes = append(notes, "OCI image labels (org.opencontainers.image.revision, org.opencontainers.image.source, org.opencontainers.image.version) are not exposed by TrueNAS SCALE 25.x app.query or app.image.query.")
	}
	if hasMissingStart {
		notes = append(notes, "Container start time (State.StartedAt) is not exposed by TrueNAS SCALE 25.x app.query or app.container_ids.")
	}
	return notes
}

func stringField(m map[string]interface{}, key string) string {
	v, _ := m[key].(string)
	return v
}

func boolField(m map[string]interface{}, key string) bool {
	v, _ := m[key].(bool)
	return v
}

func stringSliceField(m map[string]interface{}, key string) []string {
	raw, ok := m[key].([]interface{})
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func sanitizeStringSlice(client *truenas.Client, values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = client.SanitizeLogText(v)
	}
	return out
}

func int64Field(m map[string]interface{}, key string) (int64, bool) {
	switch v := m[key].(type) {
	case float64:
		return int64(v), true
	case int64:
		return v, true
	case int:
		return int64(v), true
	default:
		return 0, false
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
