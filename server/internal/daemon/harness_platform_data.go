package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/multica-ai/multica/server/internal/util"
	"github.com/multica-ai/multica/server/pkg/datasettools"
)

func harnessDatasetToolDescriptors(enabled []string) []map[string]any {
	allowed := make(map[string]struct{}, len(enabled))
	for _, name := range enabled {
		allowed[name] = struct{}{}
	}
	tools := make([]map[string]any, 0, len(enabled))
	for _, definition := range datasettools.All() {
		if _, ok := allowed[definition.Name]; !ok {
			continue
		}
		tools = append(tools, map[string]any{
			"name": definition.Name, "description": definition.Description,
			"inputSchema": definition.InputSchema,
		})
	}
	return tools
}

func isHarnessDatasetTool(name string, enabled []string) bool {
	for _, candidate := range enabled {
		if candidate == name {
			return true
		}
	}
	return false
}

func harnessDatasetAuditRequest(ctx context.Context, run *Client, base string, task Task, env map[string]string, toolName string, input, result []byte, outcome, errorCode string, durationMS int64) ([]byte, error) {
	if task.Preannotation != nil || !isHarnessDatasetTool(toolName, task.MulticaPlatformTools) ||
		!strings.HasPrefix(env["MULTICA_TOKEN"], "mat_") {
		return nil, errors.New("dataset audit unavailable")
	}
	if _, err := util.ParseUUID(task.WorkspaceID); err != nil {
		return nil, errors.New("invalid task workspace")
	}
	requestBody, err := json.Marshal(map[string]any{
		"tool_name": toolName, "input": json.RawMessage(input), "result": json.RawMessage(result),
		"outcome": outcome, "error_code": errorCode, "duration_ms": durationMS,
	})
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+
		"/api/workspaces/"+url.PathEscape(task.WorkspaceID)+"/agent-tool-invocations/audit", bytes.NewReader(requestBody))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+env["MULTICA_TOKEN"])
	request.Header.Set("X-Workspace-ID", task.WorkspaceID)
	request.Header.Set("X-Task-ID", task.ID)
	request.Header.Set("X-Agent-ID", task.AgentID)
	response, err := run.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	if err != nil || len(body) > 1<<20 {
		return nil, errors.New("dataset audit response exceeds limit")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, &harnessBusinessHTTPError{statusCode: response.StatusCode}
	}
	return body, nil
}

func harnessDatasetRequest(ctx context.Context, run *Client, base string, task Task, env map[string]string, name string, raw []byte) ([]byte, error) {
	if task.Preannotation != nil || !isHarnessDatasetTool(name, task.MulticaPlatformTools) || !strings.HasPrefix(env["MULTICA_TOKEN"], "mat_") {
		return nil, errors.New("dataset tool unavailable")
	}
	if _, err := util.ParseUUID(task.WorkspaceID); err != nil {
		return nil, errors.New("invalid task workspace")
	}
	var input map[string]json.RawMessage
	if json.Unmarshal(raw, &input) != nil || input == nil {
		return nil, errors.New("invalid dataset tool arguments")
	}
	method := http.MethodPost
	path := "/api/workspaces/" + url.PathEscape(task.WorkspaceID)
	var body []byte
	switch name {
	case "multica_inspect_dataset", "multica_start_data_operation", "multica_preview_data_operation":
		path += "/data-operations/"
		body = raw
		if name == "multica_preview_data_operation" {
			path += "preview"
		} else if name == "multica_inspect_dataset" {
			var args struct {
				AssetID        string   `json:"asset_id"`
				AssetVersionID string   `json:"asset_version_id"`
				FileIDs        []string `json:"file_ids"`
				IdempotencyKey string   `json:"idempotency_key"`
			}
			if json.Unmarshal(raw, &args) != nil {
				return nil, errors.New("invalid inspection arguments")
			}
			body, _ = json.Marshal(map[string]any{
				"asset_id": args.AssetID, "asset_version_id": args.AssetVersionID,
				"file_ids": args.FileIDs, "operation": "inspect", "idempotency_key": args.IdempotencyKey,
			})
		}
	case "multica_get_data_operation", "multica_control_data_operation":
		var args struct {
			OperationID      string `json:"operation_id"`
			Action           string `json:"action"`
			ExpectedRevision int64  `json:"expected_revision"`
		}
		if json.Unmarshal(raw, &args) != nil {
			return nil, errors.New("invalid operation arguments")
		}
		if _, err := util.ParseUUID(args.OperationID); err != nil {
			return nil, errors.New("invalid operation id")
		}
		path += "/data-operations/" + url.PathEscape(args.OperationID)
		if name == "multica_get_data_operation" {
			method = http.MethodGet
		} else {
			if args.Action != "pause" && args.Action != "resume" && args.Action != "cancel" {
				return nil, errors.New("unsupported data operation action")
			}
			path += "/" + args.Action
			body, _ = json.Marshal(map[string]int64{"expected_revision": args.ExpectedRevision})
		}
	case "multica_create_annotation_task":
		path += "/annotation-tasks/"
		body = raw
	case "multica_get_annotation_task":
		var args struct {
			TaskID string `json:"task_id"`
		}
		if json.Unmarshal(raw, &args) != nil {
			return nil, errors.New("invalid annotation task arguments")
		}
		if _, err := util.ParseUUID(args.TaskID); err != nil {
			return nil, errors.New("invalid annotation task id")
		}
		method = http.MethodGet
		path += "/annotation-tasks/" + url.PathEscape(args.TaskID)
	case "multica_cancel_annotation_task":
		var args struct {
			TaskID           string `json:"task_id"`
			ExpectedRevision int64  `json:"expected_revision"`
		}
		if json.Unmarshal(raw, &args) != nil || args.ExpectedRevision < 1 {
			return nil, errors.New("invalid annotation task cancellation arguments")
		}
		if _, err := util.ParseUUID(args.TaskID); err != nil {
			return nil, errors.New("invalid annotation task id")
		}
		path += "/annotation-tasks/" + url.PathEscape(args.TaskID) + "/cancel"
		body, _ = json.Marshal(map[string]int64{"expected_revision": args.ExpectedRevision})
	case "multica_validate_annotation_task":
		var args struct {
			TaskID string `json:"task_id"`
		}
		if json.Unmarshal(raw, &args) != nil {
			return nil, errors.New("invalid annotation task validation arguments")
		}
		if _, err := util.ParseUUID(args.TaskID); err != nil {
			return nil, errors.New("invalid annotation task id")
		}
		path += "/annotation-tasks/" + url.PathEscape(args.TaskID) + "/validate"
		body = []byte(`{}`)
	case "multica_prepare_dataset_release":
		var args struct {
			TaskID           string `json:"task_id"`
			ExpectedRevision int64  `json:"expected_revision"`
			RetryKey         string `json:"retry_key"`
		}
		if json.Unmarshal(raw, &args) != nil || args.ExpectedRevision < 1 {
			return nil, errors.New("invalid annotation release arguments")
		}
		if _, err := util.ParseUUID(args.TaskID); err != nil {
			return nil, errors.New("invalid annotation task id")
		}
		path += "/annotation-tasks/" + url.PathEscape(args.TaskID) + "/prepare-release"
		body, _ = json.Marshal(map[string]any{"expected_revision": args.ExpectedRevision, "retry_key": args.RetryKey})
	default:
		return nil, errors.New("dataset tool unavailable")
	}
	request, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+env["MULTICA_TOKEN"])
	request.Header.Set("X-Workspace-ID", task.WorkspaceID)
	request.Header.Set("Content-Type", "application/json")
	response, err := run.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	result, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	if err != nil || len(result) > 1<<20 {
		return nil, errors.New("dataset response exceeds limit")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, &harnessBusinessHTTPError{statusCode: response.StatusCode}
	}
	return result, nil
}
