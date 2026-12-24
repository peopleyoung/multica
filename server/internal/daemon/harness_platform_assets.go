package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/multica-ai/multica/server/internal/util"
)

// Asset tools share the ordinary API's filters and authorization. Workspace and
// credential come only from the run; model arguments cannot select either.
func harnessAssetTools() []map[string]any {
	stringProperty := func() map[string]any { return map[string]any{"type": "string"} }
	tool := func(name, description string, fields []string, required []string) map[string]any {
		properties := map[string]any{}
		for _, field := range fields {
			properties[field] = stringProperty()
		}
		if name != "multica_get_asset" {
			properties["limit"] = map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "default": 20}
		}
		return map[string]any{"name": name, "description": description, "annotations": map[string]any{"readOnlyHint": true}, "inputSchema": map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}}
	}
	return []map[string]any{
		tool("multica_search_assets", "Search this workspace's shared dataset/model catalog. Default: published and not archived. Filters apply to the same matched version. publication: published, draft, all, archived; kind: dataset, model; verification: pending, verified, failed; review: unknown, pending, approved, rejected; sort: updated_desc, name_asc. Returns independent statuses, applied filters, matched versions, page links and next_cursor. Publication never proves verification, human review or training readiness. files_managed is true only when all declared files of the returned version have managed byte receipts; it does not imply human review or trainability. These tools never fetch source bytes.", []string{"search", "kind", "publication", "format", "framework", "task_type", "verification", "review", "project_id", "tag", "sort", "cursor"}, []string{}),
		tool("multica_get_asset", "Read an asset declaration and its independent publication, verification, review and location states. Supply version_id from search to read the exact match. No source files are fetched; registered metadata is not verified evidence.", []string{"asset_id", "version_id"}, []string{"asset_id"}),
		tool("multica_list_asset_versions", "List bounded version declarations for an asset in this workspace, with page links and next_cursor. Published declarations are immutable; publication is independent of verification.", []string{"asset_id", "cursor"}, []string{"asset_id"}),
		tool("multica_list_asset_files", "List file IDs, paths, content types and verification states for a specific asset version. Follow next_cursor to see more files. Use file IDs to select inputs for data operations or annotation. No file bytes are fetched.", []string{"asset_id", "version_id", "cursor"}, []string{"asset_id", "version_id"}),
		tool("multica_get_asset_lineage", "List bounded, direct declared source-version relationships. These are provenance declarations, not proof of an executed training run. Returns page links and next_cursor.", []string{"asset_id", "cursor"}, []string{"asset_id"}),
	}
}
func isHarnessAssetTool(name string) bool {
	switch name {
	case "multica_search_assets", "multica_get_asset", "multica_list_asset_versions", "multica_list_asset_files", "multica_get_asset_lineage":
		return true
	}
	return false
}
func harnessAssetRequest(ctx context.Context, run *Client, base string, task Task, env map[string]string, name string, raw []byte) ([]byte, error) {
	if task.Preannotation != nil || !isHarnessAssetTool(name) || !strings.HasPrefix(env["MULTICA_TOKEN"], "mat_") {
		return nil, errors.New("asset tool unavailable")
	}
	if _, err := util.ParseUUID(task.WorkspaceID); err != nil {
		return nil, errors.New("invalid task workspace")
	}
	var arguments map[string]json.RawMessage
	if json.Unmarshal(raw, &arguments) != nil || arguments == nil {
		return nil, errors.New("invalid asset arguments")
	}
	allowed := map[string]bool{}
	for _, descriptor := range harnessAssetTools() {
		if descriptor["name"] == name {
			schema := descriptor["inputSchema"].(map[string]any)
			for key := range schema["properties"].(map[string]any) {
				allowed[key] = true
			}
		}
	}
	values := map[string]string{}
	for key, value := range arguments {
		if !allowed[key] {
			return nil, errors.New("unsupported asset argument")
		}
		if key == "limit" {
			var limit int
			if json.Unmarshal(value, &limit) != nil || limit < 1 || limit > 100 {
				return nil, errors.New("invalid page limit")
			}
			values[key] = strconv.Itoa(limit)
		} else {
			var text string
			if json.Unmarshal(value, &text) != nil || len(text) > 4096 {
				return nil, errors.New("invalid asset argument")
			}
			values[key] = text
		}
	}
	path := "/api/workspaces/" + url.PathEscape(task.WorkspaceID) + "/assets"
	if name != "multica_search_assets" {
		if _, err := util.ParseUUID(values["asset_id"]); err != nil {
			return nil, errors.New("asset_id must be a UUID")
		}
		path += "/" + url.PathEscape(values["asset_id"])
	}
	switch name {
	case "multica_get_asset", "multica_list_asset_files":
		if name == "multica_list_asset_files" || values["version_id"] != "" {
			if _, err := util.ParseUUID(values["version_id"]); err != nil {
				return nil, errors.New("version_id must be a UUID")
			}
			path += "/versions/" + url.PathEscape(values["version_id"])
		}
		if name == "multica_list_asset_files" {
			path += "/files"
		}
	case "multica_list_asset_versions":
		path += "/versions"
	case "multica_get_asset_lineage":
		path += "/lineage"
	}
	query := url.Values{}
	for key, value := range values {
		if key != "asset_id" && key != "version_id" && value != "" {
			query.Set(key, value)
		}
	}
	if name != "multica_get_asset" && query.Get("limit") == "" {
		query.Set("limit", "20")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+path+"?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+env["MULTICA_TOKEN"])
	request.Header.Set("X-Workspace-ID", task.WorkspaceID)
	response, err := run.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	if err != nil || len(body) > 1<<20 {
		return nil, errors.New("asset response exceeds limit")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, &harnessBusinessHTTPError{statusCode: response.StatusCode}
	}
	var output map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if decoder.Decode(&output) != nil || output == nil {
		return nil, errors.New("invalid asset response")
	}
	slug := task.WorkspaceSlug
	if slug == "" {
		slug = task.WorkspaceID
	}
	pageURL := func(assetID, versionID string) string {
		if assetID == "" {
			return ""
		}
		p := "/" + url.PathEscape(slug) + "/assets/" + url.PathEscape(assetID)
		if versionID != "" {
			p += "?version=" + url.QueryEscape(versionID)
		}
		return p
	}
	if name == "multica_list_asset_files" {
		output["page_url"] = pageURL(values["asset_id"], values["version_id"])
		output["source_files_fetched"] = false
		return json.Marshal(output)
	}
	str := func(m map[string]any, key string) string { v, _ := m[key].(string); return v }
	annotate := func(item map[string]any) {
		if a, ok := item["asset"].(map[string]any); ok {
			v, _ := item["version"].(map[string]any)
			item["files_managed"], _ = v["files_managed"].(bool)
			item["matched_version_id"] = str(v, "id")
			item["page_url"] = pageURL(str(a, "id"), str(v, "id"))
		} else if source := str(item, "source_asset_id"); source != "" {
			item["source_page_url"] = pageURL(source, str(item, "source_version_id"))
			item["page_url"] = pageURL(values["asset_id"], str(item, "version_id"))
		} else {
			item["page_url"] = pageURL(values["asset_id"], str(item, "id"))
		}
	}
	allManaged := false
	if items, ok := output["items"].([]any); ok {
		allManaged = len(items) > 0
		for _, item := range items {
			if m, ok := item.(map[string]any); ok {
				annotate(m)
				managed, _ := m["files_managed"].(bool)
				allManaged = allManaged && managed
			}
		}
	} else {
		annotate(output)
		allManaged, _ = output["files_managed"].(bool)
	}
	output["files_managed"] = allManaged
	output["source_files_fetched"] = false
	result, err := json.Marshal(output)
	if len(result) > 1<<20 {
		return nil, errors.New("asset response exceeds limit")
	}
	return result, err
}
