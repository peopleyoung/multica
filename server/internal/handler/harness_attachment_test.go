package handler

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/storage"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/harness"
)

func TestHarnessChatAttachment(t *testing.T) {
	const machine, token = "chat-attachment", "mdt_chat_attachment_fixture"
	rt := dbfx.Runtime(t, "chat", testutil.Cols{"daemon_id": machine})
	agent := dbfx.Agent(t, "chat", rt)
	session := dbfx.ChatSession(t, agent)
	stamp := time.Now().UTC().Truncate(time.Microsecond)
	task := dbfx.Task(t, agent, testutil.Cols{"runtime_id": rt, "chat_session_id": session, "status": "running", "attempt": 1, "dispatched_at": stamp})
	dbfx.Insert(t, "daemon_token", testutil.Cols{"workspace_id": testWorkspaceID, "daemon_id": machine, "token_hash": auth.HashToken(token), "expires_at": time.Now().Add(time.Hour)})
	dir := t.TempDir()
	t.Setenv("LOCAL_UPLOAD_DIR", dir)
	h := *testHandler
	h.Storage = storage.NewLocalStorageFromEnv()
	const size = 92494132
	path := filepath.Join(dir, "data.zip")
	if err := os.WriteFile(path, []byte("PK"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}
	insert := func(chat string, bytes int64) string {
		return dbfx.Insert(t, "attachment", testutil.Cols{"workspace_id": testWorkspaceID, "chat_session_id": chat, "uploader_type": "member", "uploader_id": testUserID, "filename": "data.zip", "url": "/uploads/data.zip", "content_type": "application/zip", "size_bytes": bytes})
	}
	request := func(id, mode string) *http.Request {
		body := map[string]any{"claim": harness.Claim{Attempt: 1, DispatchedAt: stamp.Format(time.RFC3339Nano)}, "id": id}
		if mode != "" {
			body["mode"] = mode
		}
		r := testutil.JSONRequest("POST", "/harness/attachment", body)
		r.Header.Set("Authorization", "Bearer "+token)
		r = r.WithContext(middleware.WithDaemonContext(r.Context(), testWorkspaceID, machine))
		return testutil.WithURLParams(r, "taskId", task)
	}
	id := insert(session, size)
	testutil.Call(t, h.HarnessReadAttachment, request(id, "")).Want(413)
	var input harness.Attachment
	testutil.Call(t, h.HarnessReadAttachment, request(id, "input")).Want(200).JSON(&input)
	if input.ID != id || !input.DownloadOnly || len(input.Data) > 0 || input.ContentType != "application/zip" {
		t.Fatal("archive must be a reference at startup")
	}
	other := insert(dbfx.ChatSession(t, agent), size)
	for _, mode := range []string{"input", "download"} {
		testutil.Call(t, h.HarnessReadAttachment, request(other, mode)).Want(403)
		testutil.Call(t, h.HarnessReadAttachment, request(insert(session, maxUploadSize+1), mode)).Want(413)
	}
	testutil.Call(t, h.HarnessReadAttachment, request(id, "bad")).Want(400)
	res := testutil.Call(t, h.HarnessReadAttachment, request(id, "download")).Want(200)
	if res.Body.Len() != size || string(res.Body.Bytes()[:2]) != "PK" || res.Header().Get("Content-Length") != "92494132" {
		t.Fatal("incomplete download")
	}
}

func TestHarnessChatAttachmentHistoricalFailure(t *testing.T) {
	msg := db.ChatMessage{Role: "assistant", FailureReason: pgtype.Text{String: "agent_error.provider_auth_or_access", Valid: true}, Content: `POST /api/daemon/tasks/task/harness/attachment returned 403: {"error":"run attachment unavailable"}`}
	if got := chatMessageToResponse(msg, nil); got.FailureReason == nil || *got.FailureReason != "attachment_unavailable" || got.Content != msg.Content {
		t.Fatal("stored attachment error still reported as provider auth or lost details")
	}
}
