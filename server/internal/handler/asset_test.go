package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type assetTestScope struct{ ws, owner, member string }

func newAssetTestScope(t *testing.T) assetTestScope {
	t.Helper()
	suffix := uuid.NewString()
	ws := dbfx.Workspace(t, "Asset tests", "asset-"+suffix)
	owner := dbfx.User(t, "Asset owner", suffix+"-owner@example.test")
	member := dbfx.User(t, "Asset member", suffix+"-member@example.test")
	dbfx.Member(t, ws, owner, "owner")
	dbfx.Member(t, ws, member, "member")
	// Catalog operations intentionally retain history; remove only this test workspace's data.
	for _, table := range []string{"asset", "asset_version", "asset_file", "asset_location", "asset_relation", "asset_audit", "asset_upload_session", "asset_upload_part", "asset_object_receipt", "asset_cleanup_intent", "asset_training_approval", "asset_training_run", "asset_evaluation"} {
		dbfx.Cleanup(t, "DELETE FROM "+table+" WHERE workspace_id=$1", ws)
	}
	return assetTestScope{ws, owner, member}
}
func (s assetTestScope) request(method, path, user string, body any, ids ...string) *http.Request {
	req := testutil.JSONRequest(method, path, body)
	testutil.WithHeaders(req, "X-User-ID", user, "X-Workspace-ID", s.ws)
	params := []string{"id", s.ws}
	params = append(params, ids...)
	return testutil.WithURLParams(req, params...)
}
func (s assetTestScope) create(t *testing.T, name string, version service.AssetVersionInput) service.AssetRecord {
	t.Helper()
	var out service.AssetRecord
	testutil.Call(t, testHandler.CreateAsset, s.request("POST", "/assets", s.member, service.AssetCreateInput{Kind: "dataset", Name: name, OwnerID: s.member, Version: version})).Want(201).JSON(&out)
	return out
}
func TestAssetLifecycleAndGovernance(t *testing.T) {
	s := newAssetTestScope(t)
	declaration := service.AssetVersionInput{Label: "v1", SourceSummary: "historical data", Files: []service.AssetFileInput{{RelativePath: "data.json"}}, Locations: []service.AssetLocationInput{{Kind: "external", Node: "gpu-1", Path: "/datasets/data"}}}
	record := s.create(t, "Historical data", declaration)
	id, vID := uuidToString(record.Asset.ID), uuidToString(record.Version.ID)
	if record.Version.VerificationStatus != "pending" || record.Version.ReviewStatus != "unknown" || record.Version.ManifestDigest.Valid {
		t.Fatalf("invented evidence: %+v", record.Version)
	}
	var list service.AssetListResponse
	testutil.Call(t, testHandler.ListAssets, s.request("GET", "/assets", s.member, nil)).Want(200).JSON(&list)
	if len(list.Items) != 0 {
		t.Fatal("default catalog includes draft")
	}
	testutil.Call(t, testHandler.ListAssets, s.request("GET", "/assets?publication=draft", s.owner, nil)).Want(200).JSON(&list)
	if len(list.Items) != 1 {
		t.Fatal("draft not shared with member")
	}
	pubBody := map[string]any{"revision": 1}
	testutil.Call(t, testHandler.PublishAssetVersion, s.request("POST", "/publish", s.member, pubBody, "assetId", id, "versionId", vID)).Want(403)
	declaration.Revision = 1
	declaration.SourceSummary = "corrected source"
	var edited service.AssetVersionResponse
	testutil.Call(t, testHandler.SaveAssetVersion, s.request("PUT", "/version", s.member, declaration, "assetId", id, "versionId", vID)).Want(200).JSON(&edited)
	testutil.Call(t, testHandler.SaveAssetVersion, s.request("PUT", "/version", s.member, declaration, "assetId", id, "versionId", vID)).Want(409)
	testutil.Call(t, testHandler.PublishAssetVersion, s.request("POST", "/publish", s.owner, pubBody, "assetId", id, "versionId", vID)).Want(409)
	pubBody["revision"] = edited.Revision
	var published service.AssetVersionResponse
	testutil.Call(t, testHandler.PublishAssetVersion, s.request("POST", "/publish", s.owner, pubBody, "assetId", id, "versionId", vID)).Want(200).JSON(&published)
	if published.PublicationStatus != "published" || published.VerificationStatus != "pending" || published.ReviewStatus != "unknown" || published.VerifiedAt.Valid {
		t.Fatalf("publication upgraded evidence: %+v", published)
	}
	testutil.Call(t, testHandler.PublishAssetVersion, s.request("POST", "/publish", s.owner, pubBody, "assetId", id, "versionId", vID)).Want(200)
	if n := dbfx.Count(t, "SELECT count(*) FROM asset_audit WHERE asset_id=$1 AND action='published'", id); n != 1 {
		t.Fatalf("publication audit count %d", n)
	}
	declaration.Revision = published.Revision
	testutil.Call(t, testHandler.SaveAssetVersion, s.request("PUT", "/version", s.owner, declaration, "assetId", id, "versionId", vID)).Want(409)
	testutil.Call(t, testHandler.ListAssets, s.request("GET", "/assets", s.member, nil)).Want(200).JSON(&list)
	if len(list.Items) != 1 || list.Items[0].Version.ID != published.ID {
		t.Fatal("published match absent")
	}
	testutil.Call(t, testHandler.ArchiveAsset, s.request("POST", "/archive", s.member, nil, "assetId", id)).Want(403)
	testutil.Call(t, testHandler.ArchiveAsset, s.request("POST", "/archive", s.owner, nil, "assetId", id)).Want(200)
	testutil.Call(t, testHandler.ListAssets, s.request("GET", "/assets?publication=archived", s.member, nil)).Want(200).JSON(&list)
	if len(list.Items) != 1 || !list.Items[0].Asset.ArchivedAt.Valid {
		t.Fatal("archive absent")
	}
	if n := dbfx.Count(t, "SELECT count(*) FROM asset_location WHERE asset_id=$1 AND path='/datasets/data'", id); n != 1 {
		t.Fatal("archive removed source declaration")
	}
}
func TestAssetRegistrationNormalizesTags(t *testing.T) {
	s := newAssetTestScope(t)
	var out service.AssetRecord
	input := service.AssetCreateInput{Kind: "dataset", Name: "Tagged data", OwnerID: s.member,
		Tags: []string{" survey ", "survey", "field"}, Version: service.AssetVersionInput{Label: "v1", SourceSummary: "test"}}
	testutil.Call(t, testHandler.CreateAsset, s.request("POST", "/assets", s.member, input)).Want(201).JSON(&out)
	if len(out.Asset.Tags) != 2 || out.Asset.Tags[0] != "survey" || out.Asset.Tags[1] != "field" {
		t.Fatalf("unexpected tags: %v", out.Asset.Tags)
	}
	var list service.AssetListResponse
	testutil.Call(t, testHandler.ListAssets, s.request("GET", "/assets?publication=draft&tag=survey", s.member, nil)).Want(200).JSON(&list)
	if len(list.Items) != 1 || list.Items[0].Asset.ID != out.Asset.ID {
		t.Fatal("normalized tag cannot be filtered")
	}
}

func TestAssetDraftPreservesOnlyUnchangedFileIdentities(t *testing.T) {
	s := newAssetTestScope(t)
	size := int64(10)
	in := service.AssetVersionInput{Label: "v1", SourceSummary: "source", Files: []service.AssetFileInput{
		{RelativePath: "keep", SizeBytes: &size, SHA256: strings.Repeat("a", 64)},
		{RelativePath: "change", SizeBytes: &size},
		{RelativePath: "remove"},
	}}
	record := s.create(t, "Stable files", in)
	aID, vID := uuidToString(record.Asset.ID), uuidToString(record.Version.ID)
	files := func() map[string]db.AssetFile {
		t.Helper()
		var page service.AssetPage[db.AssetFile]
		testutil.Call(t, testHandler.ListAssetFiles, s.request("GET", "/files", s.owner, nil, "assetId", aID, "versionId", vID)).Want(200).JSON(&page)
		out := map[string]db.AssetFile{}
		for _, f := range page.Items {
			out[f.RelativePath] = f
		}
		return out
	}
	before := files()
	dbfx.Exec(t, "UPDATE asset_version SET verification_status='verified',manifest_digest=$2,verified_at=now() WHERE id=$1", vID, strings.Repeat("b", 64))
	in.Revision, in.SourceSummary = 1, "corrected source"
	in.Files = []service.AssetFileInput{in.Files[1], in.Files[0], {RelativePath: "new"}}
	in.Files[0].Role = "annotation"
	var edited service.AssetVersionResponse
	testutil.Call(t, testHandler.SaveAssetVersion, s.request("PUT", "/version", s.member, in, "assetId", aID, "versionId", vID)).Want(200).JSON(&edited)
	after := files()
	if len(after) != 3 || after["keep"].ID != before["keep"].ID || after["change"].ID == before["change"].ID || after["remove"].ID.Valid || !after["new"].ID.Valid {
		t.Fatalf("incorrect file identity reconciliation: before=%+v after=%+v", before, after)
	}
	if edited.VerificationStatus != "pending" || edited.ManifestDigest.Valid || edited.VerifiedAt.Valid || edited.ReviewStatus != "unknown" {
		t.Fatalf("draft edit retained stale manifest evidence: %+v", edited)
	}
}
func TestAssetMachineWritesAndWorkspaceIsolation(t *testing.T) {
	s := newAssetTestScope(t)
	other := newAssetTestScope(t)
	v := service.AssetVersionInput{Label: "v1", SourceSummary: "test"}
	record := s.create(t, "Private workspace data", v)
	id, vID := uuidToString(record.Asset.ID), uuidToString(record.Version.ID)
	cases := []struct {
		name, method string
		h            http.HandlerFunc
	}{
		{"register", "POST", testHandler.CreateAsset}, {"new version", "POST", testHandler.SaveAssetVersion}, {"edit", "PUT", testHandler.SaveAssetVersion}, {"publish", "POST", testHandler.PublishAssetVersion}, {"archive", "POST", testHandler.ArchiveAsset},
	}
	for _, source := range []string{"task_token", "cloud_pat"} {
		for _, tc := range cases {
			t.Run(source+"/"+tc.name, func(t *testing.T) {
				req := s.request(tc.method, "/assets", s.owner, map[string]any{}, "assetId", id, "versionId", vID)
				req.Header.Set("X-Actor-Source", source)
				testutil.Call(t, tc.h, req).Want(403)
			})
		}
	}
	fixture := testutil.New(testPool, s.ws, s.member)
	runtimeID := fixture.Runtime(t, "Asset reader runtime", testutil.Cols{"owner_id": s.owner})
	agentID := fixture.Agent(t, "Asset reader", runtimeID)
	issueID := fixture.Issue(t, "Find dataset assets")
	taskID := fixture.Task(t, agentID, testutil.Cols{
		"runtime_id": runtimeID, "issue_id": issueID, "status": "running", "originator_user_id": s.member,
		"accountable_user_id": s.member, "originator_source": "direct_human",
	})
	assetRead := func() *http.Request {
		return testutil.WithHeaders(s.request("GET", "/assets", s.owner, nil),
			"X-Actor-Source", "task_token", "X-Agent-ID", agentID, "X-Task-ID", taskID)
	}
	testutil.Call(t, testHandler.ListAssets, assetRead()).Want(http.StatusOK)
	fixture.Exec(t, "UPDATE agent_task_queue SET originator_user_id = $2, accountable_user_id = $2 WHERE id = $1", taskID, other.owner)
	testutil.Call(t, testHandler.ListAssets, assetRead()).Want(http.StatusForbidden)
	fixture.Exec(t, "UPDATE agent_task_queue SET originator_user_id = NULL, accountable_user_id = NULL, originator_source = NULL WHERE id = $1", taskID)
	testutil.Call(t, testHandler.ListAssets, assetRead()).Want(http.StatusForbidden)
	req := other.request("GET", "/assets", other.owner, nil)
	req.Header.Set("X-Actor-Source", "task_token")
	req.Header.Set("X-Workspace-ID", s.ws)
	testutil.Call(t, testHandler.ListAssets, req).Want(403)
	testutil.Call(t, testHandler.GetAsset, other.request("GET", "/asset", other.owner, nil, "assetId", id)).Want(404)
	testutil.Call(t, testHandler.GetAsset, s.request("GET", "/asset", other.owner, nil, "assetId", id)).Want(404)
	// Cross-workspace ownership, project, and linked-source declarations must roll back.
	for _, input := range []service.AssetCreateInput{
		{Kind: "dataset", Name: "bad owner", OwnerID: other.owner, Version: v},
		{Kind: "dataset", Name: "bad project", OwnerID: s.owner, ProjectID: dbfx.Project(t, "Other project", testutil.Cols{"workspace_id": other.ws}), Version: v},
		{Kind: "dataset", Name: "bad source", OwnerID: s.owner, Version: service.AssetVersionInput{Label: "v1", SourceSummary: "x", Locations: []service.AssetLocationInput{{Kind: "issue", ReferenceID: dbfx.Issue(t, "Other issue", testutil.Cols{"workspace_id": other.ws})}}}},
		{Kind: "dataset", Name: "bad relation", OwnerID: other.owner, Version: service.AssetVersionInput{Label: "v1", SourceSummary: "x", Relations: []service.AssetRelationInput{{SourceVersionID: vID, Kind: "derived_from"}}}},
	} {
		testutil.Call(t, testHandler.CreateAsset, s.request("POST", "/assets", s.owner, input)).Want(400)
	}
	testutil.Call(t, testHandler.CreateAsset, s.request("POST", "/assets", s.owner, `{"verification_status":"verified"}`)).Want(400)
}
func TestAssetFiltersUseOneVersionAndCursorScope(t *testing.T) {
	s := newAssetTestScope(t)
	a := s.create(t, "Alpha", service.AssetVersionInput{Label: "coco", SourceSummary: "x", Metadata: service.AssetMetadata{Format: "coco"}})
	id, vID := uuidToString(a.Asset.ID), uuidToString(a.Version.ID)
	dbfx.Exec(t, "UPDATE asset_version SET publication_status='published',review_status='approved' WHERE id=$1", vID)
	var newer service.AssetVersionResponse
	testutil.Call(t, testHandler.SaveAssetVersion, s.request("POST", "/versions", s.member, service.AssetVersionInput{Label: "yolo", SourceSummary: "x", Metadata: service.AssetMetadata{Format: "yolo"}}, "assetId", id)).Want(201).JSON(&newer)
	dbfx.Exec(t, "UPDATE asset_version SET publication_status='published' WHERE id=$1", uuidToString(newer.ID))
	var out service.AssetListResponse
	testutil.Call(t, testHandler.ListAssets, s.request("GET", "/assets?format=yolo&review=approved", s.owner, nil)).Want(200).JSON(&out)
	if len(out.Items) != 0 {
		t.Fatal("filters matched different versions")
	}
	testutil.Call(t, testHandler.ListAssets, s.request("GET", "/assets?format=coco&review=approved", s.owner, nil)).Want(200).JSON(&out)
	if len(out.Items) != 1 || uuidToString(out.Items[0].Version.ID) != vID {
		t.Fatal("matched version is not the filtered version")
	}
	for _, name := range []string{"Beta", "Gamma"} {
		s.create(t, name, service.AssetVersionInput{Label: "v1", SourceSummary: "x"})
	}
	testutil.Call(t, testHandler.ListAssets, s.request("GET", "/assets?publication=all&sort=name_asc&limit=1", s.owner, nil)).Want(200).JSON(&out)
	if len(out.Items) != 1 || out.Items[0].Asset.Name != "Alpha" || out.NextCursor == "" {
		t.Fatalf("first page %+v", out)
	}
	cursor := url.QueryEscape(out.NextCursor)
	testutil.Call(t, testHandler.ListAssets, s.request("GET", "/assets?publication=all&sort=name_asc&limit=1&cursor="+cursor, s.owner, nil)).Want(200).JSON(&out)
	if len(out.Items) != 1 || out.Items[0].Asset.Name != "Beta" {
		t.Fatalf("next page %+v", out)
	}
	for _, query := range []string{"?limit=101", "?kind=invalid", "?cursor=bad", "?kind=dataset&kind=model", "?publication=all&sort=updated_desc&cursor=" + cursor} {
		testutil.Call(t, testHandler.ListAssets, s.request("GET", "/assets"+query, s.owner, nil)).Want(400)
	}
}
func TestAssetConcurrentPublishAndEdit(t *testing.T) {
	s := newAssetTestScope(t)
	record := s.create(t, "Race", service.AssetVersionInput{Label: "v1", SourceSummary: "x"})
	id, vID := uuidToString(record.Asset.ID), uuidToString(record.Version.ID)
	var wait sync.WaitGroup
	start := make(chan struct{})
	results := make(chan error, 2)
	svc := testHandler.assets()
	for _, publish := range []bool{true, false} {
		wait.Add(1)
		go func(publish bool) {
			defer wait.Done()
			<-start
			_, err := svc.SaveVersion(context.Background(), parseUUID(s.ws), parseUUID(id), parseUUID(vID), parseUUID(s.owner), service.AssetVersionInput{Revision: 1, Label: "v1", SourceSummary: "changed"}, publish)
			results <- err
		}(publish)
	}
	close(start)
	wait.Wait()
	close(results)
	success, conflict := 0, 0
	for err := range results {
		if err == nil {
			success++
		} else if err == service.ErrAssetConflict {
			conflict++
		} else {
			t.Fatal(err)
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatal(fmt.Sprintf("success %d conflict %d", success, conflict))
	}
	var current db.AssetVersion
	current, err := testHandler.Queries.GetAssetVersion(context.Background(), db.GetAssetVersionParams{WorkspaceID: parseUUID(s.ws), AssetID: parseUUID(id), ID: parseUUID(vID)})
	if err != nil {
		t.Fatal(err)
	}
	if current.Revision != 2 {
		t.Fatal("concurrent mutation overwrote revision")
	}
}

func TestAssetProvenanceAndMissingSource(t *testing.T) {
	s := newAssetTestScope(t)
	other := newAssetTestScope(t)
	issue := dbfx.Issue(t, "Source issue", testutil.Cols{"workspace_id": s.ws})
	source := s.create(t, "Source", service.AssetVersionInput{Label: "v1", SourceSummary: "source", Locations: []service.AssetLocationInput{{Kind: "issue", ReferenceID: issue}}})
	sourceID, sourceVersion := uuidToString(source.Asset.ID), uuidToString(source.Version.ID)
	childInput := service.AssetCreateInput{Kind: "model", Name: "Derived model", OwnerID: s.member, Version: service.AssetVersionInput{Label: "v1", SourceSummary: "training declared by owner", Relations: []service.AssetRelationInput{{Kind: "derived_from", SourceVersionID: sourceVersion}}}}
	testutil.Call(t, testHandler.CreateAsset, s.request("POST", "/assets", s.member, childInput)).Want(400)
	testutil.Call(t, testHandler.PublishAssetVersion, s.request("POST", "/publish", s.owner, map[string]any{"revision": 1}, "assetId", sourceID, "versionId", sourceVersion)).Want(200)
	testutil.Call(t, testHandler.CreateAsset, other.request("POST", "/assets", other.member, service.AssetCreateInput{Kind: "model", Name: "Cross workspace", OwnerID: other.member, Version: childInput.Version})).Want(400)
	var child service.AssetRecord
	testutil.Call(t, testHandler.CreateAsset, s.request("POST", "/assets", s.member, childInput)).Want(201).JSON(&child)
	childID, childVersion := uuidToString(child.Asset.ID), uuidToString(child.Version.ID)
	var detail service.AssetDetail
	testutil.Call(t, testHandler.GetAsset, s.request("GET", "/asset", s.member, nil, "assetId", childID, "versionId", childVersion)).Want(200).JSON(&detail)
	if len(detail.Relations) != 1 || uuidToString(detail.Relations[0].SourceAssetID) != sourceID {
		t.Fatal("source link lost")
	}
	testutil.Call(t, testHandler.GetAsset, s.request("GET", "/asset", s.member, nil, "assetId", childID, "versionId", sourceVersion)).Want(404)
	testutil.Call(t, testHandler.ListAssetFiles, s.request("GET", "/files", s.member, nil, "assetId", childID, "versionId", sourceVersion)).Want(404)
	dbfx.Exec(t, "DELETE FROM issue WHERE id=$1", issue)
	testutil.Call(t, testHandler.GetAsset, s.request("GET", "/asset", s.member, nil, "assetId", sourceID, "versionId", sourceVersion)).Want(200).JSON(&detail)
	if len(detail.Locations) != 1 || detail.Locations[0].SourceReferenceExists || detail.Locations[0].CheckedAt.Valid || detail.Version.VerificationStatus != "pending" {
		t.Fatalf("lost missing source or invented check: %+v", detail)
	}
	// Membership is rechecked; a formerly authorized identity cannot keep reading.
	dbfx.Exec(t, "DELETE FROM member WHERE workspace_id=$1 AND user_id=$2", s.ws, s.member)
	testutil.Call(t, testHandler.GetAsset, s.request("GET", "/asset", s.member, nil, "assetId", sourceID)).Want(404)
}
func TestAssetWorkspaceDeletionCleansCatalogOnly(t *testing.T) {
	s := newAssetTestScope(t)
	record := s.create(t, "Delete catalog", service.AssetVersionInput{Label: "v1", SourceSummary: "source", Files: []service.AssetFileInput{{RelativePath: "data.json"}}, Locations: []service.AssetLocationInput{{Kind: "external", Path: "/external/keep"}}})
	id := uuidToString(record.Asset.ID)
	testutil.Call(t, testHandler.PublishAssetVersion, s.request("POST", "/publish", s.owner, map[string]any{"revision": 1}, "assetId", id, "versionId", uuidToString(record.Version.ID))).Want(200)
	s.create(t, "Dependent model", service.AssetVersionInput{Label: "v1", SourceSummary: "derived", Relations: []service.AssetRelationInput{{Kind: "derived_from", SourceVersionID: uuidToString(record.Version.ID)}}})
	testutil.Call(t, testHandler.DeleteWorkspace, s.request("DELETE", "/workspace", s.owner, nil)).Want(204)
	for _, table := range []string{"asset", "asset_version", "asset_file", "asset_location", "asset_relation", "asset_audit", "asset_upload_session", "asset_upload_part", "asset_object_receipt", "asset_cleanup_intent"} {
		if count := dbfx.Count(t, "SELECT count(*) FROM "+table+" WHERE workspace_id=$1", s.ws); count != 0 {
			t.Errorf("%s retained %d workspace rows", table, count)
		}
	}
}
