package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// AgentToolInvocationAuditInput contains the immutable execution identity and
// bounded summaries for one agent tool call. Raw arguments and responses never
// enter the audit table.
type AgentToolInvocationAuditInput struct {
	WorkspaceID          pgtype.UUID
	TaskID               pgtype.UUID
	AgentID              pgtype.UUID
	RuntimeID            pgtype.UUID
	OriginatorUserID     pgtype.UUID
	CapabilitySnapshotID pgtype.UUID
	BindingID            pgtype.UUID
	Provider             string
	ProviderID           string
	ProviderVersion      string
	ProviderDigest       string
	InstallationID       pgtype.UUID
	CapabilityKey        string
	ToolName             string
	SchemaDigest         string
	Input                []byte
	InputDigest          string
	Result               []byte
	ResultDigest         string
	Outcome              string
	ErrorCode            string
	StartedAt            time.Time
	DurationMS           int64
}

func digestToolInvocationPayload(raw []byte) string {
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func normalizeToolInvocationErrorCode(code string) string {
	code = strings.TrimSpace(code)
	if len(code) > 128 {
		return "other"
	}
	for _, character := range code {
		if character < 'a' || character > 'z' {
			if character < '0' || character > '9' {
				if character != '_' {
					return "other"
				}
			}
		}
	}
	return code
}

func normalizeToolInvocationDigest(digest string) string {
	return strings.TrimPrefix(strings.TrimSpace(digest), "sha256:")
}

func validToolInvocationDigest(digest string) bool {
	if len(digest) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

// RecordAgentToolInvocationAudit writes only identity, digests and outcome
// metadata. It is intentionally separate from plugin_invocation, which is
// short-lived operational telemetry.
func RecordAgentToolInvocationAudit(ctx context.Context, q *db.Queries, input AgentToolInvocationAuditInput) error {
	if q == nil || !input.WorkspaceID.Valid || !input.TaskID.Valid || !input.AgentID.Valid ||
		!input.RuntimeID.Valid || !input.OriginatorUserID.Valid || !input.CapabilitySnapshotID.Valid ||
		!input.BindingID.Valid || input.Provider == "" || input.ProviderID == "" ||
		input.ProviderVersion == "" || input.ProviderDigest == "" || input.CapabilityKey == "" ||
		input.ToolName == "" || input.SchemaDigest == "" || input.Outcome == "" {
		return errors.New("invalid agent tool invocation audit identity")
	}
	if input.DurationMS < 0 || input.DurationMS > int64((24*time.Hour)/time.Millisecond) {
		return errors.New("invalid agent tool invocation audit duration")
	}
	switch input.Outcome {
	case "succeeded", "failed", "denied", "interrupted":
	default:
		return errors.New("invalid agent tool invocation audit outcome")
	}
	if input.StartedAt.IsZero() {
		input.StartedAt = time.Now()
	}
	input.ProviderDigest = normalizeToolInvocationDigest(input.ProviderDigest)
	input.SchemaDigest = normalizeToolInvocationDigest(input.SchemaDigest)
	input.InputDigest = normalizeToolInvocationDigest(input.InputDigest)
	input.ResultDigest = normalizeToolInvocationDigest(input.ResultDigest)
	if !validToolInvocationDigest(input.ProviderDigest) || !validToolInvocationDigest(input.SchemaDigest) ||
		input.InputDigest != "" && !validToolInvocationDigest(input.InputDigest) ||
		input.ResultDigest != "" && !validToolInvocationDigest(input.ResultDigest) {
		return errors.New("invalid agent tool invocation audit digest")
	}
	var resultDigest pgtype.Text
	if input.ResultDigest != "" {
		resultDigest = pgtype.Text{String: input.ResultDigest, Valid: true}
	} else if len(input.Result) > 0 {
		resultDigest = pgtype.Text{String: digestToolInvocationPayload(input.Result), Valid: true}
	}
	inputDigest := input.InputDigest
	if inputDigest == "" {
		inputDigest = digestToolInvocationPayload(input.Input)
	}
	return q.CreateAgentToolInvocationAudit(ctx, db.CreateAgentToolInvocationAuditParams{
		ID: dbid.NewV7(), WorkspaceID: input.WorkspaceID, TaskID: input.TaskID,
		AgentID: input.AgentID, RuntimeID: input.RuntimeID, OriginatorUserID: input.OriginatorUserID,
		CapabilitySnapshotID: input.CapabilitySnapshotID, BindingID: input.BindingID,
		Provider: input.Provider, ProviderID: input.ProviderID, ProviderVersion: input.ProviderVersion,
		ProviderDigest: input.ProviderDigest, InstallationID: input.InstallationID,
		CapabilityKey: input.CapabilityKey, ToolName: input.ToolName, SchemaDigest: input.SchemaDigest,
		InputDigest: inputDigest, ResultDigest: resultDigest,
		Outcome: input.Outcome, ErrorCode: normalizeToolInvocationErrorCode(input.ErrorCode),
		DurationMs: auditDuration(input),
	})
}

func auditDuration(input AgentToolInvocationAuditInput) int64 {
	if input.DurationMS > 0 {
		return input.DurationMS
	}
	duration := time.Since(input.StartedAt)
	if duration < 0 {
		return 0
	}
	return duration.Milliseconds()
}

// DigestToolInvocationPayload is exported for transports that need to compare
// an audit summary without exposing the original payload.
func DigestToolInvocationPayload(raw json.RawMessage) string {
	return digestToolInvocationPayload(raw)
}
