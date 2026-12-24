package plugincontract

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	ManagedAssetSync    = "sync"
	ManagedAssetAsync   = "async"
	ManagedAssetReport  = "report"
	ManagedAssetDataset = "dataset"

	ManagedAssetMCPMetadataKey   = "com.multica/managed-assets"
	ManagedAssetGrantMetadataKey = "com.multica/managed-asset-grant"
	ManagedAssetTokenPrefix      = "mdat_"
)

// ManagedAssetTool describes the resource arguments of a single agent tool.
// HTTP hooks leave Tool empty. MCP hooks identify the remote tool by name.
type ManagedAssetTool struct {
	Tool      string                `json:"tool,omitempty"`
	Mode      string                `json:"mode"`
	Result    string                `json:"result"`
	Arguments ManagedAssetArguments `json:"arguments"`
}

type ManagedAssetArguments struct {
	AssetID        string `json:"asset_id"`
	VersionID      string `json:"version_id"`
	FileIDs        string `json:"file_ids,omitempty"`
	IdempotencyKey string `json:"idempotency_key"`
}

// ManagedAssetGrant is transport context for the approved endpoint.
type ManagedAssetGrant struct {
	RunID      string    `json:"run_id"`
	URL        string    `json:"url"`
	Token      string    `json:"token"`
	ExpiresAt  time.Time `json:"expires_at"`
	DeadlineAt time.Time `json:"deadline_at"`
}

type ManagedAssetRun struct {
	ID              string          `json:"id"`
	AssetID         string          `json:"asset_id"`
	SourceVersionID string          `json:"source_version_id"`
	OutputVersionID string          `json:"output_version_id,omitempty"`
	Status          string          `json:"status"`
	Revision        int64           `json:"revision"`
	ErrorCode       string          `json:"error_code,omitempty"`
	Report          json.RawMessage `json:"report,omitempty"`
}

// ManagedAssetInvocation is the internal reply to a daemon's authorization
// request. Only Run is safe to put in a model-visible tool result.
type ManagedAssetInvocation struct {
	Run      *ManagedAssetRun   `json:"run,omitempty"`
	Grant    *ManagedAssetGrant `json:"grant,omitempty"`
	Endpoint string             `json:"endpoint,omitempty"`
}

func (tool ManagedAssetTool) Scopes() []string {
	if tool.Result == ManagedAssetDataset {
		return []string{ScopeDatasetRead, ScopeDatasetOutput}
	}
	return []string{ScopeDatasetRead}
}

func (hook Hook) ManagedAssetTool(name string) (ManagedAssetTool, bool) {
	for _, tool := range hook.ManagedAssets {
		if tool.Tool == name {
			return tool, true
		}
	}
	return ManagedAssetTool{}, false
}

func validateManagedAssetTools(hook Hook, scopes []string, agentTrigger bool) error {
	if len(hook.ManagedAssets) == 0 {
		return nil
	}
	if hook.Transport.Type == TransportMCP {
		return errors.New("MCP managed assets require tools/list metadata support")
	}
	if !agentTrigger {
		return errors.New("managed assets require the agent trigger")
	}
	if len(hook.ManagedAssets) > 100 || (hook.Transport.Type == TransportHTTP && len(hook.ManagedAssets) != 1) {
		return errors.New("invalid number of managed asset declarations")
	}
	seen := make(map[string]bool, len(hook.ManagedAssets))
	for _, tool := range hook.ManagedAssets {
		if seen[tool.Tool] || len(tool.Tool) > 128 || strings.TrimSpace(tool.Tool) != tool.Tool ||
			(hook.Transport.Type == TransportHTTP && tool.Tool != "") ||
			(hook.Transport.Type == TransportMCP && tool.Tool == "") {
			return errors.New("invalid or duplicate managed asset tool name")
		}
		seen[tool.Tool] = true
		if tool.Mode != ManagedAssetSync && tool.Mode != ManagedAssetAsync {
			return errors.New("mode must be sync or async")
		}
		if tool.Result != ManagedAssetReport && tool.Result != ManagedAssetDataset {
			return errors.New("result must be report or dataset")
		}
		for _, scope := range tool.Scopes() {
			if !hasScope(scopes, scope) {
				return fmt.Errorf("managed asset tool needs %s", scope)
			}
		}
		arguments := tool.Arguments
		required := []string{arguments.AssetID, arguments.VersionID, arguments.IdempotencyKey}
		if arguments.FileIDs != "" {
			required = append(required, arguments.FileIDs)
		}
		parameters := make(map[string]bool, len(required))
		for _, arg := range required {
			if arg == "" || len(arg) > 128 || strings.TrimSpace(arg) != arg || parameters[arg] {
				return errors.New("managed asset arguments must be distinct property names")
			}
			parameters[arg] = true
		}
		if hook.Transport.Type == TransportHTTP {
			if err := tool.ValidateInputSchema(hook.InputSchema); err != nil {
				return err
			}
		}
	}
	return nil
}

// ValidateInputSchema checks the resource portion of a tool schema before
// approval. Resource selectors are required so omitting a selection cannot
// silently widen the range of files granted to an endpoint.
func (tool ManagedAssetTool) ValidateInputSchema(raw json.RawMessage) error {
	type propertySchema struct {
		Type  string          `json:"type"`
		Items *propertySchema `json:"items"`
	}
	var input struct {
		Type       string                    `json:"type"`
		Properties map[string]propertySchema `json:"properties"`
		Required   []string                  `json:"required"`
	}
	if json.Unmarshal(raw, &input) != nil || input.Type != "object" {
		return errors.New("managed asset tool needs an object input schema")
	}
	arguments := tool.Arguments
	for _, name := range []string{arguments.AssetID, arguments.VersionID, arguments.IdempotencyKey} {
		if input.Properties[name].Type != "string" || !hasScope(input.Required, name) {
			return fmt.Errorf("input schema must require the string property %q", name)
		}
	}
	if arguments.FileIDs != "" {
		files := input.Properties[arguments.FileIDs]
		if files.Type != "array" || files.Items == nil || files.Items.Type != "string" || !hasScope(input.Required, arguments.FileIDs) {
			return fmt.Errorf("input schema must require the string array property %q", arguments.FileIDs)
		}
	}
	return nil
}
