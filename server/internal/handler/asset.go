package handler

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func (h *Handler) assets() *service.AssetService {
	return &service.AssetService{Queries: h.Queries, TxStarter: h.TxStarter}
}
func (h *Handler) assetAccess(w http.ResponseWriter, r *http.Request, write, admin bool) (pgtype.UUID, pgtype.UUID, bool) {
	ws, member, ok := h.assetMemberAccess(w, r, write, admin)
	return ws, member.UserID, ok
}

func (h *Handler) assetMemberAccess(w http.ResponseWriter, r *http.Request, write, admin bool) (pgtype.UUID, db.Member, bool) {
	ws, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "workspace_id")
	if !ok {
		return ws, db.Member{}, false
	}
	workspace := uuidToString(ws)
	userID := requestUserID(r)
	if write {
		actor, _ := h.resolveActor(r, userID, workspace)
		if isMachineCredentialActor(r) || actor == "agent" {
			writeError(w, 403, "asset writes require a human member")
			return ws, db.Member{}, false
		}
	}
	var member db.Member
	var err error
	if r.Header.Get("X-Actor-Source") == "task_token" {
		task, ok := h.datasetRequestTask(w, r, ws)
		if !ok {
			return ws, db.Member{}, false
		}
		member, err = h.datasetTaskMember(r.Context(), ws, task)
		if err != nil {
			writeError(w, http.StatusForbidden, "run originator is not an authorized workspace member")
			return ws, db.Member{}, false
		}
	} else {
		member, err = h.getWorkspaceMember(r.Context(), userID, workspace)
		if err != nil {
			writeError(w, 404, "workspace not found")
			return ws, db.Member{}, false
		}
	}
	if admin && !roleAllowed(member.Role, "owner", "admin") {
		writeError(w, 403, "only workspace administrators can publish or archive assets")
		return ws, db.Member{}, false
	}
	w.Header().Set("Cache-Control", "no-store")
	return ws, member, true
}
func assetAPIError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, service.ErrAssetInvalid):
		writeError(w, 400, "invalid asset input or cursor")
	case errors.Is(err, service.ErrAssetConflict):
		writeError(w, 409, "asset changed or version label already exists; refresh before retrying")
	case errors.Is(err, pgx.ErrNoRows):
		writeError(w, 404, "asset or version not found")
	default:
		writeError(w, 500, "asset operation failed")
	}
}
func assetPageLimit(w http.ResponseWriter, r *http.Request) (int32, bool) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return 20, true
	}
	n, e := strconv.Atoi(raw)
	if e != nil || n < 1 || n > 100 {
		writeError(w, 400, "limit must be between 1 and 100")
		return 0, false
	}
	return int32(n), true
}
func (h *Handler) assetTarget(w http.ResponseWriter, r *http.Request, ws pgtype.UUID) (db.Asset, bool) {
	id, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "assetId"), "asset_id")
	if !ok {
		return db.Asset{}, false
	}
	a, e := h.Queries.GetAsset(r.Context(), db.GetAssetParams{WorkspaceID: ws, ID: id})
	if e != nil {
		assetAPIError(w, e)
		return a, false
	}
	return a, true
}
func (h *Handler) ListAssets(w http.ResponseWriter, r *http.Request) {
	ws, _, ok := h.assetAccess(w, r, false, false)
	if !ok {
		return
	}
	n, ok := assetPageLimit(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	allowed := map[string]bool{"search": true, "kind": true, "publication": true, "format": true, "framework": true, "task_type": true, "verification": true, "review": true, "project_id": true, "tag": true, "sort": true, "cursor": true, "limit": true}
	for key, values := range q {
		if !allowed[key] || len(values) != 1 {
			writeError(w, 400, "unsupported or repeated asset filter")
			return
		}
	}
	out, e := h.assets().List(r.Context(), ws, service.AssetFilters{Search: q.Get("search"), Kind: q.Get("kind"), Publication: q.Get("publication"), Format: q.Get("format"), Framework: q.Get("framework"), TaskType: q.Get("task_type"), Verification: q.Get("verification"), Review: q.Get("review"), ProjectID: q.Get("project_id"), Tag: q.Get("tag"), Sort: q.Get("sort")}, q.Get("cursor"), n)
	if e != nil {
		assetAPIError(w, e)
		return
	}
	writeJSON(w, 200, out)
}
func (h *Handler) CreateAsset(w http.ResponseWriter, r *http.Request) {
	ws, actor, ok := h.assetAccess(w, r, true, false)
	if !ok {
		return
	}
	var in service.AssetCreateInput
	r.Body = http.MaxBytesReader(w, r.Body, 768<<10)
	if e := service.DecodeAssetInput(r.Body, &in); e != nil {
		assetAPIError(w, e)
		return
	}
	if _, ok = parseUUIDOrBadRequest(w, in.OwnerID, "owner_id"); !ok {
		return
	}
	if in.ProjectID != "" {
		if _, ok = parseUUIDOrBadRequest(w, in.ProjectID, "project_id"); !ok {
			return
		}
	}
	a, v, e := h.assets().Register(r.Context(), ws, actor, in)
	if e != nil {
		assetAPIError(w, e)
		return
	}
	h.publish(protocol.EventAssetChanged, uuidToString(ws), "member", uuidToString(actor), map[string]any{"asset_id": uuidToString(a.ID)})
	writeJSON(w, 201, service.AssetRecord{Asset: a, Version: service.AssetVersionDTO(v)})
}
func (h *Handler) GetAsset(w http.ResponseWriter, r *http.Request) {
	ws, _, ok := h.assetAccess(w, r, false, false)
	if !ok {
		return
	}
	a, ok := h.assetTarget(w, r, ws)
	if !ok {
		return
	}
	var version pgtype.UUID
	if raw := chi.URLParam(r, "versionId"); raw != "" {
		version, ok = parseUUIDOrBadRequest(w, raw, "version_id")
		if !ok {
			return
		}
	}
	out, e := h.assets().Detail(r.Context(), ws, a.ID, version)
	if e != nil {
		assetAPIError(w, e)
		return
	}
	writeJSON(w, 200, out)
}

func (h *Handler) GetAssetWorkflowLinks(w http.ResponseWriter, r *http.Request) {
	workspaceID, member, ok := h.assetMemberAccess(w, r, false, false)
	if !ok {
		return
	}
	asset, ok := h.assetTarget(w, r, workspaceID)
	if !ok {
		return
	}
	versionID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "versionId"), "version_id")
	if !ok {
		return
	}
	version, err := h.Queries.GetAssetVersion(r.Context(), db.GetAssetVersionParams{
		WorkspaceID: workspaceID, AssetID: asset.ID, ID: versionID,
	})
	if err != nil {
		assetAPIError(w, err)
		return
	}
	response := struct {
		ReleaseCandidate *service.AnnotationReleaseCandidate `json:"release_candidate"`
		DataOperations   []service.DataOperationResponse     `json:"data_operations"`
	}{DataOperations: []service.DataOperationResponse{}}
	if asset.Kind == "dataset" {
		candidate, candidateErr := h.annotationTasks().ReleaseCandidateForVersion(r.Context(), workspaceID, asset.ID, version.ID)
		if candidateErr == nil {
			response.ReleaseCandidate = &candidate
		} else if !errors.Is(candidateErr, pgx.ErrNoRows) {
			assetAPIError(w, candidateErr)
			return
		}
		if h.dataOperations() != nil {
			operations, operationsErr := h.dataOperations().ListForAssetVersion(r.Context(), workspaceID, asset.ID, version.ID, member.UserID, member.Role)
			if operationsErr != nil {
				dataOperationAPIError(w, operationsErr)
				return
			}
			response.DataOperations = operations
		}
	}
	writeJSON(w, http.StatusOK, response)
}

func (h *Handler) ListAssetVersions(w http.ResponseWriter, r *http.Request) {
	ws, _, ok := h.assetAccess(w, r, false, false)
	if !ok {
		return
	}
	a, ok := h.assetTarget(w, r, ws)
	if !ok {
		return
	}
	n, ok := assetPageLimit(w, r)
	if !ok {
		return
	}
	out, e := h.assets().Versions(r.Context(), ws, a.ID, r.URL.Query().Get("cursor"), n)
	if e != nil {
		assetAPIError(w, e)
		return
	}
	writeJSON(w, 200, out)
}
func (h *Handler) SaveAssetVersion(w http.ResponseWriter, r *http.Request) {
	h.saveAssetVersion(w, r, false)
}
func (h *Handler) PublishAssetVersion(w http.ResponseWriter, r *http.Request) {
	h.saveAssetVersion(w, r, true)
}
func (h *Handler) saveAssetVersion(w http.ResponseWriter, r *http.Request, publish bool) {
	ws, actor, ok := h.assetAccess(w, r, true, publish)
	if !ok {
		return
	}
	a, ok := h.assetTarget(w, r, ws)
	if !ok {
		return
	}
	var version pgtype.UUID
	if raw := chi.URLParam(r, "versionId"); raw != "" {
		version, ok = parseUUIDOrBadRequest(w, raw, "version_id")
		if !ok {
			return
		}
	}
	var in service.AssetVersionInput
	r.Body = http.MaxBytesReader(w, r.Body, 768<<10)
	if publish {
		var revision struct {
			Revision int64 `json:"revision"`
		}
		if e := service.DecodeAssetInput(r.Body, &revision); e != nil {
			assetAPIError(w, e)
			return
		}
		in.Revision = revision.Revision
	} else {
		if e := service.DecodeAssetInput(r.Body, &in); e != nil {
			assetAPIError(w, e)
			return
		}
	}
	if version.Valid && in.Revision < 1 {
		writeError(w, 400, "revision is required")
		return
	}
	v, e := h.assets().SaveVersion(r.Context(), ws, a.ID, version, actor, in, publish)
	if e != nil {
		assetAPIError(w, e)
		return
	}
	status := 200
	if !version.Valid {
		status = 201
	}
	h.publish(protocol.EventAssetChanged, uuidToString(ws), "member", uuidToString(actor), map[string]any{"asset_id": uuidToString(a.ID), "version_id": uuidToString(v.ID)})
	writeJSON(w, status, service.AssetVersionDTO(v))
}
func (h *Handler) ArchiveAsset(w http.ResponseWriter, r *http.Request) {
	ws, actor, ok := h.assetAccess(w, r, true, true)
	if !ok {
		return
	}
	a, ok := h.assetTarget(w, r, ws)
	if !ok {
		return
	}
	out, e := h.assets().Archive(r.Context(), ws, a.ID, actor)
	if e != nil {
		assetAPIError(w, e)
		return
	}
	h.publish(protocol.EventAssetChanged, uuidToString(ws), "member", uuidToString(actor), map[string]any{"asset_id": uuidToString(a.ID)})
	writeJSON(w, 200, out)
}
func (h *Handler) ListAssetFiles(w http.ResponseWriter, r *http.Request) {
	ws, _, ok := h.assetAccess(w, r, false, false)
	if !ok {
		return
	}
	a, ok := h.assetTarget(w, r, ws)
	if !ok {
		return
	}
	version, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "versionId"), "version_id")
	if !ok {
		return
	}
	if _, e := h.Queries.GetAssetVersion(r.Context(), db.GetAssetVersionParams{WorkspaceID: ws, AssetID: a.ID, ID: version}); e != nil {
		assetAPIError(w, e)
		return
	}
	n, ok := assetPageLimit(w, r)
	if !ok {
		return
	}
	out, e := h.assets().Files(r.Context(), ws, a.ID, version, r.URL.Query().Get("cursor"), n)
	if e != nil {
		assetAPIError(w, e)
		return
	}
	writeJSON(w, 200, out)
}
func (h *Handler) GetAssetLineage(w http.ResponseWriter, r *http.Request) {
	ws, _, ok := h.assetAccess(w, r, false, false)
	if !ok {
		return
	}
	a, ok := h.assetTarget(w, r, ws)
	if !ok {
		return
	}
	n, ok := assetPageLimit(w, r)
	if !ok {
		return
	}
	out, e := h.assets().Lineage(r.Context(), ws, a.ID, r.URL.Query().Get("cursor"), n)
	if e != nil {
		assetAPIError(w, e)
		return
	}
	writeJSON(w, 200, out)
}
