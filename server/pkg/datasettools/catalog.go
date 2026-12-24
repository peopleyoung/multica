package datasettools

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

var tools = []Tool{
	{Name: "multica_inspect_dataset", Description: "Start a durable inspection of a fixed, verified dataset version. The run verifies file hashes and reports duplicate content. Use the clean operation for image dimension and full pixel decoding checks.", InputSchema: json.RawMessage(`{"type":"object","properties":{"asset_id":{"type":"string","format":"uuid"},"asset_version_id":{"type":"string","format":"uuid"},"file_ids":{"type":"array","maxItems":1000,"items":{"type":"string","format":"uuid"}},"idempotency_key":{"type":"string","minLength":1,"maxLength":200}},"required":["asset_id","asset_version_id","idempotency_key"],"additionalProperties":false}`)},
	{Name: "multica_start_data_operation", Description: "Start a durable clean, ZIP extraction, or video-frame extraction run. Video options support interval_seconds (0.1–3600), start_seconds (0–14400), end_seconds (up to 14400), output_format (jpeg or png), max_width/max_height (64–4096), max_frames (1–900), and max_total_pixels (1–2000000000).", InputSchema: json.RawMessage(`{"type":"object","properties":{"asset_id":{"type":"string","format":"uuid"},"asset_version_id":{"type":"string","format":"uuid"},"file_ids":{"type":"array","maxItems":1000,"items":{"type":"string","format":"uuid"}},"operation":{"type":"string","enum":["clean","unzip","extract_video_frames"]},"options":{"type":"object","properties":{"interval_seconds":{"type":"number","minimum":0.1,"maximum":3600},"start_seconds":{"type":"number","minimum":0,"maximum":14400},"end_seconds":{"type":"number","exclusiveMinimum":0,"maximum":14400},"output_format":{"type":"string","enum":["jpeg","png"]},"max_width":{"type":"integer","minimum":64,"maximum":4096},"max_height":{"type":"integer","minimum":64,"maximum":4096},"max_frames":{"type":"integer","minimum":1,"maximum":900},"max_total_pixels":{"type":"integer","minimum":1,"maximum":2000000000}},"additionalProperties":false},"idempotency_key":{"type":"string","minLength":1,"maxLength":200}},"required":["asset_id","asset_version_id","operation","idempotency_key"],"additionalProperties":false}`)},
	{Name: "multica_preview_data_operation", Description: "Preview an inspect, clean, ZIP extraction, or video-frame extraction against a verified asset version. Returns the fixed selected file list, input bytes, operation limits, and output estimates. ZIP contents and video duration are inspected by the worker, so their output counts are upper bounds.", InputSchema: json.RawMessage(`{"type":"object","properties":{"asset_id":{"type":"string","format":"uuid"},"asset_version_id":{"type":"string","format":"uuid"},"file_ids":{"type":"array","maxItems":1000,"items":{"type":"string","format":"uuid"}},"operation":{"type":"string","enum":["inspect","clean","unzip","extract_video_frames"]},"options":{"type":"object","properties":{"interval_seconds":{"type":"number","minimum":0.1,"maximum":3600},"start_seconds":{"type":"number","minimum":0,"maximum":14400},"end_seconds":{"type":"number","exclusiveMinimum":0,"maximum":14400},"output_format":{"type":"string","enum":["jpeg","png"]},"max_width":{"type":"integer","minimum":64,"maximum":4096},"max_height":{"type":"integer","minimum":64,"maximum":4096},"max_frames":{"type":"integer","minimum":1,"maximum":900},"max_total_pixels":{"type":"integer","minimum":1,"maximum":2000000000}},"additionalProperties":false}},"required":["asset_id","asset_version_id","operation"],"additionalProperties":false}`)},
	{Name: "multica_get_data_operation", Description: "Read a data operation's state, progress, report, and output version.", InputSchema: json.RawMessage(`{"type":"object","properties":{"operation_id":{"type":"string"}},"required":["operation_id"],"additionalProperties":false}`)},
	{Name: "multica_control_data_operation", Description: "Control a data operation using its current revision. Native runs support pause, resume, and cancel. External Plugin runs support cancel only.", InputSchema: json.RawMessage(`{"type":"object","properties":{"operation_id":{"type":"string"},"action":{"type":"string","enum":["pause","resume","cancel"]},"expected_revision":{"type":"integer","minimum":1}},"required":["operation_id","action","expected_revision"],"additionalProperties":false}`)},
	{Name: "multica_create_annotation_task", Description: "Create an in-platform image annotation task from a verified dataset version.", InputSchema: json.RawMessage(`{"type":"object","properties":{"asset_id":{"type":"string","format":"uuid"},"asset_version_id":{"type":"string","format":"uuid"},"file_ids":{"type":"array","minItems":1,"maxItems":10000,"items":{"type":"string","format":"uuid"}},"label_schema":{"type":"object","properties":{"labels":{"type":"array","minItems":1,"maxItems":1000,"items":{"type":"object","properties":{"id":{"type":"string","minLength":1,"maxLength":128},"name":{"type":"string","minLength":1,"maxLength":80},"color":{"type":"string","pattern":"^#[0-9a-fA-F]{6}$"}},"required":["id","name","color"],"additionalProperties":false}}},"required":["labels"],"additionalProperties":false},"instructions":{"type":"string","maxLength":65536},"assignee_id":{"type":"string","format":"uuid"},"idempotency_key":{"type":"string","minLength":1,"maxLength":200}},"required":["asset_id","asset_version_id","file_ids","label_schema","idempotency_key"],"additionalProperties":false}`)},
	{Name: "multica_get_annotation_task", Description: "Read annotation task progress, its workspace page link, and any queued or completed release preparation with progress and candidate result.", InputSchema: json.RawMessage(`{"type":"object","properties":{"task_id":{"type":"string"}},"required":["task_id"],"additionalProperties":false}`)},
	{Name: "multica_cancel_annotation_task", Description: "Cancel an annotation task using its current revision. This closes the task and invalidates any pending release candidate.", InputSchema: json.RawMessage(`{"type":"object","properties":{"task_id":{"type":"string","format":"uuid"},"expected_revision":{"type":"integer","minimum":1}},"required":["task_id","expected_revision"],"additionalProperties":false}`)},
	{Name: "multica_validate_annotation_task", Description: "Validate a fixed snapshot of annotation submissions for complete coverage, valid labels and geometry, unchanged source files, and matching submission hashes. The report is retained for candidate-version and review workflows.", InputSchema: json.RawMessage(`{"type":"object","properties":{"task_id":{"type":"string","format":"uuid"}},"required":["task_id"],"additionalProperties":false}`)},
	{Name: "multica_prepare_dataset_release", Description: "Queue durable packaging of a validated annotation snapshot and its verified source images as a frozen asset version awaiting human review. Returns a preparation ID. Poll multica_get_annotation_task for progress and the candidate result. Provide the current annotation task revision. To deliberately retry a preparation that reached failed, provide a new retry_key. Reusing the same retry_key returns the same retry run.", InputSchema: json.RawMessage(`{"type":"object","properties":{"task_id":{"type":"string","format":"uuid"},"expected_revision":{"type":"integer","minimum":1},"retry_key":{"type":"string","minLength":1,"maxLength":200}},"required":["task_id","expected_revision"],"additionalProperties":false}`)},
}

func All() []Tool {
	return append([]Tool(nil), tools...)
}

func ProviderDigest() string {
	raw, _ := json.Marshal(tools)
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func SchemaDigest(schema json.RawMessage) string {
	canonical, err := json.Marshal(schema)
	if err != nil || len(schema) == 0 {
		return ""
	}
	digest := sha256.Sum256(canonical)
	return hex.EncodeToString(digest[:])
}
