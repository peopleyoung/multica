package daemon

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/multica-ai/multica/server/pkg/agent"
	"github.com/multica-ai/multica/server/pkg/harness"
	"github.com/multica-ai/multica/server/pkg/llm"
	pa "github.com/multica-ai/multica/server/pkg/preannotation"
)

func (c *Client) NativeDeployment(ctx context.Context) (llm.Deployment, error) {
	return c.harnessDeployment(ctx, "")
}
func (c *Client) harnessDeployment(ctx context.Context, taskID string) (llm.Deployment, error) {
	var result llm.Deployment
	path := "/api/daemon/native/config"
	if taskID != "" {
		path += "?task_id=" + url.QueryEscape(taskID)
	}
	if err := c.getJSON(ctx, path, &result); err != nil {
		return result, err
	}
	if !result.Configured || result.Model == "" {
		return result, errors.New("configure an enabled workspace model before running DeepSeek Harness")
	}
	return result, result.Capabilities.Validate()
}

func (d *Daemon) harnessBackend(ctx context.Context, task Task, workDir string, env map[string]string, mcp json.RawMessage, instructions string) (agent.Backend, func(), error) {
	var raw json.RawMessage
	if task.Agent != nil {
		raw = task.Agent.RuntimeConfig
	}
	config, err := harness.Parse(raw)
	if err != nil {
		return nil, nil, err
	}
	if err = config.Check(d.nativeLimits()); err != nil {
		return nil, nil, err
	}
	if task.RemoteMCPDaemonToken == "" || task.CapabilityProtocolVersion != "deepseek-harness-v1" {
		return nil, nil, errors.New("update and re-register the daemon and API server for DeepSeek Harness")
	}
	distribution, err := harness.DistributionAt(d.cfg.HarnessDistribution)
	if err != nil {
		return nil, nil, err
	}
	client := NewClient(d.client.baseURL)
	client.client.Transport = d.client.client.Transport
	client.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client.SetToken(task.RemoteMCPDaemonToken)
	model, err := client.harnessDeployment(ctx, task.ID)
	if err != nil {
		return nil, nil, err
	}
	if task.Preannotation != nil {
		config = harness.Config{}
		mcp = nil
	}
	available := map[string]bool{"model.tool_calls": true, "model.image_input": model.Capabilities.ImageInput, "workspace.read": true, "workspace.image_input": model.Capabilities.ImageInput, "workspace.write": config.WriteFiles, "process.shell": config.Shell, "integrations.mcp": true, "attachments.text_read": true, "attachments.download": config.WriteFiles, "artifacts.upload": taskCanUploadArtifact(task)}
	for _, required := range task.RequiredCapabilities {
		if !available[required] {
			return nil, nil, fmt.Errorf("DeepSeek Harness capability is unavailable: %s", required)
		}
	}
	platformConfig, platform, err := startTaskHarnessPlatform(ctx, task, client, d.client.baseURL, env, workDir, config)
	if err != nil {
		return nil, nil, err
	}
	merged, err := mergeTaskRemoteMCPConfig(mcp, platformConfig)
	if err != nil {
		platform.Close()
		return nil, nil, err
	}
	// Scope directories are product-owned UUIDs, separate from managed checkouts
	// and their garbage collection. Upstream owns all files inside this home.
	scope := task.ID
	if task.ChatSessionID != "" {
		scope = task.ChatSessionID
	} else if task.IssueID != "" {
		scope = task.IssueID
	}
	if task.Preannotation != nil {
		scope = task.ID
	}
	home := filepath.Join(d.cfg.WorkspacesRoot, ".harness", task.WorkspaceID, task.AgentID, scope)
	gateway := strings.TrimRight(d.client.baseURL, "/") + fmt.Sprintf("/api/daemon/tasks/%s/harness/%d/%s/v1", task.ID, task.Attempt, url.PathEscape(task.DispatchedAt))
	profile := harness.Profile{Home: home, WorkDir: workDir, Gateway: gateway, Model: model.Model, API: model.Capabilities.API, ContextTokens: model.Capabilities.ContextTokens, MaxOutputTokens: model.Capabilities.MaxOutputTokens, ImageInput: model.Capabilities.ImageInput, Preannotation: task.Preannotation != nil, Permissions: config, MCP: merged, Instructions: instructions, ToolEnv: map[string]string{}}
	if task.Agent != nil && task.Preannotation == nil && config.Shell {
		for key := range task.Agent.CustomEnv {
			upper := strings.ToUpper(key)
			if strings.HasPrefix(upper, "DSH_") || strings.HasPrefix(upper, "MULTICA_") || upper == "NODE_OPTIONS" {
				continue
			}
			profile.ShellEnvNames = append(profile.ShellEnvNames, key)
		}
	}
	if task.Preannotation != nil {
		profile.AllowedTools = []string{"mcp__multica__" + pa.SubmitToolName}
	}
	var blocks []map[string]any
	ids := []string{}
	if task.Preannotation != nil {
		ids = append(ids, task.Preannotation.UnitID)
	} else if task.ChatSessionID != "" {
		for _, a := range task.ChatMessageAttachments {
			ids = append(ids, a.ID)
		}
	} else if task.QuickCreatePrompt != "" {
		ids = task.QuickCreateAttachmentIDs
	}
	if len(ids) > 4 {
		platform.Close()
		return nil, nil, errors.New("select at most four input attachments")
	}
	imageBytes := 0
	for _, id := range ids {
		attachment, err := client.harnessAttachment(ctx, task, id)
		if err != nil {
			platform.Close()
			return nil, nil, err
		}
		if strings.HasPrefix(attachment.ContentType, "image/") {
			imageBytes += len(attachment.Data)
			if imageBytes > 4<<20 {
				platform.Close()
				return nil, nil, errors.New("input images exceed the 4 MiB combined limit")
			}
			if !model.Capabilities.ImageInput {
				platform.Close()
				return nil, nil, errors.New("input images require a vision-capable model")
			}
			blocks = append(blocks, map[string]any{"type": "image", "mimeType": attachment.ContentType, "data": base64.StdEncoding.EncodeToString(attachment.Data)})
		} else if inlineHarnessText(attachment) {
			blocks = append(blocks, map[string]any{"type": "text", "text": "Attached document " + attachment.Filename + ":\n" + string(attachment.Data)})
		} else {
			blocks = append(blocks, map[string]any{"type": "text", "text": fmt.Sprintf("Attachment %s (%s, %s) requires multica_download_attachment and a suitable local reader; its contents have not been inspected.", id, attachment.Filename, attachment.ContentType)})
		}
	}
	values := map[string]string{}
	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		upper := strings.ToUpper(key)
		if ok && !strings.HasPrefix(upper, "DSH_") && !strings.HasPrefix(upper, "MULTICA_") && !strings.Contains(upper, "TOKEN") && !strings.Contains(upper, "KEY") && !strings.Contains(upper, "SECRET") && upper != "NODE_OPTIONS" {
			values[key] = value
		}
	}
	for key, value := range env {
		upper := strings.ToUpper(key)
		if strings.HasPrefix(upper, "DSH_") || upper == "NODE_OPTIONS" {
			continue
		}
		values[key] = value
	}
	values["DSH_MULTICA_MODEL_TOKEN"] = task.RemoteMCPDaemonToken
	values["PATH"] = filepath.Dir(distribution.Node) + string(os.PathListSeparator) + values["PATH"]
	launchEnv := make([]string, 0, len(values))
	for key, value := range values {
		launchEnv = append(launchEnv, key+"="+value)
	}
	return agent.NewHarness(agent.HarnessOptions{Distribution: distribution, Profile: profile, Env: launchEnv, InputBlocks: blocks}), platform.Close, nil
}

func attachmentRequest(task Task, id, mode string) harness.AttachmentRequest {
	return harness.AttachmentRequest{Claim: harness.Claim{Attempt: task.Attempt, DispatchedAt: task.DispatchedAt}, ID: id, Mode: mode}
}

func (c *Client) harnessAttachment(ctx context.Context, task Task, id string) (harness.Attachment, error) {
	var attachment harness.Attachment
	err := c.postJSON(ctx, "/api/daemon/tasks/"+task.ID+"/harness/attachment", attachmentRequest(task, id, harness.AttachmentInput), &attachment)
	if err != nil {
		return harness.Attachment{}, err
	}
	if attachment.ID != id || attachment.Filename == "" || (attachment.DownloadOnly && (len(attachment.Data) > 0 || strings.HasPrefix(attachment.ContentType, "image/"))) {
		err = errors.New("invalid run attachment response")
	}
	return attachment, err
}

func (d *Daemon) nativeLimits() harness.Limits {
	return harness.Limits{WriteFiles: d.cfg.NativeAllowWrite, Shell: d.cfg.NativeAllowShell}
}
func (d *Daemon) handleNativeModelList(ctx context.Context, rt Runtime, requestID string) {
	config, err := d.client.NativeDeployment(ctx)
	if err != nil {
		d.reportModelListResult(ctx, rt, requestID, map[string]any{"status": "failed", "error": "Workspace model is unavailable"})
		return
	}
	d.reportModelListResult(ctx, rt, requestID, map[string]any{"status": "completed", "supported": false, "models": []map[string]any{{"id": config.Model, "label": config.Model, "default": true}}})
}
