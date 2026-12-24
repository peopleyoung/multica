package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/pkg/harness"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func inlineHarnessText(a harness.Attachment) bool {
	return !a.DownloadOnly && len(a.Data) <= harness.MaxInlineTextBytes && utf8.Valid(a.Data) && !strings.ContainsRune(string(a.Data), '\x00') && harness.InlineTextType(a.ContentType)
}

// os.Root confines product file transfer to the work directory, including
// symlink resolution. These operations do not execute code or replay writes.
func downloadHarnessAttachment(ctx context.Context, run *Client, task Task, workDir string, raw []byte) ([]byte, error) {
	var args struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	}
	if json.Unmarshal(raw, &args) != nil || !filepath.IsLocal(args.Path) {
		return nil, errors.New("invalid download path")
	}
	root, err := os.OpenRoot(workDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := root.MkdirAll(filepath.Dir(args.Path), 0700); err != nil {
		return nil, err
	}
	file, err := root.OpenFile(args.Path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	var size int64
	var contentType string
	var stream responseDecoder = func(resp *http.Response, body io.Reader) error {
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/octet-stream" ||
			resp.ContentLength < 0 || resp.ContentLength > protocol.MaxAttachmentBytes {
			return errors.New("invalid attachment download response")
		}
		contentType = resp.Header.Get("X-Multica-Attachment-Content-Type")
		var copyErr error
		size, copyErr = io.CopyN(file, body, resp.ContentLength)
		return copyErr
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	client := &http.Client{Transport: run.client.Transport, CheckRedirect: run.client.CheckRedirect}
	err = run.postJSONVia(ctx, client, "/api/daemon/tasks/"+task.ID+"/harness/attachment", attachmentRequest(task, args.ID, harness.AttachmentDownload), stream)
	err = errors.Join(err, file.Close())
	if err != nil {
		_ = root.Remove(args.Path)
		return nil, err
	}
	return json.Marshal(map[string]any{"path": args.Path, "bytes": size, "content_type": contentType})
}

func uploadHarnessArtifact(ctx context.Context, run *Client, base string, task Task, env map[string]string, workDir string, raw []byte) ([]byte, error) {
	var args struct {
		Path string `json:"path"`
	}
	if json.Unmarshal(raw, &args) != nil || !filepath.IsLocal(args.Path) || !strings.HasPrefix(env["MULTICA_TOKEN"], "mat_") {
		return nil, errors.New("invalid artifact request")
	}
	root, err := os.OpenRoot(workDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	file, err := root.Open(args.Path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 20<<20 {
		return nil, errors.New("artifact is not a supported regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, (20<<20)+1))
	if err != nil || len(data) > 20<<20 {
		return nil, errors.New("artifact exceeds upload limit")
	}
	client := &cli.APIClient{BaseURL: strings.TrimRight(base, "/"), WorkspaceID: task.WorkspaceID, Token: env["MULTICA_TOKEN"], AgentID: task.AgentID, TaskID: task.ID, HTTPClient: run.client}
	var result cli.AttachmentResponse
	if task.ChatSessionID != "" {
		result, err = client.UploadChatAttachment(ctx, data, filepath.Base(args.Path), task.ID)
	} else {
		result, err = client.UploadIssueAttachment(ctx, data, filepath.Base(args.Path), task.IssueID)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}
