package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/plugincontract"
)

// The `agent` trigger: a plugin hook offered to an agent as an MCP tool.
//
// This is the fourth call site, and the one that is NOT the host deciding to
// call something. An agent sees a tool, reads its description, and chooses. That
// choice is the whole reason hooks may be reached from an agent at all: the
// alternative — a hook that must run before or after every turn — is a third
// party holding the product's main loop open, which is why no such position
// exists anywhere in this design.
//
// The daemon renders these as tools but does NOT call the plugin. A tool call
// goes back to the server, which performs the signed request. The signing secret
// is derived from the deployment key and never leaves this process; equally
// important, routing through the server means the rate limit, the circuit
// breaker, the `net:` destination check and the invocation record all apply
// exactly as they do for every other trigger, rather than being reimplemented
// daemon-side where they would drift.

// PluginHookTool is one hook, described the way an agent will see it.
type PluginHookTool struct {
	InstallationID string `json:"installation_id"`
	HookKey        string `json:"hook_key"`
	// Name is what the agent sees, namespaced so two plugins contributing the
	// same hook key do not collide.
	Name string `json:"name"`
	// Description is the manifest's hook description verbatim: it is what the
	// agent reads to decide whether to call this, so the plugin author writes
	// it and the host does not paraphrase.
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

// toolNameUnsafe matches everything MCP tool names should not contain. Agents
// and providers vary in what they accept; letters, digits and underscores are
// the intersection that works everywhere.
var toolNameUnsafe = regexp.MustCompile(`[^a-zA-Z0-9_]+`)

// PluginToolName namespaces a hook so two plugins can both contribute a hook
// called "summarize" without one shadowing the other.
//
// The naive version of this — sanitize both halves and join with an underscore
// — is not injective, and a test caught it: a plugin key uses `.` and `-`, both
// of which have to become `_`, so `a.b` and `a-b` collapse together, and
// `a.b_` + `c` collides with `a.b` + `c`. Two different plugins would then be
// offering the agent one tool name, and whichever was registered last would
// answer for both.
//
// So the prefix carries a short digest of the FULL plugin key rather than a
// lossy transliteration of it. The readable part is the last segment, which is
// what a person recognises; the digest is what makes it unique.
//
// Hook keys allow both hyphens and underscores. Encode a hyphen as `__` rather
// than collapsing both separators to `_`. Valid hook keys cannot contain
// adjacent separators, so this preserves their identity while leaving keys
// without hyphens unchanged.
func PluginToolName(pluginKey, hookKey string) string {
	clean := func(value string) string {
		return strings.Trim(toolNameUnsafe.ReplaceAllString(value, "_"), "_")
	}
	segments := strings.Split(pluginKey, ".")
	readable := clean(segments[len(segments)-1])
	if readable == "" {
		readable = "plugin"
	}
	digest := sha256.Sum256([]byte(pluginKey))
	encodedHook := clean(strings.ReplaceAll(hookKey, "-", "__"))
	return readable + "_" + hex.EncodeToString(digest[:])[:6] + "__" + encodedHook
}

func PluginManifestDigest(manifest []byte) string {
	digest := sha256.Sum256(manifest)
	return hex.EncodeToString(digest[:])
}

func PluginSchemaDigest(schema json.RawMessage) string {
	if len(schema) == 0 {
		return ""
	}
	canonical, err := json.Marshal(json.RawMessage(schema))
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(canonical)
	return hex.EncodeToString(digest[:])
}

// AgentHookTools lists the hooks an agent running in this workspace may call.
//
// Disabled installations are skipped, which is what makes disabling a plugin
// take effect on the next task rather than only in the UI. An uninstalled one
// has no row at all.
func (s *PluginService) AgentHookTools(ctx context.Context, workspaceID pgtype.UUID) ([]PluginHookTool, error) {
	installations, err := s.Queries.ListWorkspacePluginInstallations(ctx, workspaceID)
	if err != nil {
		return nil, &PluginError{Kind: PluginErrorUnavailable, Message: "list plugin installations", Err: err}
	}

	tools := make([]PluginHookTool, 0)
	for _, installation := range installations {
		tools = append(tools, AgentHookToolsForInstallation(installation)...)
	}
	// Stable order so a task's tool list does not reshuffle between claims for
	// no reason, which shows up as cache churn in provider-side prompt caching.
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	return tools, nil
}

// AgentHookToolsForInstallation describes the HTTP tools in this installation.
func AgentHookToolsForInstallation(installation db.PluginInstallation) []PluginHookTool {
	if !installation.Enabled {
		return nil
	}
	manifest, err := ParseInstallationManifest(installation)
	if err != nil {
		return nil
	}
	var tools []PluginHookTool
	for _, hook := range manifest.Contributes.Hooks {
		if hook.Transport.Type != plugincontract.TransportHTTP || !HookAllowsTrigger(hook, plugincontract.TriggerAgent) {
			continue
		}
		tools = append(tools, PluginHookTool{
			InstallationID: uuidString(installation.ID),
			HookKey:        hook.Key,
			Name:           PluginToolName(manifest.Key, hook.Key),
			Description:    hook.Description,
			InputSchema:    hook.InputSchema,
		})
	}
	return tools
}

// InvokeAgentHook runs one agent-triggered hook.
//
// The actor is the AGENT, not the person who filed the issue and not the
// plugin: an agent chose to call this, so the writes it produces are the
// agent's, exactly as they would be if the agent had written them directly.
// author_type already has a value for that, which is why this trigger needs no
// new one.
func (s *PluginService) InvokeAgentHook(ctx context.Context, installationID, hookKey string, agentID pgtype.UUID, input json.RawMessage) (HookResult, error) {
	caller, err := s.AuthorizePluginAction(ctx, installationID, pgtype.UUID{}, "")
	if err != nil {
		return HookResult{}, err
	}
	hook, err := FindHook(caller.Installation, hookKey)
	if err != nil {
		return HookResult{}, err
	}
	return s.InvokeHook(ctx, HookInvocation{
		Installation: caller.Installation,
		Hook:         hook,
		Trigger:      plugincontract.TriggerAgent,
		Actor:        HookActor{Type: "agent", ID: agentID},
		Input:        rawInputOrNil(input),
	}, 1)
}

func (s *PluginService) InvokeAgentHookWithManifest(ctx context.Context, installationID, hookKey string, agentID pgtype.UUID, input, manifestSnapshot json.RawMessage) (HookResult, error) {
	return s.invokeAgentHookWithManifest(ctx, installationID, hookKey, agentID, input, manifestSnapshot, nil)
}

func (s *PluginService) InvokeAgentHookWithManagedAsset(ctx context.Context, installationID, hookKey string, agentID pgtype.UUID, input, manifestSnapshot json.RawMessage, managedAsset *plugincontract.ManagedAssetInvocation) (HookResult, error) {
	return s.invokeAgentHookWithManifest(ctx, installationID, hookKey, agentID, input, manifestSnapshot, managedAsset)
}

func (s *PluginService) invokeAgentHookWithManifest(ctx context.Context, installationID, hookKey string, agentID pgtype.UUID, input, manifestSnapshot json.RawMessage, managedAsset *plugincontract.ManagedAssetInvocation) (HookResult, error) {
	caller, err := s.AuthorizePluginAction(ctx, installationID, pgtype.UUID{}, "")
	if err != nil {
		return HookResult{}, err
	}
	if len(manifestSnapshot) == 0 {
		return HookResult{}, pluginErrf(PluginErrorForbidden, "the claimed tool contract is unavailable")
	}
	installation := caller.Installation
	installation.Manifest = manifestSnapshot
	hook, err := FindHook(installation, hookKey)
	if err != nil {
		return HookResult{}, err
	}
	if !HookAllowsTrigger(hook, plugincontract.TriggerAgent) || hook.Transport.Type != plugincontract.TransportHTTP {
		return HookResult{}, pluginErrf(PluginErrorForbidden, "the claimed tool is no longer available")
	}
	return s.InvokeHook(ctx, HookInvocation{
		Installation: installation,
		Hook:         hook,
		Trigger:      plugincontract.TriggerAgent,
		Actor:        HookActor{Type: "agent", ID: agentID},
		Input:        rawInputOrNil(input),
		ManagedAsset: managedAsset,
	}, 1)
}

func rawInputOrNil(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	return raw
}
