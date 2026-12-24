package handler

import (
	"encoding/json"
	"errors"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func (h *Handler) nativeAttachmentRecord(r *http.Request, task db.AgentTaskQueue, id string) (db.Attachment, error) {
	uuid, err := util.ParseUUID(id)
	if err != nil {
		return db.Attachment{}, errors.New("invalid attachment identity")
	}
	workspace, err := h.TaskService.ResolveTaskWorkspaceIDChecked(r.Context(), task)
	if err != nil {
		return db.Attachment{}, err
	}
	att, err := h.Queries.GetAttachment(r.Context(), db.GetAttachmentParams{ID: uuid, WorkspaceID: parseUUID(workspace)})
	if err != nil || h.Storage == nil {
		return db.Attachment{}, errors.New("attachment is unavailable")
	}
	if !h.nativeAttachmentInScope(r, task, att) {
		return db.Attachment{}, errors.New("attachment is outside this run's conversation")
	}
	return att, nil
}

func nativeAttachmentByteLimit(contentType string) int64 {
	if strings.HasPrefix(strings.ToLower(contentType), "image/") {
		return 4 << 20
	}
	return 20 << 20
}

var errNativeAttachmentTooLarge = errors.New("attachment exceeds read limit")

func readNativeAttachmentData(reader io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errNativeAttachmentTooLarge
	}
	return data, nil
}

func (h *Handler) nativeAttachmentInScope(r *http.Request, task db.AgentTaskQueue, att db.Attachment) bool {
	if task.IssueID.Valid && att.IssueID == task.IssueID || task.ChatSessionID.Valid && att.ChatSessionID == task.ChatSessionID {
		return true
	}
	var captured db.IssueSourceContext
	if att.SourceContextID.Valid {
		var err error
		captured, err = h.Queries.GetIssueSourceContextByID(r.Context(), db.GetIssueSourceContextByIDParams{WorkspaceID: att.WorkspaceID, ID: att.SourceContextID})
		if err != nil || captured.State == "abandoned" {
			return false
		}
		if task.IssueID.Valid && captured.State == "attached" && captured.IssueID == task.IssueID {
			return true
		}
	}
	if task.IssueID.Valid || task.ChatSessionID.Valid {
		return false
	}
	var quick service.QuickCreateContext
	if json.Unmarshal(task.Context, &quick) != nil || quick.Type != service.QuickCreateContextType || quick.WorkspaceID != uuidToString(att.WorkspaceID) || !task.OriginatorUserID.Valid || quick.RequesterID != uuidToString(task.OriginatorUserID) {
		return false
	}
	inputID, err := h.nativeInputTaskID(r.Context(), task)
	if err != nil {
		return false
	}
	if att.SourceContextID.Valid {
		return quick.SourceContextID == uuidToString(captured.ID) && captured.CapturedByUserID == task.OriginatorUserID &&
			(uuidToString(captured.OriginTaskID) == inputID || captured.OriginTaskID == task.ID)
	}
	if !slices.Contains(quick.AttachmentIDs, uuidToString(att.ID)) || att.UploaderType != "member" || att.UploaderID != task.OriginatorUserID || att.ChatSessionID.Valid || att.CommentID.Valid {
		return false
	}
	if !att.IssueID.Valid {
		return true
	}
	// Selected uploads remain readable after this input creates its issue, but
	// moving an upload to another issue must not widen the run's authority.
	issue, err := h.Queries.GetIssueInWorkspace(r.Context(), db.GetIssueInWorkspaceParams{ID: att.IssueID, WorkspaceID: att.WorkspaceID})
	return err == nil && issue.OriginType.String == "quick_create" &&
		(issue.OriginID == task.ID || uuidToString(issue.OriginID) == inputID)
}
