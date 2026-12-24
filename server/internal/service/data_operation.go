package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

var (
	ErrDataOperationInvalid  = errors.New("invalid data operation")
	ErrDataOperationConflict = errors.New("data operation changed; reload before retrying")
	ErrDataOperationDenied   = errors.New("data operation access denied")
)

const (
	maxDataOperationFiles      = 1000
	maxDataOperationInputBytes = int64(10 << 30)
	maxDataOperationZipBytes   = int64(2 << 30)
	maxDataOperationVideoBytes = int64(2 << 30)
	maxDataOperationVideos     = 100
)

type DataOperationFile struct {
	ID           string `json:"id"`
	RelativePath string `json:"relative_path"`
	SizeBytes    int64  `json:"size_bytes"`
	SHA256       string `json:"sha256"`
	ContentType  string `json:"content_type"`
}

type DataOperationInput struct {
	WorkspaceID    pgtype.UUID
	ActorID        pgtype.UUID
	AssetID        pgtype.UUID
	VersionID      pgtype.UUID
	FileIDs        []pgtype.UUID
	Operation      string
	Options        json.RawMessage
	IdempotencyKey string
	Origin         DatasetToolOrigin
}

type DatasetToolOrigin struct {
	AgentTaskID          pgtype.UUID
	CapabilitySnapshotID pgtype.UUID
}

func (origin DatasetToolOrigin) valid() bool {
	return origin.AgentTaskID.Valid == origin.CapabilitySnapshotID.Valid
}

type videoFrameOptions struct {
	IntervalSeconds float64  `json:"interval_seconds"`
	StartSeconds    float64  `json:"start_seconds"`
	EndSeconds      *float64 `json:"end_seconds,omitempty"`
	OutputFormat    string   `json:"output_format"`
	MaxWidth        int      `json:"max_width"`
	MaxHeight       int      `json:"max_height"`
	MaxFrames       int      `json:"max_frames"`
	MaxTotalPixels  int64    `json:"max_total_pixels"`
}

type DataOperationResponse struct {
	ID                   string          `json:"id"`
	WorkspaceID          string          `json:"workspace_id"`
	AssetID              string          `json:"asset_id"`
	SourceVersionID      string          `json:"source_version_id"`
	SourceManifestDigest string          `json:"source_manifest_digest"`
	Operation            string          `json:"operation"`
	Options              json.RawMessage `json:"options"`
	Status               string          `json:"status"`
	Revision             int64           `json:"revision"`
	Progress             json.RawMessage `json:"progress"`
	Report               json.RawMessage `json:"report"`
	OutputVersionID      *string         `json:"output_version_id,omitempty"`
	OutputManifestDigest *string         `json:"output_manifest_digest,omitempty"`
	Attempts             int32           `json:"attempts"`
	ErrorCode            string          `json:"error_code,omitempty"`
	Retryable            bool            `json:"retryable"`
	CreatedBy            string          `json:"created_by"`
}

type DataOperationService struct {
	Queries                       *db.Queries
	TxStarter                     TxStarter
	Transfers                     *AssetTransferService
	WorkerCapacity                *DatasetWorkerCapacity
	NotifyTaskSupplementAvailable func(runtimeID, taskID string)
}

type DataOperationPreviewInput struct {
	WorkspaceID pgtype.UUID
	ActorID     pgtype.UUID
	AssetID     pgtype.UUID
	VersionID   pgtype.UUID
	FileIDs     []pgtype.UUID
	Operation   string
	Options     json.RawMessage
}

type DataOperationPreview struct {
	AssetID              string              `json:"asset_id"`
	AssetVersionID       string              `json:"asset_version_id"`
	SourceManifestDigest string              `json:"source_manifest_digest"`
	Operation            string              `json:"operation"`
	Options              json.RawMessage     `json:"options"`
	SelectedFiles        []DataOperationFile `json:"selected_files"`
	InputBytes           int64               `json:"input_bytes"`
	EstimatedOutputFiles *int                `json:"estimated_output_files,omitempty"`
	MaximumOutputBytes   int64               `json:"maximum_output_bytes"`
	EstimatedOutputExact bool                `json:"estimated_output_exact"`
	Warnings             []string            `json:"warnings"`
}

type dataOperationDigestInput struct {
	AssetID   string          `json:"asset_id"`
	VersionID string          `json:"version_id"`
	FileIDs   []string        `json:"file_ids"`
	Operation string          `json:"operation"`
	Options   json.RawMessage `json:"options"`
}

func dataOperationDTO(row db.DataOperationRun) DataOperationResponse {
	response := DataOperationResponse{
		ID: row.ID.String(), WorkspaceID: row.WorkspaceID.String(), AssetID: row.AssetID.String(),
		SourceVersionID: row.SourceVersionID.String(), SourceManifestDigest: row.SourceManifestDigest,
		Operation: row.Operation, Options: json.RawMessage(row.Options), Status: row.Status,
		Revision: row.Revision, Progress: json.RawMessage(row.Progress), Report: json.RawMessage(row.Report),
		Attempts: row.Attempts, ErrorCode: row.ErrorCode, Retryable: row.Retryable,
		CreatedBy: row.CreatedBy.String(),
	}
	if row.OutputVersionID.Valid {
		id := row.OutputVersionID.String()
		response.OutputVersionID = &id
	}
	if row.OutputManifestDigest.Valid {
		digest := row.OutputManifestDigest.String
		response.OutputManifestDigest = &digest
	}
	return response
}

func normalizeDataOperationOptions(operation string, raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	if len(raw) > 16<<10 {
		return nil, ErrDataOperationInvalid
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, ErrDataOperationInvalid
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	switch operation {
	case "inspect", "clean", "unzip":
		var options struct{}
		if err := decoder.Decode(&options); err != nil {
			return nil, ErrDataOperationInvalid
		}
		var trailing any
		if !errors.Is(decoder.Decode(&trailing), io.EOF) {
			return nil, ErrDataOperationInvalid
		}
		return json.RawMessage(`{}`), nil
	case "extract_video_frames":
		var input struct {
			IntervalSeconds *float64 `json:"interval_seconds"`
			StartSeconds    *float64 `json:"start_seconds"`
			EndSeconds      *float64 `json:"end_seconds"`
			OutputFormat    string   `json:"output_format"`
			MaxWidth        *int     `json:"max_width"`
			MaxHeight       *int     `json:"max_height"`
			MaxFrames       *int     `json:"max_frames"`
			MaxTotalPixels  *int64   `json:"max_total_pixels"`
		}
		if err := decoder.Decode(&input); err != nil {
			return nil, ErrDataOperationInvalid
		}
		var trailing any
		if !errors.Is(decoder.Decode(&trailing), io.EOF) {
			return nil, ErrDataOperationInvalid
		}
		options := videoFrameOptions{
			IntervalSeconds: 1,
			OutputFormat:    "jpeg",
			MaxWidth:        1920,
			MaxHeight:       1080,
			MaxFrames:       900,
			MaxTotalPixels:  2_000_000_000,
		}
		if input.IntervalSeconds != nil {
			options.IntervalSeconds = *input.IntervalSeconds
		}
		if input.StartSeconds != nil {
			options.StartSeconds = *input.StartSeconds
		}
		options.EndSeconds = input.EndSeconds
		if input.OutputFormat != "" {
			options.OutputFormat = strings.ToLower(strings.TrimSpace(input.OutputFormat))
		}
		if input.MaxWidth != nil {
			options.MaxWidth = *input.MaxWidth
		}
		if input.MaxHeight != nil {
			options.MaxHeight = *input.MaxHeight
		}
		if input.MaxFrames != nil {
			options.MaxFrames = *input.MaxFrames
		}
		if input.MaxTotalPixels != nil {
			options.MaxTotalPixels = *input.MaxTotalPixels
		}
		if math.IsNaN(options.IntervalSeconds) || math.IsInf(options.IntervalSeconds, 0) || options.IntervalSeconds < 0.1 || options.IntervalSeconds > 3600 ||
			math.IsNaN(options.StartSeconds) || math.IsInf(options.StartSeconds, 0) || options.StartSeconds < 0 || options.StartSeconds > 14400 ||
			options.OutputFormat != "jpeg" && options.OutputFormat != "png" ||
			options.MaxWidth < 64 || options.MaxWidth > 4096 || options.MaxHeight < 64 || options.MaxHeight > 4096 ||
			options.MaxFrames < 1 || options.MaxFrames > 900 || options.MaxTotalPixels < 1 || options.MaxTotalPixels > 2_000_000_000 {
			return nil, ErrDataOperationInvalid
		}
		if options.EndSeconds != nil && (math.IsNaN(*options.EndSeconds) || math.IsInf(*options.EndSeconds, 0) ||
			*options.EndSeconds <= options.StartSeconds || *options.EndSeconds > 14400) {
			return nil, ErrDataOperationInvalid
		}
		return json.Marshal(options)
	default:
		return nil, ErrDataOperationInvalid
	}
}

func dataOperationRequestDigest(input DataOperationInput, fileIDs []string, options json.RawMessage) (string, error) {
	sort.Strings(fileIDs)
	raw, err := json.Marshal(dataOperationDigestInput{
		AssetID: util.UUIDToString(input.AssetID), VersionID: util.UUIDToString(input.VersionID),
		FileIDs: fileIDs, Operation: input.Operation, Options: options,
	})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func requireReadyDataOperationOutput(ctx context.Context, queries *db.Queries, version db.AssetVersion) error {
	incomplete, err := queries.HasIncompleteDataOperationOutput(ctx, db.HasIncompleteDataOperationOutputParams{
		WorkspaceID: version.WorkspaceID, AssetID: version.AssetID, OutputVersionID: version.ID,
	})
	if err != nil {
		return err
	}
	if incomplete {
		return ErrAssetConflict
	}
	return nil
}

func (s *DataOperationService) Create(ctx context.Context, input DataOperationInput) (DataOperationResponse, error) {
	if s.Transfers == nil || !input.WorkspaceID.Valid || !input.ActorID.Valid || !input.AssetID.Valid || !input.VersionID.Valid ||
		len(input.IdempotencyKey) == 0 || len(input.IdempotencyKey) > 200 || !input.Origin.valid() {
		return DataOperationResponse{}, ErrDataOperationInvalid
	}
	options, err := normalizeDataOperationOptions(input.Operation, input.Options)
	if err != nil {
		return DataOperationResponse{}, err
	}
	seen := make(map[string]struct{}, len(input.FileIDs))
	requestedIDs := make([]string, 0, len(input.FileIDs))
	for _, id := range input.FileIDs {
		if !id.Valid {
			return DataOperationResponse{}, ErrDataOperationInvalid
		}
		key := util.UUIDToString(id)
		if _, exists := seen[key]; exists {
			return DataOperationResponse{}, ErrDataOperationInvalid
		}
		seen[key] = struct{}{}
		requestedIDs = append(requestedIDs, key)
	}
	if len(requestedIDs) > maxDataOperationFiles {
		return DataOperationResponse{}, ErrDataOperationInvalid
	}
	existing, err := s.Queries.GetDataOperationByIdempotencyKey(ctx, db.GetDataOperationByIdempotencyKeyParams{
		WorkspaceID: input.WorkspaceID, CreatedBy: input.ActorID, IdempotencyKey: input.IdempotencyKey,
	})
	if err == nil {
		return dataOperationIdempotencyResult(existing, input, requestedIDs, options)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return DataOperationResponse{}, err
	}
	requestDigest, err := dataOperationRequestDigest(input, append([]string(nil), requestedIDs...), options)
	if err != nil {
		return DataOperationResponse{}, err
	}
	requestFileIDs := append([]string(nil), requestedIDs...)

	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return DataOperationResponse{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.Queries.WithTx(tx)
	if _, err := queries.LockAssetTransferWorkspace(ctx, input.WorkspaceID); err != nil {
		return DataOperationResponse{}, err
	}
	if _, err := queries.LockAssetTransferMember(ctx, db.LockAssetTransferMemberParams{WorkspaceID: input.WorkspaceID, UserID: input.ActorID}); err != nil {
		return DataOperationResponse{}, ErrDataOperationDenied
	}
	version, selected, err := s.resolveDataOperationSource(ctx, queries, input, requestedIDs)
	if err != nil {
		return DataOperationResponse{}, err
	}
	if input.Operation == "unzip" && len(selected) != 1 {
		return DataOperationResponse{}, ErrDataOperationInvalid
	}
	if input.Operation == "unzip" && !isZipAssetFile(selected[0]) {
		return DataOperationResponse{}, ErrDataOperationInvalid
	}
	if input.Operation == "unzip" && selected[0].SizeBytes > maxDataOperationZipBytes {
		return DataOperationResponse{}, ErrAssetQuota
	}
	if input.Operation == "extract_video_frames" {
		if len(selected) == 0 || len(selected) > maxDataOperationVideos {
			return DataOperationResponse{}, ErrDataOperationInvalid
		}
		for _, file := range selected {
			if !isVideoAssetFile(file) {
				return DataOperationResponse{}, ErrDataOperationInvalid
			}
			if file.SizeBytes > maxDataOperationVideoBytes {
				return DataOperationResponse{}, ErrAssetQuota
			}
		}
	}
	sourceFiles, err := json.Marshal(selected)
	if err != nil {
		return DataOperationResponse{}, err
	}
	row, err := queries.CreateDataOperation(ctx, db.CreateDataOperationParams{
		ID: dbid.NewV7(), WorkspaceID: input.WorkspaceID, AssetID: input.AssetID,
		SourceVersionID: input.VersionID, SourceManifestDigest: version.ManifestDigest.String,
		SourceFiles: sourceFiles, Operation: input.Operation, Options: options,
		RequestDigest: requestDigest, IdempotencyKey: input.IdempotencyKey, CreatedBy: input.ActorID,
		OriginAgentTaskID: input.Origin.AgentTaskID, OriginCapabilitySnapshotID: input.Origin.CapabilitySnapshotID,
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			_ = tx.Rollback(ctx)
			row, err = s.Queries.GetDataOperationByIdempotencyKey(ctx, db.GetDataOperationByIdempotencyKeyParams{
				WorkspaceID: input.WorkspaceID, CreatedBy: input.ActorID, IdempotencyKey: input.IdempotencyKey,
			})
			if err != nil {
				return DataOperationResponse{}, err
			}
			return dataOperationIdempotencyResult(row, input, requestFileIDs, options)
		}
		return DataOperationResponse{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return DataOperationResponse{}, err
	}
	return dataOperationDTO(row), nil
}

func (s *DataOperationService) resolveDataOperationSource(ctx context.Context, queries *db.Queries, input DataOperationInput, requestedIDs []string) (db.AssetVersion, []DataOperationFile, error) {
	asset, err := queries.LockAsset(ctx, db.LockAssetParams{WorkspaceID: input.WorkspaceID, ID: input.AssetID})
	if err != nil {
		return db.AssetVersion{}, nil, err
	}
	if asset.Kind != "dataset" || asset.ArchivedAt.Valid {
		return db.AssetVersion{}, nil, ErrDataOperationConflict
	}
	version, err := queries.GetAssetVersion(ctx, db.GetAssetVersionParams{WorkspaceID: input.WorkspaceID, AssetID: input.AssetID, ID: input.VersionID})
	if err != nil {
		return db.AssetVersion{}, nil, err
	}
	if version.VerificationStatus != "verified" || !version.ManifestDigest.Valid || len(version.ManifestDigest.String) != 64 {
		return db.AssetVersion{}, nil, ErrDataOperationConflict
	}
	if err := requireReadyDataOperationOutput(ctx, queries, version); err != nil {
		return db.AssetVersion{}, nil, err
	}
	files, err := queries.ListAssetFiles(ctx, db.ListAssetFilesParams{WorkspaceID: input.WorkspaceID, AssetID: input.AssetID, VersionID: input.VersionID, PageLimit: 1001})
	if err != nil {
		return db.AssetVersion{}, nil, err
	}
	if len(files) > maxDataOperationFiles {
		return db.AssetVersion{}, nil, ErrAssetQuota
	}
	receipts, err := queries.ListActiveAssetObjectReceipts(ctx, db.ListActiveAssetObjectReceiptsParams{WorkspaceID: input.WorkspaceID, AssetID: input.AssetID, VersionID: input.VersionID})
	if err != nil {
		return db.AssetVersion{}, nil, err
	}
	digest, verified, err := assetManifest(asset.Kind, version.Metadata, files, receipts)
	if err != nil {
		return db.AssetVersion{}, nil, err
	}
	if !verified || digest != version.ManifestDigest.String {
		return db.AssetVersion{}, nil, ErrDataOperationConflict
	}
	for _, receipt := range receipts {
		if receipt.StoreID != s.Transfers.Bytes.ID() {
			return db.AssetVersion{}, nil, ErrAssetStorageDisabled
		}
	}
	fileByID := make(map[string]db.AssetFile, len(files))
	for _, file := range files {
		fileByID[file.ID.String()] = file
	}
	if len(requestedIDs) == 0 {
		for _, file := range files {
			requestedIDs = append(requestedIDs, file.ID.String())
		}
	}
	selected := make([]DataOperationFile, 0, len(requestedIDs))
	var totalBytes int64
	for _, id := range requestedIDs {
		file, exists := fileByID[id]
		if !exists || file.VerificationStatus != "verified" || !file.SizeBytes.Valid || !file.Sha256.Valid || file.SizeBytes.Int64 <= 0 {
			return db.AssetVersion{}, nil, ErrDataOperationInvalid
		}
		if file.SizeBytes.Int64 > maxDataOperationInputBytes-totalBytes {
			return db.AssetVersion{}, nil, ErrAssetQuota
		}
		totalBytes += file.SizeBytes.Int64
		selected = append(selected, DataOperationFile{ID: id, RelativePath: file.RelativePath,
			SizeBytes: file.SizeBytes.Int64, SHA256: file.Sha256.String, ContentType: file.ContentType})
	}
	sort.Slice(selected, func(i, j int) bool { return selected[i].RelativePath < selected[j].RelativePath })
	return version, selected, nil
}

func (s *DataOperationService) Preview(ctx context.Context, input DataOperationPreviewInput) (DataOperationPreview, error) {
	if s.Transfers == nil || !input.WorkspaceID.Valid || !input.ActorID.Valid || !input.AssetID.Valid || !input.VersionID.Valid {
		return DataOperationPreview{}, ErrDataOperationInvalid
	}
	options, err := normalizeDataOperationOptions(input.Operation, input.Options)
	if err != nil {
		return DataOperationPreview{}, err
	}
	requestedIDs := make([]string, 0, len(input.FileIDs))
	seen := make(map[string]struct{}, len(input.FileIDs))
	for _, fileID := range input.FileIDs {
		if !fileID.Valid {
			return DataOperationPreview{}, ErrDataOperationInvalid
		}
		id := util.UUIDToString(fileID)
		if _, exists := seen[id]; exists {
			return DataOperationPreview{}, ErrDataOperationInvalid
		}
		seen[id] = struct{}{}
		requestedIDs = append(requestedIDs, id)
	}
	if len(requestedIDs) > maxDataOperationFiles {
		return DataOperationPreview{}, ErrDataOperationInvalid
	}

	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return DataOperationPreview{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.Queries.WithTx(tx)
	if _, err := queries.LockAssetTransferWorkspace(ctx, input.WorkspaceID); err != nil {
		return DataOperationPreview{}, err
	}
	if _, err := queries.LockAssetTransferMember(ctx, db.LockAssetTransferMemberParams{WorkspaceID: input.WorkspaceID, UserID: input.ActorID}); err != nil {
		return DataOperationPreview{}, ErrDataOperationDenied
	}
	asset, err := queries.LockAsset(ctx, db.LockAssetParams{WorkspaceID: input.WorkspaceID, ID: input.AssetID})
	if err != nil {
		return DataOperationPreview{}, err
	}
	if asset.Kind != "dataset" || asset.ArchivedAt.Valid {
		return DataOperationPreview{}, ErrDataOperationConflict
	}
	version, err := queries.GetAssetVersion(ctx, db.GetAssetVersionParams{WorkspaceID: input.WorkspaceID, AssetID: input.AssetID, ID: input.VersionID})
	if err != nil {
		return DataOperationPreview{}, err
	}
	if version.VerificationStatus != "verified" || !version.ManifestDigest.Valid || len(version.ManifestDigest.String) != 64 {
		return DataOperationPreview{}, ErrDataOperationConflict
	}
	if err := requireReadyDataOperationOutput(ctx, queries, version); err != nil {
		return DataOperationPreview{}, err
	}
	files, err := queries.ListAssetFiles(ctx, db.ListAssetFilesParams{WorkspaceID: input.WorkspaceID, AssetID: input.AssetID, VersionID: input.VersionID, PageLimit: 1001})
	if err != nil {
		return DataOperationPreview{}, err
	}
	if len(files) > maxDataOperationFiles {
		return DataOperationPreview{}, ErrAssetQuota
	}
	receipts, err := queries.ListActiveAssetObjectReceipts(ctx, db.ListActiveAssetObjectReceiptsParams{WorkspaceID: input.WorkspaceID, AssetID: input.AssetID, VersionID: input.VersionID})
	if err != nil {
		return DataOperationPreview{}, err
	}
	digest, complete, err := assetManifest(asset.Kind, version.Metadata, files, receipts)
	if err != nil {
		return DataOperationPreview{}, err
	}
	if !complete || digest != version.ManifestDigest.String {
		return DataOperationPreview{}, ErrDataOperationConflict
	}
	for _, receipt := range receipts {
		if receipt.StoreID != s.Transfers.Bytes.ID() {
			return DataOperationPreview{}, ErrAssetStorageDisabled
		}
	}

	fileByID := make(map[string]db.AssetFile, len(files))
	for _, file := range files {
		fileByID[file.ID.String()] = file
	}
	if len(requestedIDs) == 0 {
		for _, file := range files {
			requestedIDs = append(requestedIDs, file.ID.String())
		}
	}
	if input.Operation == "unzip" && len(requestedIDs) != 1 {
		return DataOperationPreview{}, ErrDataOperationInvalid
	}
	selected := make([]DataOperationFile, 0, len(requestedIDs))
	var inputBytes int64
	for _, id := range requestedIDs {
		file, exists := fileByID[id]
		if !exists || file.VerificationStatus != "verified" || !file.SizeBytes.Valid || !file.Sha256.Valid || file.SizeBytes.Int64 <= 0 {
			return DataOperationPreview{}, ErrDataOperationInvalid
		}
		inputBytes += file.SizeBytes.Int64
		if inputBytes > maxDataOperationInputBytes {
			return DataOperationPreview{}, ErrAssetQuota
		}
		selected = append(selected, DataOperationFile{ID: id, RelativePath: file.RelativePath,
			SizeBytes: file.SizeBytes.Int64, SHA256: file.Sha256.String, ContentType: file.ContentType})
	}
	if input.Operation == "unzip" && (!isZipAssetFile(selected[0]) || selected[0].SizeBytes > maxDataOperationZipBytes) {
		return DataOperationPreview{}, ErrDataOperationInvalid
	}
	if input.Operation == "extract_video_frames" {
		if len(selected) == 0 || len(selected) > maxDataOperationVideos {
			return DataOperationPreview{}, ErrDataOperationInvalid
		}
		for _, file := range selected {
			if !isVideoAssetFile(file) {
				return DataOperationPreview{}, ErrDataOperationInvalid
			}
			if file.SizeBytes > maxDataOperationVideoBytes {
				return DataOperationPreview{}, ErrAssetQuota
			}
		}
	}
	sort.Slice(selected, func(i, j int) bool { return selected[i].RelativePath < selected[j].RelativePath })
	if err := tx.Commit(ctx); err != nil {
		return DataOperationPreview{}, err
	}

	preview := DataOperationPreview{
		AssetID: input.AssetID.String(), AssetVersionID: input.VersionID.String(),
		SourceManifestDigest: version.ManifestDigest.String, Operation: input.Operation,
		Options: options, SelectedFiles: selected, InputBytes: inputBytes,
		EstimatedOutputExact: true, Warnings: []string{},
	}
	switch input.Operation {
	case "inspect", "clean":
		zero := 0
		preview.EstimatedOutputFiles = &zero
	case "unzip":
		preview.MaximumOutputBytes = maxExtractedTotalBytes
		preview.EstimatedOutputExact = false
		preview.Warnings = append(preview.Warnings, "Archive contents are inspected by the worker. The output file count and size are bounded by the reported limits.")
	case "extract_video_frames":
		var videoOptions videoFrameOptions
		if err := json.Unmarshal(options, &videoOptions); err != nil {
			return DataOperationPreview{}, ErrDataOperationInvalid
		}
		frames := videoOptions.MaxFrames
		videoFrameEstimate := 0
		for range selected {
			remaining := videoOptions.MaxFrames - videoFrameEstimate
			perVideo := int(math.Ceil(float64(maxVideoDurationSeconds)/videoOptions.IntervalSeconds)) + 1
			videoFrameEstimate += min(remaining, perVideo)
		}
		if videoFrameEstimate < frames {
			frames = videoFrameEstimate
		}
		preview.EstimatedOutputFiles = &frames
		preview.MaximumOutputBytes = maxExtractedTotalBytes
		preview.EstimatedOutputExact = false
		preview.Warnings = append(preview.Warnings, "Frame count is an upper bound based on the four-hour media limit. The worker probes each video and may produce fewer frames.")
	}
	return preview, nil
}

func dataOperationIdempotencyResult(row db.DataOperationRun, input DataOperationInput, fileIDs []string, options json.RawMessage) (DataOperationResponse, error) {
	digest, err := dataOperationRequestDigest(input, append([]string(nil), fileIDs...), options)
	if err != nil {
		return DataOperationResponse{}, err
	}
	if row.RequestDigest != digest {
		return DataOperationResponse{}, ErrDataOperationConflict
	}
	return dataOperationDTO(row), nil
}

func (s *DataOperationService) Get(ctx context.Context, workspaceID, operationID, actorID pgtype.UUID, role string) (DataOperationResponse, error) {
	row, err := s.Queries.GetDataOperation(ctx, db.GetDataOperationParams{WorkspaceID: workspaceID, ID: operationID})
	if err != nil {
		return DataOperationResponse{}, err
	}
	if row.CreatedBy != actorID && role != "owner" && role != "admin" {
		return DataOperationResponse{}, ErrDataOperationDenied
	}
	return dataOperationDTO(row), nil
}

func (s *DataOperationService) ListForAssetVersion(ctx context.Context, workspaceID, assetID, versionID, actorID pgtype.UUID, role string) ([]DataOperationResponse, error) {
	rows, err := s.Queries.ListDataOperationsForAssetVersion(ctx, db.ListDataOperationsForAssetVersionParams{
		WorkspaceID: workspaceID, AssetID: assetID, SourceVersionID: versionID,
	})
	if err != nil {
		return nil, err
	}
	operations := make([]DataOperationResponse, 0, len(rows))
	for _, row := range rows {
		if row.CreatedBy != actorID && role != "owner" && role != "admin" {
			continue
		}
		operations = append(operations, dataOperationDTO(row))
	}
	return operations, nil
}

func (s *DataOperationService) control(ctx context.Context, workspaceID, operationID, actorID pgtype.UUID, role, action string, expectedRevision int64) (DataOperationResponse, error) {
	if expectedRevision < 1 {
		return DataOperationResponse{}, ErrDataOperationInvalid
	}
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return DataOperationResponse{}, err
	}
	defer tx.Rollback(ctx)
	queries := s.Queries.WithTx(tx)
	if _, err := queries.LockAssetTransferWorkspace(ctx, workspaceID); err != nil {
		return DataOperationResponse{}, err
	}
	if _, err := queries.LockAssetTransferMember(ctx, db.LockAssetTransferMemberParams{WorkspaceID: workspaceID, UserID: actorID}); err != nil {
		return DataOperationResponse{}, ErrDataOperationDenied
	}
	row, err := queries.LockDataOperation(ctx, db.LockDataOperationParams{WorkspaceID: workspaceID, ID: operationID})
	if err != nil {
		return DataOperationResponse{}, err
	}
	if row.CreatedBy != actorID && role != "owner" && role != "admin" {
		return DataOperationResponse{}, ErrDataOperationDenied
	}
	switch action {
	case "pause":
		row, err = queries.PauseDataOperation(ctx, db.PauseDataOperationParams{WorkspaceID: workspaceID, ID: operationID, Revision: expectedRevision})
	case "resume":
		row, err = queries.ResumeDataOperation(ctx, db.ResumeDataOperationParams{WorkspaceID: workspaceID, ID: operationID, Revision: expectedRevision})
	case "cancel":
		row, err = queries.CancelDataOperation(ctx, db.CancelDataOperationParams{WorkspaceID: workspaceID, ID: operationID, Revision: expectedRevision})
	default:
		return DataOperationResponse{}, ErrDataOperationInvalid
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return DataOperationResponse{}, ErrDataOperationConflict
	}
	if err != nil {
		return DataOperationResponse{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return DataOperationResponse{}, err
	}
	return dataOperationDTO(row), nil
}

func (s *DataOperationService) Pause(ctx context.Context, workspaceID, operationID, actorID pgtype.UUID, role string, expectedRevision int64) (DataOperationResponse, error) {
	return s.control(ctx, workspaceID, operationID, actorID, role, "pause", expectedRevision)
}

func (s *DataOperationService) Resume(ctx context.Context, workspaceID, operationID, actorID pgtype.UUID, role string, expectedRevision int64) (DataOperationResponse, error) {
	return s.control(ctx, workspaceID, operationID, actorID, role, "resume", expectedRevision)
}

func (s *DataOperationService) Cancel(ctx context.Context, workspaceID, operationID, actorID pgtype.UUID, role string, expectedRevision int64) (DataOperationResponse, error) {
	return s.control(ctx, workspaceID, operationID, actorID, role, "cancel", expectedRevision)
}

func isZipAssetFile(file DataOperationFile) bool {
	return strings.EqualFold(strings.TrimSpace(file.ContentType), "application/zip") || strings.EqualFold(pathExt(file.RelativePath), ".zip")
}

func isVideoAssetFile(file DataOperationFile) bool {
	switch strings.ToLower(pathExt(file.RelativePath)) {
	case ".avi", ".m4v", ".mkv", ".mov", ".mp4", ".mpeg", ".mpg", ".ts", ".webm":
		return true
	default:
		return false
	}
}

func pathExt(name string) string {
	index := strings.LastIndexByte(name, '.')
	if index < 0 || strings.Contains(name[index:], "/") {
		return ""
	}
	return name[index:]
}
