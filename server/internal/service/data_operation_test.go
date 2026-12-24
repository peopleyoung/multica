package service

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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/assetstore"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

type checkpointAssetBytes struct {
	objects map[string][]byte
	parts   map[string]map[int32][]byte
}

func (s *checkpointAssetBytes) ID() string { return "checkpoint-test" }
func (s *checkpointAssetBytes) ResumeOrStart(_ context.Context, key string) (assetstore.Upload, error) {
	return assetstore.Upload{StoreID: s.ID(), Key: key, ID: key}, nil
}
func (s *checkpointAssetBytes) PutPart(_ context.Context, upload assetstore.Upload, number int32, spec assetstore.ObjectSpec, body io.Reader) (assetstore.Part, error) {
	data, err := io.ReadAll(body)
	if err != nil || int64(len(data)) != spec.Size {
		return assetstore.Part{}, assetstore.ErrIntegrity
	}
	digest := sha256.Sum256(data)
	if hex.EncodeToString(digest[:]) != spec.SHA256 {
		return assetstore.Part{}, assetstore.ErrIntegrity
	}
	if s.parts[upload.Key] == nil {
		s.parts[upload.Key] = make(map[int32][]byte)
	}
	s.parts[upload.Key][number] = data
	return assetstore.Part{Number: number, Size: spec.Size, SHA256: spec.SHA256, ETag: "part"}, nil
}
func (s *checkpointAssetBytes) Seal(_ context.Context, upload assetstore.Upload, parts []assetstore.Part, spec assetstore.ObjectSpec) (assetstore.Receipt, error) {
	var contents []byte
	for _, part := range parts {
		contents = append(contents, s.parts[upload.Key][part.Number]...)
	}
	digest := sha256.Sum256(contents)
	if int64(len(contents)) != spec.Size || hex.EncodeToString(digest[:]) != spec.SHA256 {
		return assetstore.Receipt{}, assetstore.ErrIntegrity
	}
	s.objects[upload.Key] = contents
	return assetstore.Receipt{StoreID: s.ID(), Key: upload.Key, ObjectSpec: spec}, nil
}
func (s *checkpointAssetBytes) Open(_ context.Context, key string, _ *assetstore.ByteRange) (io.ReadCloser, error) {
	contents, ok := s.objects[key]
	if !ok {
		return nil, assetstore.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(contents)), nil
}
func (s *checkpointAssetBytes) AbortStaging(context.Context, string) error { return nil }
func (s *checkpointAssetBytes) Delete(_ context.Context, key string) error {
	delete(s.objects, key)
	return nil
}

func TestNormalizeDataOperationOptionsRejectsUnknownAndTrailingValues(t *testing.T) {
	if got, err := normalizeDataOperationOptions("inspect", nil); err != nil || string(got) != `{}` {
		t.Fatalf("default options = %s, %v", got, err)
	}
	for _, raw := range []string{`{"shell":"echo unsafe"}`, `{} {}`, `[]`, `null`} {
		if _, err := normalizeDataOperationOptions("unzip", []byte(raw)); err == nil {
			t.Errorf("options %s were accepted", raw)
		}
	}
}

func TestDatasetWorkerCapacitySharesLimitAcrossWorkerTypes(t *testing.T) {
	ctx := t.Context()
	pool := sharedTestPool(t)
	queries := db.New(pool)
	fixture := testutil.New(pool, "", "")
	workspaceID, preparationID, leaseToken := dbid.NewV7(), dbid.NewV7(), dbid.NewV7()
	fixture.Workspace(t, "Dataset worker capacity", "dataset-capacity-"+workspaceID.String(), testutil.Cols{"id": workspaceID})
	fixture.Cleanup(t, "DELETE FROM annotation_release_preparation WHERE workspace_id=$1", workspaceID)
	fixture.Insert(t, "annotation_release_preparation", testutil.Cols{
		"id": preparationID, "workspace_id": workspaceID, "annotation_task_id": dbid.NewV7(),
		"annotation_task_revision": 1, "created_by": dbid.NewV7(),
		"source_manifest_digest": strings.Repeat("a", 64), "annotation_snapshot_digest": strings.Repeat("b", 64),
		"validation_report_id": dbid.NewV7(), "status": "running", "lease_token": leaseToken,
		"lease_until": transferTime(time.Now().Add(time.Minute)),
	})
	capacity := &DatasetWorkerCapacity{TxStarter: pool, Queries: queries, MaxActive: 1}
	tx, _, available, err := capacity.BeginClaim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if available {
		_ = tx.Rollback(ctx)
		t.Fatal("annotation/data worker claim exceeded the shared active-run limit")
	}

	fixture.Exec(t, "UPDATE annotation_release_preparation SET lease_until=now()-interval '1 second' WHERE workspace_id=$1 AND id=$2", workspaceID, preparationID)
	tx, _, available, err = capacity.BeginClaim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !available {
		t.Fatal("expired worker lease continued to consume shared capacity")
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestDatasetWorkerCapacitySerializesConcurrentClaims(t *testing.T) {
	ctx := t.Context()
	pool := sharedTestPool(t)
	queries := db.New(pool)
	fixture := testutil.New(pool, "", "")
	workspaceID, operationID := dbid.NewV7(), dbid.NewV7()
	fixture.Workspace(t, "Concurrent dataset worker capacity", "dataset-capacity-race-"+workspaceID.String(), testutil.Cols{"id": workspaceID})
	fixture.Insert(t, "data_operation_run", testutil.Cols{
		"id": operationID, "workspace_id": workspaceID, "asset_id": dbid.NewV7(),
		"source_version_id": dbid.NewV7(), "source_manifest_digest": strings.Repeat("a", 64),
		"source_files": testutil.Raw("'[]'::jsonb"), "operation": "unzip",
		"request_digest": strings.Repeat("b", 64), "idempotency_key": "capacity-race-run",
		"created_by": dbid.NewV7(), "status": "queued",
	})
	capacity := &DatasetWorkerCapacity{TxStarter: pool, Queries: queries, MaxActive: 1}
	firstTx, _, available, err := capacity.BeginClaim(ctx)
	if err != nil || !available {
		t.Fatalf("first claim availability = %v, %v", available, err)
	}
	if _, err := firstTx.Exec(ctx, `UPDATE data_operation_run
		SET status='running', lease_until=now()+interval '1 minute'
		WHERE workspace_id=$1 AND id=$2`, workspaceID, operationID); err != nil {
		_ = firstTx.Rollback(ctx)
		t.Fatal(err)
	}
	secondClaim := make(chan struct {
		available bool
		err       error
	}, 1)
	go func() {
		secondTx, _, secondAvailable, beginErr := capacity.BeginClaim(ctx)
		if secondTx != nil {
			_ = secondTx.Rollback(ctx)
		}
		secondClaim <- struct {
			available bool
			err       error
		}{available: secondAvailable, err: beginErr}
	}()
	select {
	case result := <-secondClaim:
		_ = firstTx.Rollback(ctx)
		t.Fatalf("concurrent claim bypassed the database claim lock: available=%v err=%v", result.available, result.err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := firstTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-secondClaim:
		if result.err != nil || result.available {
			t.Fatalf("second claim exceeded shared capacity: available=%v err=%v", result.available, result.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second claim did not proceed after the first claim committed")
	}
}

func TestParseDatasetWorkerConcurrency(t *testing.T) {
	for _, test := range []struct {
		value string
		want  int
		valid bool
	}{
		{value: "", want: 1, valid: true},
		{value: "2", want: 2, valid: true},
		{value: "32", want: 32, valid: true},
		{value: "0"},
		{value: "33"},
		{value: "many"},
	} {
		got, err := ParseDatasetWorkerConcurrency(test.value)
		if test.valid && (err != nil || got != test.want) {
			t.Errorf("ParseDatasetWorkerConcurrency(%q) = %d, %v, want %d", test.value, got, err, test.want)
		}
		if !test.valid && err == nil {
			t.Errorf("ParseDatasetWorkerConcurrency(%q) unexpectedly succeeded with %d", test.value, got)
		}
	}
}

func TestDataOperationCheckpointRestoresVerifiedStagedOutput(t *testing.T) {
	contents := []byte("durable extracted image")
	digest := sha256.Sum256(contents)
	declaration := dataOperationOutput{
		RelativePath: "unpacked/archive/images/cat.png", Role: "data", ContentType: "image/png",
		SizeBytes: int64(len(contents)), SHA256: hex.EncodeToString(digest[:]),
	}
	storage := &checkpointAssetBytes{objects: make(map[string][]byte), parts: make(map[string]map[int32][]byte)}
	service := &DataOperationService{Transfers: &AssetTransferService{Bytes: storage}}
	run := db.DataOperationRun{
		WorkspaceID:          pgtype.UUID{Bytes: [16]byte{1}, Valid: true},
		ID:                   pgtype.UUID{Bytes: [16]byte{2}, Valid: true},
		SourceManifestDigest: strings.Repeat("a", 64), Operation: "unzip", Options: []byte(`{}`),
		LeaseToken: pgtype.UUID{Bytes: [16]byte{3}, Valid: true}, Report: []byte(`{"output_files":1,"output_bytes":23}`),
	}
	localPath := filepath.Join(t.TempDir(), "cat.png")
	if err := os.WriteFile(localPath, contents, 0600); err != nil {
		t.Fatal(err)
	}
	key := "workspaces/test/checkpoint/output"
	if _, err := service.storeDataOperationOutput(context.Background(), key, localDataOperationOutput{declaration: declaration, localPath: localPath}); err != nil {
		t.Fatal(err)
	}
	plan, err := json.Marshal(dataOperationOutputPlan{
		StoreID:              storage.ID(),
		SourceManifestDigest: run.SourceManifestDigest, Operation: run.Operation,
		OptionsDigest: dataOperationOptionsDigest(run.Options), ProcessorVersion: dataOperationProcessorVersion,
		Complete: true, Files: []dataOperationOutput{declaration},
		Staging: []dataOperationStagedOutput{{dataOperationOutput: declaration, ObjectKey: key}},
	})
	if err != nil {
		t.Fatal(err)
	}
	run.OutputPlan = plan
	outputs, report, err := service.restoreDataOperationCheckpoint(context.Background(), run, t.TempDir())
	if err != nil || len(outputs) != 1 || report.OutputFiles != 1 {
		t.Fatalf("restore = %d outputs, %+v, %v", len(outputs), report, err)
	}
	restored, err := os.ReadFile(outputs[0].localPath)
	if err != nil || !bytes.Equal(restored, contents) {
		t.Fatalf("restored bytes = %q, %v", restored, err)
	}
	storage.objects[key] = []byte("corrupted")
	outputs, _, err = service.restoreDataOperationCheckpoint(context.Background(), run, t.TempDir())
	if err != nil || len(outputs) != 0 {
		t.Fatalf("corrupt checkpoint restored %d outputs, error %v", len(outputs), err)
	}
}

func TestAnnotationReleaseArchiveCheckpointRestoresVerifiedZip(t *testing.T) {
	contents := []byte("annotation archive bytes")
	digest := sha256.Sum256(contents)
	workspaceID, preparationID := dbid.NewV7(), dbid.NewV7()
	key := "workspaces/" + workspaceID.String() + "/annotation-release-staging/" + preparationID.String() + "/lease/archive.zip"
	storage := &checkpointAssetBytes{
		objects: map[string][]byte{key: contents}, parts: make(map[string]map[int32][]byte),
	}
	transfers := &AssetTransferService{Bytes: storage, Policy: DefaultAssetStoragePolicy()}
	service := &AnnotationTaskService{Transfers: transfers}
	preparation := db.AnnotationReleasePreparation{ID: preparationID}
	checkpoint := annotationReleaseArchiveCheckpoint{
		StoreID: storage.ID(), ObjectKey: key, SizeBytes: int64(len(contents)), SHA256: hex.EncodeToString(digest[:]),
	}
	archivePath, archive, err := service.restoreAnnotationReleaseArchiveCheckpoint(context.Background(), workspaceID, preparation, checkpoint)
	if err != nil {
		t.Fatalf("restore verified archive checkpoint: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(archivePath) })
	if archive.path != "annotation-package.zip" || archive.size != int64(len(contents)) || archive.sha256 != checkpoint.SHA256 {
		t.Fatalf("restored archive metadata = %+v", archive)
	}
	restored, err := os.ReadFile(archivePath)
	if err != nil || !bytes.Equal(restored, contents) {
		t.Fatalf("restored archive bytes = %q, %v", restored, err)
	}
	storage.objects[key] = []byte("corrupt archive")
	if _, _, err := service.restoreAnnotationReleaseArchiveCheckpoint(context.Background(), workspaceID, preparation, checkpoint); !errors.Is(err, assetstore.ErrIntegrity) {
		t.Fatalf("corrupt archive checkpoint error = %v, want integrity error", err)
	}
}

func TestDataOperationPauseKeepsCheckpointBeforeOutputVersion(t *testing.T) {
	ctx := t.Context()
	pool := sharedTestPool(t)
	queries := db.New(pool)
	fixture := testutil.New(pool, "", "")
	workspaceID, operationID, leaseToken := dbid.NewV7(), dbid.NewV7(), dbid.NewV7()
	fixture.Workspace(t, "Checkpoint test", "checkpoint-"+workspaceID.String(), testutil.Cols{"id": workspaceID})
	fixture.Insert(t, "data_operation_run", testutil.Cols{
		"id": operationID, "workspace_id": workspaceID, "asset_id": dbid.NewV7(),
		"source_version_id": dbid.NewV7(), "source_manifest_digest": strings.Repeat("a", 64),
		"source_files": testutil.Raw("'[]'::jsonb"), "operation": "unzip",
		"request_digest": strings.Repeat("b", 64), "idempotency_key": "pause-checkpoint",
		"created_by": dbid.NewV7(), "status": "running", "lease_token": leaseToken,
		"lease_until": transferTime(time.Now().Add(time.Minute)),
	})
	run, err := queries.GetDataOperation(ctx, db.GetDataOperationParams{WorkspaceID: workspaceID, ID: operationID})
	if err != nil {
		t.Fatal(err)
	}
	s := &DataOperationService{Queries: queries, TxStarter: pool}
	plan := []byte(`{"complete":true}`)
	progress := dataOperationProgress{Stage: "checkpointed", CompletedItems: 1, TotalItems: 1}
	report := dataOperationReport{OutputFiles: 1, OutputBytes: 27}
	if err := s.saveDataOperationProgress(run, progress, report, pgtype.UUID{}, plan, pgtype.Text{}); err != nil {
		t.Fatal(err)
	}
	if _, err := queries.PauseDataOperation(ctx, db.PauseDataOperationParams{
		WorkspaceID: workspaceID, ID: operationID, Revision: run.Revision,
	}); err != nil {
		t.Fatal(err)
	}
	if state, err := s.finishForRequestedControl(run); err != nil || state != "paused" {
		t.Fatalf("finish after pause: %s, %v", state, err)
	}
	paused, err := queries.GetDataOperation(ctx, db.GetDataOperationParams{WorkspaceID: workspaceID, ID: operationID})
	if err != nil {
		t.Fatal(err)
	}
	if paused.Status != "paused" || paused.OutputVersionID.Valid || !strings.Contains(string(paused.OutputPlan), "true") ||
		!strings.Contains(string(paused.Progress), "checkpointed") || !strings.Contains(string(paused.Report), "27") {
		t.Fatalf("paused operation lost its checkpoint: %+v", paused)
	}
}

func TestFinishedDataOperationSupplementsExactRunningTask(t *testing.T) {
	ctx := t.Context()
	pool := sharedTestPool(t)
	queries := db.New(pool)
	fixture := testutil.New(pool, "", "")
	userID := fixture.User(t, "Data operation notifier", "data-operation-notifier@example.test")
	workspaceID := fixture.Workspace(t, "Data operation notifier", "data-operation-notifier-"+dbid.NewV7().String())
	fixture.Member(t, workspaceID, userID, "owner")
	fixture = testutil.New(pool, workspaceID, userID)
	runtimeID := fixture.Runtime(t, "Data operation notifier runtime")
	agentID := fixture.Agent(t, "Data operation notifier agent", runtimeID)
	issueID := fixture.Issue(t, "Data operation notifier issue")
	taskID := fixture.Task(t, agentID, testutil.Cols{
		"issue_id": issueID, "runtime_id": runtimeID, "status": "running",
	})
	fixture.InsertNoID(t, "task_supplement_capability", testutil.Cols{
		"task_id": taskID, "workspace_id": workspaceID, "issue_id": issueID,
		"capability": "task-supplement-v1",
	}, "task_id = $1", taskID)

	operationID, leaseToken, snapshotID := dbid.NewV7(), dbid.NewV7(), dbid.NewV7()
	fixture.Insert(t, "data_operation_run", testutil.Cols{
		"id": operationID, "workspace_id": workspaceID, "asset_id": dbid.NewV7(),
		"source_version_id": dbid.NewV7(), "source_manifest_digest": strings.Repeat("a", 64),
		"source_files": testutil.Raw("'[]'::jsonb"), "operation": "inspect",
		"request_digest": strings.Repeat("b", 64), "idempotency_key": "notify-result",
		"created_by": userID, "status": "running", "lease_token": leaseToken,
		"lease_until":          testutil.Raw("now() + interval '1 minute'"),
		"origin_agent_task_id": taskID, "origin_capability_snapshot_id": snapshotID,
	})
	run, err := queries.GetDataOperation(ctx, db.GetDataOperationParams{WorkspaceID: util.MustParseUUID(workspaceID), ID: operationID})
	if err != nil {
		t.Fatal(err)
	}
	var notifiedRuntimeID, notifiedTaskID string
	service := &DataOperationService{
		Queries: queries, TxStarter: pool,
		NotifyTaskSupplementAvailable: func(runtimeID, taskID string) {
			notifiedRuntimeID, notifiedTaskID = runtimeID, taskID
		},
	}
	if err := service.finishDataOperation(run, "succeeded", dataOperationReport{CheckedFiles: 1}, "", false); err != nil {
		t.Fatal(err)
	}
	if notifiedRuntimeID != runtimeID || notifiedTaskID != taskID {
		t.Fatalf("notified runtime/task = %s/%s, want %s/%s", notifiedRuntimeID, notifiedTaskID, runtimeID, taskID)
	}
	supplement, err := queries.ClaimNextTaskSupplement(ctx, util.MustParseUUID(taskID))
	if err != nil {
		t.Fatalf("claim data operation result: %v", err)
	}
	if supplement.AttemptCount != 1 || !strings.Contains(supplement.Content, operationID.String()) ||
		!strings.Contains(supplement.Content, "multica_get_data_operation") || supplement.AuthorName != "Multica" {
		t.Fatalf("unexpected result supplement: %+v", supplement)
	}
	var commentAuthorType string
	if err := pool.QueryRow(ctx, `SELECT author_type FROM comment WHERE id=$1`, supplement.CommentID).Scan(&commentAuthorType); err != nil {
		t.Fatal(err)
	}
	if commentAuthorType != "system" {
		t.Fatalf("result supplement comment author_type = %q, want system", commentAuthorType)
	}
}

func TestCleanChecksCompleteImageDecode(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewNRGBA(image.Rect(0, 0, 16, 16))); err != nil {
		t.Fatal(err)
	}
	valid := encoded.Bytes()
	truncated := append([]byte(nil), valid[:len(valid)-8]...)
	if _, _, err := image.DecodeConfig(bytes.NewReader(truncated)); err != nil {
		t.Fatalf("fixture must have a readable image header: %v", err)
	}
	for _, testCase := range []struct {
		name     string
		contents []byte
		wantCode string
	}{
		{name: "valid pixels", contents: valid},
		{name: "truncated pixels", contents: truncated, wantCode: "image_decode_failed"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			localPath := filepath.Join(t.TempDir(), "image.png")
			if err := os.WriteFile(localPath, testCase.contents, 0600); err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256(testCase.contents)
			file := DataOperationFile{
				ID: "12345678-1234-1234-1234-123456789abc", RelativePath: "images/sample.png",
				SizeBytes: int64(len(testCase.contents)), SHA256: hex.EncodeToString(digest[:]), ContentType: "image/png",
			}
			report, err := inspectDataOperation(context.Background(), []DataOperationFile{file}, map[string]string{file.ID: localPath}, true, func(int, int64, dataOperationReport) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			if testCase.wantCode == "" && len(report.Issues) != 0 {
				t.Fatalf("valid image reported issues: %+v", report.Issues)
			}
			if testCase.wantCode != "" && (len(report.Issues) != 1 || report.Issues[0].Code != testCase.wantCode) {
				t.Fatalf("truncated image issues = %+v", report.Issues)
			}
		})
	}
}

func TestInspectReportsProgressForNonImageFiles(t *testing.T) {
	contents := []byte("plain text")
	localPath := filepath.Join(t.TempDir(), "sample.txt")
	if err := os.WriteFile(localPath, contents, 0600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(contents)
	file := DataOperationFile{
		ID: "12345678-1234-1234-1234-123456789abc", RelativePath: "sample.txt",
		SizeBytes: int64(len(contents)), SHA256: hex.EncodeToString(digest[:]), ContentType: "text/plain",
	}
	progressCalls := 0
	if _, err := inspectDataOperation(context.Background(), []DataOperationFile{file}, map[string]string{file.ID: localPath}, true, func(completed int, completedBytes int64, _ dataOperationReport) error {
		progressCalls++
		if completed != 1 || completedBytes != int64(len(contents)) {
			t.Fatalf("progress = %d items, %d bytes", completed, completedBytes)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if progressCalls != 1 {
		t.Fatalf("progress calls = %d, want 1", progressCalls)
	}
}

func TestNormalizeVideoFrameOptions(t *testing.T) {
	got, err := normalizeDataOperationOptions("extract_video_frames", []byte(`{"interval_seconds":2,"output_format":"PNG"}`))
	if err != nil {
		t.Fatal(err)
	}
	var options videoFrameOptions
	if err := json.Unmarshal(got, &options); err != nil {
		t.Fatal(err)
	}
	if options.IntervalSeconds != 2 || options.OutputFormat != "png" || options.MaxFrames != 900 || options.MaxWidth != 1920 {
		t.Fatalf("normalized video options = %+v", options)
	}
	for _, raw := range []string{
		`{"interval_seconds":0.01}`,
		`{"start_seconds":10,"end_seconds":10}`,
		`{"max_frames":901}`,
		`{"max_width":5000}`,
		`{"output_format":"gif"}`,
		`{"filter":"unsafe"}`,
	} {
		if _, err := normalizeDataOperationOptions("extract_video_frames", []byte(raw)); err == nil {
			t.Errorf("video options %s were accepted", raw)
		}
	}
}

func TestIsVideoAssetFileRequiresSupportedExtension(t *testing.T) {
	for _, file := range []DataOperationFile{
		{RelativePath: "recordings/sample.MP4"},
		{RelativePath: "recordings/sample.webm"},
	} {
		if !isVideoAssetFile(file) {
			t.Errorf("video file %q was rejected", file.RelativePath)
		}
	}
	if isVideoAssetFile(DataOperationFile{RelativePath: "recordings/sample.txt", ContentType: "video/mp4"}) {
		t.Fatal("unsupported extension was accepted based only on its media type")
	}
}

func TestExtractVideoFramesWritesBoundedFramesAndManifest(t *testing.T) {
	if _, err := os.Stat(ffmpegExecutable); err != nil {
		t.Skip("ffmpeg is not installed in this test environment")
	}
	inputPath := filepath.Join(t.TempDir(), "sample.mp4")
	if _, err := runVideoCommand(context.Background(), ffmpegExecutable,
		"-nostdin", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=c=blue:s=160x90:r=10",
		"-t", "2", "-c:v", "mpeg4", "-pix_fmt", "yuv420p", "-y", inputPath,
	); err != nil {
		t.Fatalf("create video fixture: %v", err)
	}
	inputBytes, err := os.ReadFile(inputPath)
	if err != nil {
		t.Fatal(err)
	}
	inputDigest := sha256.Sum256(inputBytes)
	input := DataOperationFile{
		ID: "12345678-1234-1234-1234-123456789abc", RelativePath: "videos/sample.mp4",
		SizeBytes: int64(len(inputBytes)), SHA256: hex.EncodeToString(inputDigest[:]), ContentType: "video/mp4",
	}
	options := videoFrameOptions{
		IntervalSeconds: 0.5, OutputFormat: "jpeg", MaxWidth: 64, MaxHeight: 64,
		MaxFrames: 20, MaxTotalPixels: 100_000,
	}
	var lastCompletedBytes, lastTotalBytes int64
	outputs, report, err := extractVideoFrames(
		context.Background(), []DataOperationFile{input}, map[string]string{input.ID: inputPath}, t.TempDir(), options,
		func(_ int, _ int, completedBytes, totalBytes int64, _ string, _ dataOperationReport) error {
			lastCompletedBytes = completedBytes
			lastTotalBytes = totalBytes
			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if report.VideosProcessed != 1 || report.FramesExtracted != 4 || len(outputs) != 5 || report.ProcessingVersion == "" {
		t.Fatalf("video report/output = %+v / %d files", report, len(outputs))
	}
	if lastCompletedBytes != int64(len(inputBytes)) || lastTotalBytes != int64(len(inputBytes)) {
		t.Fatalf("video progress bytes = %d/%d, want %d/%d", lastCompletedBytes, lastTotalBytes, len(inputBytes), len(inputBytes))
	}
	for _, output := range outputs {
		contents, err := os.ReadFile(output.localPath)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(contents)
		if int64(len(contents)) != output.declaration.SizeBytes || hex.EncodeToString(digest[:]) != output.declaration.SHA256 {
			t.Errorf("output digest mismatch for %s", output.declaration.RelativePath)
		}
	}
}

func TestNormalizeArchivePath(t *testing.T) {
	for _, input := range []string{"/absolute.txt", "../escape.txt", "dir/../../escape.txt", `dir\\file.txt`, "C:/drive.txt", "./file.txt", "dir/./file.txt", "a\x00b"} {
		if _, _, err := normalizeArchivePath(input); err == nil {
			t.Errorf("path %q was accepted", input)
		}
	}
	if name, directory, err := normalizeArchivePath("images/cat.png"); err != nil || name != "images/cat.png" || directory {
		t.Fatalf("file path = %q, %v, %v", name, directory, err)
	}
	if name, directory, err := normalizeArchivePath("images/"); err != nil || name != "images" || !directory {
		t.Fatalf("directory path = %q, %v, %v", name, directory, err)
	}
}

func TestExtractDataArchiveWritesBoundedFilesAndRejectsTraversal(t *testing.T) {
	t.Run("valid archive", func(t *testing.T) {
		archivePath := writeDataOperationArchive(t, map[string]string{"images/cat.png": "image-bytes"})
		outputDir := t.TempDir()
		progressCalls := 0
		outputs, report, err := extractDataArchive(context.Background(), DataOperationFile{RelativePath: "cats.zip"}, archivePath, outputDir, func(completed, totalItems int, completedBytes, totalBytes int64, checkpoint string, _ dataOperationReport) error {
			progressCalls++
			if completed != 1 || totalItems != 1 || completedBytes != int64(len("image-bytes")) || totalBytes != int64(len("image-bytes")) || checkpoint != "unpacked/cats/images/cat.png" {
				t.Fatalf("archive progress = %d/%d items, %d/%d bytes, %q", completed, totalItems, completedBytes, totalBytes, checkpoint)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if progressCalls != 1 {
			t.Fatalf("progress calls = %d, want 1", progressCalls)
		}
		if len(outputs) != 1 || report.OutputFiles != 1 || report.OutputBytes != int64(len("image-bytes")) {
			t.Fatalf("outputs/report = %+v / %+v", outputs, report)
		}
		if outputs[0].declaration.RelativePath != "unpacked/cats/images/cat.png" {
			t.Fatalf("output path = %q", outputs[0].declaration.RelativePath)
		}
		contents, err := os.ReadFile(filepath.Join(outputDir, filepath.FromSlash(outputs[0].declaration.RelativePath)))
		if err != nil || string(contents) != "image-bytes" {
			t.Fatalf("output contents = %q, %v", contents, err)
		}
		digest := sha256.Sum256([]byte("image-bytes"))
		if outputs[0].declaration.SHA256 != hex.EncodeToString(digest[:]) {
			t.Fatalf("output digest = %q", outputs[0].declaration.SHA256)
		}
	})

	t.Run("traversal entry", func(t *testing.T) {
		archivePath := writeDataOperationArchive(t, map[string]string{"../escape.txt": "unsafe"})
		_, _, err := extractDataArchive(context.Background(), DataOperationFile{RelativePath: "unsafe.zip"}, archivePath, t.TempDir(), func(int, int, int64, int64, string, dataOperationReport) error { return nil })
		if err == nil {
			t.Fatal("traversal entry was accepted")
		}
	})

	t.Run("duplicate normalized entry", func(t *testing.T) {
		archivePath := writeDataOperationArchiveEntries(t, []archiveEntryTestFile{
			{name: "images/cat.png", contents: "one"},
			{name: "images/cat.png", contents: "two"},
		})
		_, _, err := extractDataArchive(context.Background(), DataOperationFile{RelativePath: "duplicate.zip"}, archivePath, t.TempDir(), func(int, int, int64, int64, string, dataOperationReport) error { return nil })
		if err == nil {
			t.Fatal("duplicate entry was accepted")
		}
	})
}

type archiveEntryTestFile struct {
	name     string
	contents string
}

func writeDataOperationArchive(t *testing.T, entries map[string]string) string {
	t.Helper()
	list := make([]archiveEntryTestFile, 0, len(entries))
	for name, contents := range entries {
		list = append(list, archiveEntryTestFile{name: name, contents: contents})
	}
	return writeDataOperationArchiveEntries(t, list)
}

func writeDataOperationArchiveEntries(t *testing.T, entries []archiveEntryTestFile) string {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for _, entry := range entries {
		file, err := writer.Create(entry.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write([]byte(entry.contents)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(t.TempDir(), "input.zip")
	if err := os.WriteFile(archivePath, buffer.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return archivePath
}
