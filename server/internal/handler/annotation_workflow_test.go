package handler

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/assetstore"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

type annotationWorkflowStore struct {
	*assetstore.Store
	beforeUpload func(context.Context)
	beforeResume func(context.Context, string)
	failResume   func(context.Context, string) error
	onOpen       func(string)
}

func (s annotationWorkflowStore) ResumeOrStart(ctx context.Context, key string) (assetstore.Upload, error) {
	if s.beforeResume != nil {
		s.beforeResume(ctx, key)
	}
	if s.failResume != nil {
		if err := s.failResume(ctx, key); err != nil {
			return assetstore.Upload{}, err
		}
	}
	if s.beforeUpload != nil {
		s.beforeUpload(ctx)
	}
	return s.Store.ResumeOrStart(ctx, key)
}

func (s annotationWorkflowStore) Open(ctx context.Context, key string, byteRange *assetstore.ByteRange) (io.ReadCloser, error) {
	if s.onOpen != nil {
		s.onOpen(key)
	}
	return s.Store.Open(ctx, key, byteRange)
}

func TestAnnotationWorkflowPublishesVerifiedConvertedAsset(t *testing.T) {
	ctx := t.Context()
	scope := newAssetTestScope(t)
	ws, member := parseUUID(scope.ws), parseUUID(scope.member)
	fixture := testutil.New(testPool, scope.ws, scope.member)
	for _, table := range []string{
		"data_operation_run", "annotation_task", "annotation_task_item", "annotation_submission",
		"annotation_validation_report", "annotation_release_preparation", "dataset_release_candidate", "dataset_release_candidate_event",
		"agent_capability_binding", "agent_capability_execution_snapshot",
	} {
		fixture.Cleanup(t, "DELETE FROM "+table+" WHERE workspace_id=$1", scope.ws)
	}
	store, err := assetstore.NewLocal(t.TempDir() + "/managed")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h := *testHandler
	h.AssetTransfers = &service.AssetTransferService{Queries: h.Queries, TxStarter: h.TxStarter, Bytes: store, Policy: service.DefaultAssetStoragePolicy()}
	h.DataOperations = &service.DataOperationService{Queries: h.Queries, TxStarter: h.TxStarter, Transfers: h.AssetTransfers}

	var source bytes.Buffer
	archive := zip.NewWriter(&source)
	entry, err := archive.Create("example.png")
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(entry, image.NewNRGBA(image.Rect(0, 0, 16, 16))); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	spec := assetTestSpec(source.String())
	asset := scope.create(t, "Image archive", service.AssetVersionInput{
		Label: "source", SourceSummary: "Generated ZIP fixture", Metadata: service.AssetMetadata{Format: "zip"},
		Files: []service.AssetFileInput{{RelativePath: "images.zip", Role: "data", ContentType: "application/zip", SizeBytes: &spec.Size, SHA256: spec.SHA256}},
	})
	assetID, sourceVersion := asset.Asset.ID.String(), asset.Version.ID.String()
	files, err := h.Queries.ListAssetFiles(ctx, db.ListAssetFilesParams{WorkspaceID: ws, AssetID: asset.Asset.ID, VersionID: asset.Version.ID, PageLimit: 1})
	if err != nil || len(files) != 1 {
		t.Fatalf("source declaration: %v %v", files, err)
	}
	upload, err := h.AssetTransfers.Reserve(ctx, ws, asset.Asset.ID, asset.Version.ID, member, service.AssetUploadInput{
		ClientToken: "f80e32d2-2662-4a89-aed1-44c049ce37d9", Revision: asset.Version.Revision, FileID: files[0].ID.String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.AssetTransfers.Initialize(ctx, ws, upload.ID, member); err != nil {
		t.Fatal(err)
	}
	if err := h.AssetTransfers.PutPart(ctx, ws, upload.ID, member, 1, spec, &source); err != nil {
		t.Fatal(err)
	}
	if _, err := h.AssetTransfers.Complete(ctx, ws, upload.ID, member); err != nil {
		t.Fatal(err)
	}

	runtimeID := fixture.Runtime(t, "Annotation runtime", testutil.Cols{"owner_id": scope.owner, "visibility": "public"})
	agentID := fixture.Agent(t, "Dataset engineer", runtimeID)
	issueID := fixture.Issue(t, "Convert and annotate the image archive")
	boundTools := []string{"multica_start_data_operation", "multica_preview_data_operation", "multica_get_data_operation", "multica_control_data_operation", "multica_create_annotation_task", "multica_get_annotation_task", "multica_cancel_annotation_task", "multica_validate_annotation_task", "multica_prepare_dataset_release"}
	toolDigests := make(map[string]string, len(boundTools))
	for _, name := range boundTools {
		toolDigests[name] = multicaDatasetToolSchemaDigest(name)
	}
	bindRequest := scope.request("PUT", "/capabilities", scope.member, map[string]any{
		"provider": "multica", "provider_id": multicaDatasetCapabilityID,
		"provider_version": multicaDatasetProviderVer, "provider_digest": multicaDatasetProviderDigest(),
		"capability_key": multicaDatasetCapabilityKey, "tools": boundTools,
		"schema_digests": toolDigests, "expected_revision": 0,
	}, "id", agentID)
	testutil.Call(t, h.SaveAgentCapability, bindRequest).Want(http.StatusOK)
	claimRun := func(issueID, originator string) db.AgentCapabilityExecutionSnapshot {
		t.Helper()
		runID := fixture.Task(t, agentID, testutil.Cols{
			"runtime_id": runtimeID, "issue_id": issueID, "status": "running", "originator_user_id": originator,
			"accountable_user_id": originator, "originator_source": "direct_human",
		})
		run, err := h.Queries.GetAgentTask(ctx, parseUUID(runID))
		if err != nil {
			t.Fatal(err)
		}
		var claim AgentTaskResponse
		if err := h.snapshotClaimedAgentCapabilities(ctx, run, scope.ws, &claim); err != nil {
			t.Fatal(err)
		}
		snapshot, err := h.Queries.GetAgentCapabilityExecutionSnapshot(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	originalRun := claimRun(issueID, scope.member)
	runID := originalRun.TaskID.String()
	agentRequest := func(method string, body any, ids ...string) *http.Request {
		req := scope.request(method, "/", scope.owner, body, ids...)
		return testutil.WithHeaders(req, "X-Actor-Source", "task_token", "X-Task-ID", runID, "X-Agent-ID", agentID)
	}
	var operation service.DataOperationResponse
	operationRequest := map[string]any{
		"asset_id": assetID, "asset_version_id": sourceVersion, "operation": "unzip", "idempotency_key": "convert",
	}
	testutil.Call(t, h.CreateDataOperation, agentRequest("POST", operationRequest)).Want(http.StatusAccepted).JSON(&operation)
	t.Run("processing attribution", func(t *testing.T) {
		if operation.CreatedBy != scope.member {
			t.Fatalf("processing run recorded runtime owner %s as the creator, want originator %s", operation.CreatedBy, scope.member)
		}
	})
	checkedUnfinishedOutput := false
	h.AssetTransfers.Bytes = annotationWorkflowStore{Store: store, beforeUpload: func(ctx context.Context) {
		if checkedUnfinishedOutput {
			return
		}
		created, err := h.Queries.GetDataOperation(ctx, db.GetDataOperationParams{WorkspaceID: ws, ID: parseUUID(operation.ID)})
		if err != nil {
			t.Fatal(err)
		}
		if !created.OutputVersionID.Valid {
			return
		}
		versionParams := []string{"assetId", assetID, "versionId", created.OutputVersionID.String()}
		testutil.Call(t, h.PublishAssetVersion, scope.request("POST", "/", scope.owner, map[string]any{"revision": 1}, versionParams...)).Want(http.StatusConflict)
		testutil.Call(t, h.SaveAssetVersion, scope.request("PUT", "/", scope.owner, service.AssetVersionInput{
			Label: "altered-output", Revision: 1, SourceSummary: "An edit during upload",
		}, versionParams...)).Want(http.StatusConflict)
		checkedUnfinishedOutput = true
	}}
	fixture.Exec(t, "DELETE FROM member WHERE workspace_id=$1 AND user_id=$2", scope.ws, scope.member)
	if handled, err := h.DataOperations.Tick(ctx); err != nil || handled < 1 {
		t.Fatalf("conversion worker handled %d: %v", handled, err)
	}
	fixture.Member(t, scope.ws, scope.member, "member")
	if !checkedUnfinishedOutput {
		t.Fatal("worker could not continue the accepted conversion after its originating member left")
	}
	testutil.Call(t, h.GetDataOperation, agentRequest("GET", nil, "runId", operation.ID)).Want(http.StatusOK).JSON(&operation)
	if operation.Status != "succeeded" || operation.OutputVersionID == nil || operation.OutputManifestDigest == nil {
		t.Fatalf("conversion did not produce a verified version: %+v", operation)
	}
	outputVersion := *operation.OutputVersionID
	var stagingIntentID string
	var stagingObjectKey string
	if err := testPool.QueryRow(ctx, `SELECT id::text, object_key FROM asset_cleanup_intent
		WHERE store_id=$1 AND object_key LIKE '%/data-operation-staging/%' AND mode='object'
		ORDER BY id DESC LIMIT 1`, store.ID()).Scan(&stagingIntentID, &stagingObjectKey); err != nil {
		t.Fatalf("staging checkpoint was not registered for cleanup: %v", err)
	}
	fixture.Exec(t, "UPDATE asset_cleanup_intent SET not_before=now()-interval '1 hour' WHERE id=$1", stagingIntentID)
	if swept, err := h.AssetTransfers.Sweep(ctx); err != nil || swept < 1 {
		t.Fatalf("expired unreferenced staging checkpoint sweep handled %d intents: %v", swept, err)
	}
	var cleanupState string
	if err := testPool.QueryRow(ctx, "SELECT state FROM asset_cleanup_intent WHERE id=$1", stagingIntentID).Scan(&cleanupState); err != nil || cleanupState != "complete" {
		t.Fatalf("staging cleanup intent state = %q, %v", cleanupState, err)
	}
	if _, err := store.Open(ctx, stagingObjectKey, nil); err == nil {
		t.Fatal("expired checkpoint staging object was not deleted")
	}
	var outputFiles service.AssetPage[service.AssetFileResponse]
	testutil.Call(t, h.ListAssetFiles, agentRequest("GET", nil, "assetId", assetID, "versionId", outputVersion)).Want(http.StatusOK).JSON(&outputFiles)
	if len(outputFiles.Items) != 1 || !outputFiles.Items[0].Managed || outputFiles.Items[0].ContentType != "image/png" {
		t.Fatalf("unexpected conversion files: %+v", outputFiles.Items)
	}
	var outputObjectKey string
	if err := testPool.QueryRow(ctx, `SELECT object_key FROM asset_object_receipt
		WHERE workspace_id=$1 AND asset_id=$2 AND version_id=$3 AND file_id=$4
		AND detached_at IS NULL AND deleted_at IS NULL`, scope.ws, assetID, outputVersion, outputFiles.Items[0].ID).Scan(&outputObjectKey); err != nil {
		t.Fatalf("read active output object receipt: %v", err)
	}
	protectedCleanupID := dbid.NewV7()
	if _, err := testPool.Exec(ctx, `INSERT INTO asset_cleanup_intent
		(id,workspace_id,store_id,object_key,backend_upload_id,not_before,mode)
		VALUES ($1,$2,$3,$4,'',now()-interval '1 hour','object')`, protectedCleanupID, scope.ws, store.ID(), outputObjectKey); err != nil {
		t.Fatalf("schedule cleanup for referenced output object: %v", err)
	}
	if swept, err := h.AssetTransfers.Sweep(ctx); err != nil || swept != 0 {
		t.Fatalf("cleanup removed an object with an active receipt, swept=%d err=%v", swept, err)
	}
	var protectedCleanupState string
	if err := testPool.QueryRow(ctx, "SELECT state FROM asset_cleanup_intent WHERE id=$1", protectedCleanupID).Scan(&protectedCleanupState); err != nil || protectedCleanupState != "pending" {
		t.Fatalf("referenced-object cleanup state = %q, %v", protectedCleanupState, err)
	}
	if _, err := store.Open(ctx, outputObjectKey, nil); err != nil {
		t.Fatalf("cleanup deleted an object with an active receipt: %v", err)
	}
	fixture.Exec(t, "DELETE FROM asset_cleanup_intent WHERE id=$1", protectedCleanupID)

	var task annotationTaskResponse
	annotationRequest := createAnnotationTaskRequest{
		AssetID: assetID, AssetVersionID: outputVersion, FileIDs: []string{outputFiles.Items[0].ID.String()}, IdempotencyKey: "annotate",
		LabelSchema: service.AnnotationLabelSchema{Labels: []service.AnnotationLabel{{ID: "object", Name: "Object", Color: "#ffffff"}}},
	}
	t.Run("originator does not inherit runtime owner access", func(t *testing.T) {
		var ownerOperation service.DataOperationResponse
		testutil.Call(t, h.CreateDataOperation, scope.request("POST", "/", scope.owner, map[string]any{
			"asset_id": assetID, "asset_version_id": outputVersion, "operation": "clean", "idempotency_key": "owner-operation",
		})).Want(http.StatusAccepted).JSON(&ownerOperation)
		runParams := []string{"runId", ownerOperation.ID}
		testutil.Call(t, h.GetDataOperation, agentRequest("GET", nil, runParams...)).Want(http.StatusForbidden)
		testutil.Call(t, h.PauseDataOperation, agentRequest("POST", map[string]any{
			"expected_revision": ownerOperation.Revision,
		}, runParams...)).Want(http.StatusForbidden)
		var links struct {
			DataOperations []service.DataOperationResponse `json:"data_operations"`
		}
		testutil.Call(t, h.GetAssetWorkflowLinks, agentRequest("GET", nil, "assetId", assetID, "versionId", outputVersion)).Want(http.StatusOK).JSON(&links)
		if len(links.DataOperations) != 1 || links.DataOperations[0].ID != operation.ID {
			t.Fatalf("asset links must show only runs visible to the originator, got %+v", links.DataOperations)
		}
		var ownerTask annotationTaskResponse
		ownerRequest := annotationRequest
		ownerRequest.AssigneeID = scope.owner
		ownerRequest.IdempotencyKey = "owner-annotation"
		testutil.Call(t, h.CreateAnnotationTask, scope.request("POST", "/", scope.owner, ownerRequest)).Want(http.StatusOK).JSON(&ownerTask)
		taskParams := []string{"taskId", ownerTask.ID}
		testutil.Call(t, h.GetAnnotationTask, agentRequest("GET", nil, taskParams...)).Want(http.StatusForbidden)
		testutil.Call(t, h.ValidateAnnotationTask, agentRequest("POST", nil, taskParams...)).Want(http.StatusForbidden)
		testutil.Call(t, h.PrepareAnnotationTaskRelease, agentRequest("POST", map[string]any{
			"expected_revision": ownerTask.Revision,
		}, taskParams...)).Want(http.StatusForbidden)
	})
	t.Run("verified output requires successful operation", func(t *testing.T) {
		defer fixture.Exec(t, "UPDATE data_operation_run SET status='succeeded' WHERE workspace_id=$1 AND id=$2", ws, operation.ID)
		for _, status := range []string{"running", "paused", "failed", "cancelled"} {
			t.Run(status, func(t *testing.T) {
				fixture.Exec(t, "UPDATE data_operation_run SET status=$3 WHERE workspace_id=$1 AND id=$2", ws, operation.ID, status)
				testutil.Call(t, h.CreateAnnotationTask, agentRequest("POST", annotationRequest)).Want(http.StatusConflict)
				preview := map[string]any{"asset_id": assetID, "asset_version_id": outputVersion, "operation": "clean"}
				testutil.Call(t, h.PreviewDataOperation, agentRequest("POST", preview)).Want(http.StatusConflict)
				preview["idempotency_key"] = "clean-before-completion"
				testutil.Call(t, h.CreateDataOperation, agentRequest("POST", preview)).Want(http.StatusConflict)
			})
		}
	})
	testutil.Call(t, h.CreateAnnotationTask, agentRequest("POST", annotationRequest)).Want(http.StatusOK).JSON(&task)
	cancelRequest := annotationRequest
	cancelRequest.IdempotencyKey = "cancel-annotation"
	var cancellableTask annotationTaskResponse
	testutil.Call(t, h.CreateAnnotationTask, agentRequest("POST", cancelRequest)).Want(http.StatusOK).JSON(&cancellableTask)
	var cancelledTask annotationTaskResponse
	testutil.Call(t, h.CancelAnnotationTask, agentRequest("POST", map[string]any{
		"expected_revision": cancellableTask.Revision,
	}, "taskId", cancellableTask.ID)).Want(http.StatusOK).JSON(&cancelledTask)
	if cancelledTask.Status != "cancelled" || cancelledTask.Revision != cancellableTask.Revision+1 {
		t.Fatalf("unexpected cancelled task: %+v", cancelledTask)
	}
	testutil.Call(t, h.CancelAnnotationTask, agentRequest("POST", map[string]any{
		"expected_revision": cancellableTask.Revision,
	}, "taskId", cancellableTask.ID)).Want(http.StatusConflict)
	workspace, err := h.Queries.GetWorkspace(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	if task.PageURL != "/"+workspace.Slug+"/annotations?task="+task.ID || task.CanReview ||
		task.CreatedBy != scope.member || task.SourceManifestDigest != *operation.OutputManifestDigest {
		t.Fatalf("invalid annotation handoff: %+v", task)
	}
	taskParams := []string{"taskId", task.ID}
	t.Run("originator must still be a workspace member", func(t *testing.T) {
		nonmember := fixture.User(t, "Former member", scope.ws+"-former@example.test")
		otherRun := claimRun(issueID, nonmember)
		request := testutil.WithHeaders(agentRequest("GET", nil, taskParams...), "X-Task-ID", otherRun.TaskID.String())
		testutil.Call(t, h.GetAnnotationTask, request).Want(http.StatusForbidden)
	})
	var item annotationTaskItemResponse
	testutil.Call(t, h.ClaimAnnotationTaskItem, scope.request("POST", "/", scope.member, map[string]any{"expected_revision": task.Revision}, taskParams...)).Want(http.StatusOK).JSON(&item)
	itemParams := append([]string{"itemId", item.ID}, taskParams...)
	annotations := json.RawMessage(`[{"id":"box","labelId":"object","type":"rectangle","points":[{"x":1,"y":2},{"x":10,"y":12}]}]`)
	testutil.Call(t, h.SaveAnnotationTaskDraft, scope.request("PUT", "/", scope.member, map[string]any{
		"expected_revision": item.DraftRevision, "annotations": annotations,
	}, itemParams...)).Want(http.StatusOK).JSON(&item)
	testutil.Call(t, h.SubmitAnnotationTaskItem, scope.request("POST", "/", scope.member, map[string]any{
		"expected_revision": item.DraftRevision,
	}, itemParams...)).Want(http.StatusOK)
	testutil.Call(t, h.GetAnnotationTaskItem, scope.request("GET", "/", scope.member, nil, itemParams...)).Want(http.StatusOK).JSON(&item)
	firstSubmission := item.Submission
	if firstSubmission == nil {
		t.Fatal("expected the first submission snapshot")
	}
	var uploadFailures, checkpointReads, sourceImageReads int
	resumeStarted := make(chan struct{})
	resumeRelease := make(chan struct{})
	var resumeOnce sync.Once
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(resumeRelease) })
	h.AssetTransfers.Bytes = annotationWorkflowStore{
		Store: store,
		beforeResume: func(ctx context.Context, key string) {
			if !strings.Contains(key, "/uploads/") {
				return
			}
			resumeOnce.Do(func() {
				close(resumeStarted)
				select {
				case <-resumeRelease:
				case <-ctx.Done():
				}
			})
		},
		failResume: func(_ context.Context, key string) error {
			if strings.Contains(key, "/uploads/") && uploadFailures == 0 {
				uploadFailures++
				return errors.New("temporary candidate upload failure")
			}
			return nil
		},
		onOpen: func(key string) {
			if strings.Contains(key, "/annotation-release-staging/") {
				checkpointReads++
			} else {
				sourceImageReads++
			}
		},
	}
	testutil.Call(t, h.GetAnnotationTask, agentRequest("GET", nil, taskParams...)).Want(http.StatusOK).JSON(&task)
	prepareRequest := map[string]any{"expected_revision": task.Revision}
	var queuedPreparation service.AnnotationReleasePreparationView
	testutil.Call(t, h.PrepareAnnotationTaskRelease, agentRequest("POST", prepareRequest, taskParams...)).
		Want(http.StatusAccepted).JSON(&queuedPreparation)
	workerDone := make(chan error, 1)
	go func() {
		_, err := h.annotationTasks().TickReleasePreparation(t.Context())
		workerDone <- err
	}()
	select {
	case <-resumeStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("candidate preparation did not reach its upload stage")
	}
	var runningTask annotationTaskResponse
	testutil.Call(t, h.GetAnnotationTask, agentRequest("GET", nil, taskParams...)).Want(http.StatusOK).JSON(&runningTask)
	if runningTask.ReleasePreparation == nil || runningTask.ReleasePreparation.Status != "running" {
		t.Fatalf("task query did not expose the active candidate preparation: %+v", runningTask.ReleasePreparation)
	}
	var progress struct {
		Stage          string `json:"stage"`
		CompletedItems int    `json:"completed_items"`
		TotalItems     int    `json:"total_items"`
	}
	if err := json.Unmarshal(runningTask.ReleasePreparation.Progress, &progress); err != nil {
		t.Fatalf("decode persisted candidate preparation progress: %v", err)
	}
	if progress.Stage != "packaging" || progress.CompletedItems != 1 || progress.TotalItems != 1 {
		t.Fatalf("task query returned incomplete preparation progress while upload was blocked: %+v", progress)
	}
	releaseOnce.Do(func() { close(resumeRelease) })
	select {
	case err := <-workerDone:
		if err != nil {
			t.Fatalf("run annotation release preparation before simulated crash: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("candidate preparation did not finish after upload resumed")
	}
	rows, err := testPool.Exec(ctx, `UPDATE asset_upload_session SET lease_until=now()-interval '1 second'
		WHERE workspace_id=$1 AND asset_id=$2 AND state='initializing'`, ws, asset.Asset.ID)
	if err != nil {
		t.Fatalf("expire interrupted candidate upload lease: %v", err)
	}
	if rows.RowsAffected() != 1 {
		t.Fatalf("expire interrupted candidate upload lease affected %d rows", rows.RowsAffected())
	}
	candidate := prepareAnnotationReleaseCandidate(t, h, agentRequest, prepareRequest, taskParams)
	if uploadFailures != 1 || checkpointReads != 1 || sourceImageReads != 1 {
		t.Fatalf("preparation retry did not restore its archive checkpoint: upload failures=%d checkpoint reads=%d source reads=%d", uploadFailures, checkpointReads, sourceImageReads)
	}
	if candidate.Candidate.Status != "pending_review" || candidate.Version.ReviewStatus != "pending" || candidate.Version.PublicationStatus != "draft" {
		t.Fatalf("unexpected candidate state: %+v", candidate)
	}
	if got := fixture.Count(t, `SELECT count(*) FROM annotation_release_preparation
		WHERE workspace_id=$1 AND annotation_task_id=$2 AND annotation_task_revision=$3
		AND status='succeeded' AND candidate_id=$4 AND progress->>'completed_items'='1'`,
		ws, task.ID, task.Revision, candidate.Candidate.ID); got != 1 {
		t.Fatal("candidate preparation did not persist its completion, progress, and candidate reference")
	}
	var checkpointRaw []byte
	if err := testPool.QueryRow(ctx, `SELECT archive_checkpoint FROM annotation_release_preparation
		WHERE workspace_id=$1 AND annotation_task_id=$2 AND annotation_task_revision=$3`,
		ws, task.ID, task.Revision).Scan(&checkpointRaw); err != nil {
		t.Fatal(err)
	}
	var checkpoint struct {
		ObjectKey string `json:"object_key"`
		SizeBytes int64  `json:"size_bytes"`
		SHA256    string `json:"sha256"`
	}
	if err := json.Unmarshal(checkpointRaw, &checkpoint); err != nil || checkpoint.ObjectKey == "" || checkpoint.SizeBytes <= 0 || len(checkpoint.SHA256) != 64 {
		t.Fatalf("invalid persisted annotation archive checkpoint: %s, %v", checkpointRaw, err)
	}
	checkpointReader, err := h.AssetTransfers.Bytes.Open(ctx, checkpoint.ObjectKey, nil)
	if err != nil {
		t.Fatalf("open staged annotation archive: %v", err)
	}
	checkpointBytes, readErr := io.ReadAll(checkpointReader)
	closeErr := checkpointReader.Close()
	digest := sha256.Sum256(checkpointBytes)
	if readErr != nil || closeErr != nil || int64(len(checkpointBytes)) != checkpoint.SizeBytes || hex.EncodeToString(digest[:]) != checkpoint.SHA256 {
		t.Fatalf("staged annotation archive failed digest verification: size=%d read=%v close=%v", len(checkpointBytes), readErr, closeErr)
	}
	if got := fixture.Count(t, `SELECT count(*) FROM asset_cleanup_intent WHERE workspace_id=$1 AND object_key=$2 AND mode='object'`, ws, checkpoint.ObjectKey); got != 1 {
		t.Fatal("annotation archive checkpoint is missing its staging cleanup intent")
	}
	if got := fixture.Count(t, "SELECT count(*) FROM dataset_release_candidate WHERE workspace_id=$1 AND id=$2 AND created_by=$3", ws, candidate.Candidate.ID, member); got != 1 {
		t.Fatal("candidate did not retain the authorizing originator")
	}
	firstCandidateID, firstVersionID := candidate.Candidate.ID.String(), candidate.Version.ID.String()
	t.Run("failed candidate preparation can be retried idempotently", func(t *testing.T) {
		retryTaskRequest := annotationRequest
		retryTaskRequest.IdempotencyKey = "retry-release-preparation"
		var retryTask annotationTaskResponse
		testutil.Call(t, h.CreateAnnotationTask, agentRequest("POST", retryTaskRequest)).
			Want(http.StatusOK).JSON(&retryTask)
		retryTaskParams := []string{"taskId", retryTask.ID}
		var retryItem annotationTaskItemResponse
		testutil.Call(t, h.ClaimAnnotationTaskItem, scope.request("POST", "/", scope.member,
			map[string]any{"expected_revision": retryTask.Revision}, retryTaskParams...)).
			Want(http.StatusOK).JSON(&retryItem)
		retryItemParams := append([]string{"itemId", retryItem.ID}, retryTaskParams...)
		testutil.Call(t, h.SaveAnnotationTaskDraft, scope.request("PUT", "/", scope.member, map[string]any{
			"expected_revision": retryItem.DraftRevision, "annotations": annotations,
		}, retryItemParams...)).Want(http.StatusOK).JSON(&retryItem)
		testutil.Call(t, h.SubmitAnnotationTaskItem, scope.request("POST", "/", scope.member, map[string]any{
			"expected_revision": retryItem.DraftRevision,
		}, retryItemParams...)).Want(http.StatusOK)
		testutil.Call(t, h.GetAnnotationTask, agentRequest("GET", nil, retryTaskParams...)).
			Want(http.StatusOK).JSON(&retryTask)

		preparationRequest := map[string]any{"expected_revision": retryTask.Revision}
		var failedPreparation service.AnnotationReleasePreparationView
		testutil.Call(t, h.PrepareAnnotationTaskRelease, agentRequest("POST", preparationRequest, retryTaskParams...)).
			Want(http.StatusAccepted).JSON(&failedPreparation)
		h.AssetTransfers.Bytes = annotationWorkflowStore{
			Store: store,
			failResume: func(_ context.Context, key string) error {
				if strings.Contains(key, "/uploads/") {
					return errors.New("persistent candidate upload failure")
				}
				return nil
			},
		}
		for attempt := 0; attempt < 5; attempt++ {
			if _, err := h.annotationTasks().TickReleasePreparation(t.Context()); err != nil {
				t.Fatalf("fail candidate preparation attempt %d: %v", attempt+1, err)
			}
		}
		testutil.Call(t, h.GetAnnotationTask, agentRequest("GET", nil, retryTaskParams...)).
			Want(http.StatusOK).JSON(&retryTask)
		if retryTask.ReleasePreparation == nil || retryTask.ReleasePreparation.Status != "failed" {
			t.Fatalf("preparation did not reach its retry limit: %+v", retryTask.ReleasePreparation)
		}
		rows, err := testPool.Exec(ctx, `UPDATE asset_upload_session SET lease_until=now()-interval '1 second'
			WHERE workspace_id=$1 AND asset_id=$2 AND state='initializing'`, ws, assetID)
		if err != nil {
			t.Fatalf("expire failed preparation upload lease: %v", err)
		}
		if rows.RowsAffected() != 1 {
			t.Fatalf("expire failed preparation upload lease affected %d rows", rows.RowsAffected())
		}

		h.AssetTransfers.Bytes = store
		preparationRequest["retry_key"] = "manual-retry-1"
		var retriedPreparation service.AnnotationReleasePreparationView
		testutil.Call(t, h.PrepareAnnotationTaskRelease, agentRequest("POST", preparationRequest, retryTaskParams...)).
			Want(http.StatusAccepted).JSON(&retriedPreparation)
		if retriedPreparation.ID == failedPreparation.ID || retriedPreparation.Status != "queued" {
			t.Fatalf("explicit retry did not create a new queued run: %+v", retriedPreparation)
		}
		if _, err := h.annotationTasks().TickReleasePreparation(t.Context()); err != nil {
			t.Fatalf("complete explicit candidate preparation retry: %v", err)
		}
		repeatedRetry := testutil.Call(t, h.PrepareAnnotationTaskRelease,
			agentRequest("POST", preparationRequest, retryTaskParams...)).Want(http.StatusAccepted)
		var repeatedPreparation service.AnnotationReleasePreparationView
		repeatedRetry.JSON(&repeatedPreparation)
		if repeatedPreparation.ID != retriedPreparation.ID || repeatedPreparation.Status != "succeeded" {
			t.Fatalf("same retry key did not return its completed run: %+v", repeatedPreparation)
		}
		preparationRequest["retry_key"] = "manual-retry-2"
		testutil.Call(t, h.PrepareAnnotationTaskRelease,
			agentRequest("POST", preparationRequest, retryTaskParams...)).Want(http.StatusConflict)
	})
	retryRun := claimRun(fixture.Issue(t, "Continue the annotation review"), scope.member)
	runID = retryRun.TaskID.String()
	var repeatedOperation service.DataOperationResponse
	testutil.Call(t, h.CreateDataOperation, agentRequest("POST", operationRequest)).Want(http.StatusAccepted).JSON(&repeatedOperation)
	var repeatedTask annotationTaskResponse
	testutil.Call(t, h.CreateAnnotationTask, agentRequest("POST", annotationRequest)).Want(http.StatusOK).JSON(&repeatedTask)
	repeatedCandidate := prepareAnnotationReleaseCandidate(t, h, agentRequest, prepareRequest, taskParams)
	if repeatedOperation.ID != operation.ID || repeatedTask.ID != task.ID || repeatedCandidate.Candidate.ID != candidate.Candidate.ID {
		t.Fatalf("retry created different records: operation=%s task=%s candidate=%s", repeatedOperation.ID, repeatedTask.ID, repeatedCandidate.Candidate.ID)
	}
	if got := fixture.Count(t, `SELECT count(*) FROM annotation_release_preparation
		WHERE workspace_id=$1 AND annotation_task_id=$2 AND annotation_task_revision=$3`, ws, task.ID, task.Revision); got != 1 {
		t.Fatal("retry created a duplicate annotation release preparation")
	}
	for table, id := range map[string]string{"data_operation_run": operation.ID, "annotation_task": task.ID, "dataset_release_candidate": firstCandidateID} {
		if got := fixture.Count(t, "SELECT count(*) FROM "+table+" WHERE workspace_id=$1 AND id=$2 AND origin_agent_task_id=$3 AND origin_capability_snapshot_id=$4", ws, id, originalRun.TaskID, originalRun.ID); got != 1 {
			t.Fatalf("%s/%s did not retain its original authorized run and snapshot", table, id)
		}
	}

	firstCandidateParams := []string{"candidateId", firstCandidateID}
	firstVersionParams := []string{"assetId", assetID, "versionId", firstVersionID}
	firstReview := map[string]any{"expected_revision": candidate.Candidate.Revision, "decision": "approved"}
	firstPublish := map[string]any{"revision": candidate.Version.Revision}
	testutil.Call(t, h.ReviewAnnotationTaskReleaseCandidate, agentRequest("POST", firstReview, firstCandidateParams...)).Want(http.StatusForbidden)
	testutil.Call(t, h.RequestAnnotationTaskChanges, agentRequest("POST", nil, taskParams...)).Want(http.StatusForbidden)
	testutil.Call(t, h.PublishAssetVersion, scope.request("POST", "/", scope.owner, firstPublish, firstVersionParams...)).Want(http.StatusConflict)
	// Return the submitted sample against the first candidate, then resubmit it.
	testutil.Call(t, h.GetAnnotationTask, agentRequest("GET", nil, taskParams...)).Want(http.StatusOK).JSON(&task)
	testutil.Call(t, h.RequestAnnotationTaskChanges, scope.request("POST", "/", scope.owner, map[string]any{
		"expected_revision": task.Revision, "reason": "Adjust the box",
		"items": []map[string]any{{"item_id": item.ID, "submission_revision": firstSubmission.Revision}},
	}, taskParams...)).Want(http.StatusCreated)
	testutil.Call(t, h.ReviewAnnotationTaskReleaseCandidate, scope.request("POST", "/", scope.owner, firstReview, firstCandidateParams...)).Want(http.StatusConflict)
	testutil.Call(t, h.PrepareAnnotationTaskRelease, agentRequest("POST", prepareRequest, taskParams...)).Want(http.StatusConflict)
	testutil.Call(t, h.GetAnnotationTask, agentRequest("GET", nil, taskParams...)).Want(http.StatusOK).JSON(&task)
	if task.Status != "changes_requested" {
		t.Fatalf("expected returned task, got %s", task.Status)
	}
	testutil.Call(t, h.ClaimAnnotationTaskItem, scope.request("POST", "/", scope.member, map[string]any{"expected_revision": task.Revision}, taskParams...)).Want(http.StatusOK).JSON(&item)
	if item.ID != itemParams[1] || item.SubmissionRevision != firstSubmission.Revision || string(item.Draft) == "[]" {
		t.Fatalf("returned sample did not retain the first submission as its new draft: %+v", item)
	}
	updatedAnnotations := json.RawMessage(`[{"id":"box","labelId":"object","type":"rectangle","points":[{"x":1,"y":2},{"x":12,"y":14}]}]`)
	testutil.Call(t, h.SaveAnnotationTaskDraft, scope.request("PUT", "/", scope.member, map[string]any{
		"expected_revision": item.DraftRevision, "annotations": updatedAnnotations,
	}, itemParams...)).Want(http.StatusOK).JSON(&item)
	testutil.Call(t, h.SubmitAnnotationTaskItem, scope.request("POST", "/", scope.member, map[string]any{
		"expected_revision": item.DraftRevision,
	}, itemParams...)).Want(http.StatusOK)
	item = annotationTaskItemResponse{}
	testutil.Call(t, h.GetAnnotationTaskItem, scope.request("GET", "/", scope.member, nil, itemParams...)).Want(http.StatusOK).JSON(&item)
	revisedSubmission := item.Submission
	if revisedSubmission == nil || revisedSubmission.Revision != firstSubmission.Revision+1 || revisedSubmission.ContentDigest == firstSubmission.ContentDigest {
		t.Fatalf("expected a distinct submission revision, got %+v", revisedSubmission)
	}
	if got := fixture.Count(t, "SELECT count(*) FROM annotation_submission WHERE workspace_id=$1 AND id=$2 AND content_digest=$3", ws, firstSubmission.ID, firstSubmission.ContentDigest); got != 1 {
		t.Fatal("the first submission snapshot was modified or removed during rework")
	}
	testutil.Call(t, h.GetAnnotationTask, agentRequest("GET", nil, taskParams...)).Want(http.StatusOK).JSON(&task)
	candidate = prepareAnnotationReleaseCandidate(t, h, agentRequest, map[string]any{"expected_revision": task.Revision}, taskParams)
	if candidate.Candidate.ID.String() == firstCandidateID || candidate.Version.ID.String() == firstVersionID || candidate.Candidate.Status != "pending_review" {
		t.Fatalf("revised submission did not produce a new candidate version: %+v", candidate)
	}
	if got := fixture.Count(t, "SELECT count(*) FROM dataset_release_candidate WHERE workspace_id=$1 AND id=$2 AND origin_agent_task_id=$3 AND origin_capability_snapshot_id=$4", ws, candidate.Candidate.ID, retryRun.TaskID, retryRun.ID); got != 1 {
		t.Fatal("new candidate did not record the run and snapshot that created it")
	}

	var revalidation service.AnnotationValidationReport
	testutil.Call(t, h.ValidateAnnotationTask, agentRequest("POST", nil, taskParams...)).Want(http.StatusCreated).JSON(&revalidation)
	if !revalidation.Passed || revalidation.ID == candidate.Candidate.ValidationReportID.String() ||
		revalidation.SnapshotDigest != candidate.Candidate.AnnotationSnapshotDigest {
		t.Fatalf("unexpected second validation: %+v", revalidation)
	}
	review := map[string]any{"expected_revision": candidate.Candidate.Revision, "decision": "approved"}
	candidateParams := []string{"candidateId", candidate.Candidate.ID.String()}
	versionParams := []string{"assetId", assetID, "versionId", candidate.Version.ID.String()}
	publish := map[string]any{"revision": candidate.Version.Revision}
	testutil.Call(t, h.PublishAssetVersion, scope.request("POST", "/", scope.owner, publish, versionParams...)).Want(http.StatusConflict)
	testutil.Call(t, h.ReviewAnnotationTaskReleaseCandidate, scope.request("POST", "/", scope.owner, review, candidateParams...)).Want(http.StatusOK).JSON(&candidate)
	testutil.Call(t, h.PublishAssetVersion, scope.request("POST", "/", scope.member, publish, versionParams...)).Want(http.StatusForbidden)
	var published service.AssetVersionResponse
	testutil.Call(t, h.PublishAssetVersion, scope.request("POST", "/", scope.owner, publish, versionParams...)).Want(http.StatusOK).JSON(&published)
	if published.PublicationStatus != "published" || published.ReviewStatus != "approved" ||
		published.VerificationStatus != "verified" || published.ManifestDigest != candidate.Candidate.CandidateManifestDigest {
		t.Fatalf("unexpected published version: %+v", published)
	}
	testutil.Call(t, h.PublishAssetVersion, scope.request("POST", "/", scope.owner, firstPublish, firstVersionParams...)).Want(http.StatusConflict)
	if n := fixture.Count(t, "SELECT count(*) FROM asset_relation WHERE workspace_id=$1 AND asset_id=$2 AND kind='derived_from'", ws, assetID); n != 4 {
		t.Fatalf("expected conversion lineage and three annotation candidate links, got %d", n)
	}
	var converted service.AssetVersionResponse
	testutil.Call(t, h.PublishAssetVersion, scope.request("POST", "/", scope.owner, map[string]any{"revision": 1}, "assetId", assetID, "versionId", outputVersion)).Want(http.StatusOK).JSON(&converted)
	if converted.PublicationStatus != "published" || converted.ManifestDigest.String != *operation.OutputManifestDigest {
		t.Fatalf("verified conversion output did not publish with its recorded manifest: %+v", converted)
	}

	brokenSourceRequest := annotationRequest
	brokenSourceRequest.IdempotencyKey = "source-change-failure"
	var sourceChangeTask annotationTaskResponse
	testutil.Call(t, h.CreateAnnotationTask, agentRequest("POST", brokenSourceRequest)).Want(http.StatusOK).JSON(&sourceChangeTask)
	sourceChangeTaskParams := []string{"taskId", sourceChangeTask.ID}
	var sourceChangeItem annotationTaskItemResponse
	testutil.Call(t, h.ClaimAnnotationTaskItem, scope.request("POST", "/", scope.member, map[string]any{
		"expected_revision": sourceChangeTask.Revision,
	}, sourceChangeTaskParams...)).Want(http.StatusOK).JSON(&sourceChangeItem)
	sourceChangeItemParams := append([]string{"itemId", sourceChangeItem.ID}, sourceChangeTaskParams...)
	testutil.Call(t, h.SaveAnnotationTaskDraft, scope.request("PUT", "/", scope.member, map[string]any{
		"expected_revision": sourceChangeItem.DraftRevision, "annotations": annotations,
	}, sourceChangeItemParams...)).Want(http.StatusOK).JSON(&sourceChangeItem)
	testutil.Call(t, h.SubmitAnnotationTaskItem, scope.request("POST", "/", scope.member, map[string]any{
		"expected_revision": sourceChangeItem.DraftRevision,
	}, sourceChangeItemParams...)).Want(http.StatusOK)
	testutil.Call(t, h.GetAnnotationTask, agentRequest("GET", nil, sourceChangeTaskParams...)).Want(http.StatusOK).JSON(&sourceChangeTask)
	sourceChangeCandidate := prepareAnnotationReleaseCandidate(t, h, agentRequest, map[string]any{
		"expected_revision": sourceChangeTask.Revision,
	}, sourceChangeTaskParams)
	fixture.Exec(t, "UPDATE asset_file SET sha256=$4 WHERE workspace_id=$1 AND asset_id=$2 AND version_id=$3 AND id=$5",
		ws, assetID, outputVersion, "0000000000000000000000000000000000000000000000000000000000000000", outputFiles.Items[0].ID.String())
	var failedSourceReport service.AnnotationValidationReport
	testutil.Call(t, h.ValidateAnnotationTask, agentRequest("POST", nil, sourceChangeTaskParams...)).Want(http.StatusCreated).JSON(&failedSourceReport)
	if failedSourceReport.Passed || len(failedSourceReport.Issues) == 0 || failedSourceReport.Issues[0].Code != "source_manifest_changed" {
		t.Fatalf("source change validation did not report the invalid source: %+v", failedSourceReport)
	}
	if got := fixture.Count(t, "SELECT count(*) FROM annotation_task WHERE workspace_id=$1 AND id=$2 AND status='failed'", ws, sourceChangeTask.ID); got != 1 {
		t.Fatal("source change did not fail the annotation task")
	}
	if got := fixture.Count(t, "SELECT count(*) FROM dataset_release_candidate WHERE workspace_id=$1 AND id=$2 AND status='invalidated'", ws, sourceChangeCandidate.Candidate.ID); got != 1 {
		t.Fatal("source change did not invalidate the pending candidate")
	}
	if got := fixture.Count(t, "SELECT count(*) FROM asset_version WHERE workspace_id=$1 AND asset_id=$2 AND id=$3 AND review_status='rejected'", ws, assetID, sourceChangeCandidate.Version.ID); got != 1 {
		t.Fatal("source change did not reject the candidate asset version")
	}
	if got := fixture.Count(t, "SELECT count(*) FROM dataset_release_candidate_event WHERE workspace_id=$1 AND candidate_id=$2 AND action='invalidated'", ws, sourceChangeCandidate.Candidate.ID); got != 1 {
		t.Fatal("source change did not record candidate invalidation")
	}
}

func prepareAnnotationReleaseCandidate(t *testing.T, h Handler, agentRequest func(string, any, ...string) *http.Request, body any, taskParams []string) service.AnnotationReleaseCandidate {
	t.Helper()
	var preparation service.AnnotationReleasePreparationView
	testutil.Call(t, h.PrepareAnnotationTaskRelease, agentRequest("POST", body, taskParams...)).
		Want(http.StatusAccepted).JSON(&preparation)
	for attempt := 0; attempt < 5; attempt++ {
		if preparation.Status != "succeeded" {
			if _, err := h.annotationTasks().TickReleasePreparation(t.Context()); err != nil {
				t.Fatalf("run annotation release preparation: %v", err)
			}
		}
		var task annotationTaskResponse
		testutil.Call(t, h.GetAnnotationTask, agentRequest("GET", nil, taskParams...)).Want(http.StatusOK).JSON(&task)
		if task.ReleasePreparation == nil {
			t.Fatal("annotation task response omitted its release preparation")
		}
		preparation = *task.ReleasePreparation
		if preparation.Status == "succeeded" && preparation.Candidate != nil {
			return *preparation.Candidate
		}
		if preparation.Status == "failed" {
			t.Fatalf("annotation release preparation failed: %s progress=%s", preparation.ErrorCode, preparation.Progress)
		}
	}
	t.Fatalf("annotation release preparation did not finish, status %q", preparation.Status)
	return service.AnnotationReleaseCandidate{}
}
