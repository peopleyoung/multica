package handler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/assetstore"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/plugincontract"
	"github.com/multica-ai/multica/server/pkg/remotemcp"
)

func TestPluginAgentHookManagedAssetRoundTrip(t *testing.T) {
	ctx := t.Context()
	scope := newAssetTestScope(t)
	pluginRequest := func(method, path string, body []byte, params map[string]string) *http.Request {
		request := pluginHandlerRequest(method, path, body, params)
		request.Header.Set("X-User-ID", scope.member)
		request.Header.Set("X-Workspace-ID", scope.ws)
		return request
	}
	cleanupPluginInstallations(t)
	withPluginsV1Flag(t, testHandler, true)

	store, err := assetstore.NewLocal(t.TempDir() + "/managed")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h := *testHandler
	h.AssetTransfers = &service.AssetTransferService{
		Queries: h.Queries, TxStarter: h.TxStarter, Bytes: store,
		Policy: service.DefaultAssetStoragePolicy(),
	}
	h.DataOperations = &service.DataOperationService{Queries: h.Queries, TxStarter: h.TxStarter, Transfers: h.AssetTransfers}

	var callbackURL string
	var sourceRead, outputUploaded bool
	var cancellationRejected, revocationRejected bool
	var agentID, bindingID, workspaceID string
	outputBytes := []byte("normalized dataset")
	outputDigest := sha256.Sum256(outputBytes)
	outputSHA := hex.EncodeToString(outputDigest[:])
	callbacks := chi.NewRouter()
	registerTestPluginDataOperationRoutes(callbacks, &h)
	callbackServer := httptest.NewServer(callbacks)
	t.Cleanup(callbackServer.Close)
	callbackURL = callbackServer.URL

	pluginHook := quietServer(t, func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ManagedAsset plugincontract.ManagedAssetInvocation `json:"managed_asset"`
			Input        struct {
				IdempotencyKey string `json:"idempotency_key"`
			} `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		grant := request.ManagedAsset.Grant
		if grant == nil {
			http.Error(w, "managed asset grant missing", http.StatusBadRequest)
			return
		}
		client := &http.Client{}
		callPluginDataAPI := func(method, path string, body io.Reader) *http.Response {
			t.Helper()
			apiRequest, err := http.NewRequestWithContext(r.Context(), method, grant.URL+path, body)
			if err != nil {
				t.Errorf("create grant API request: %v", err)
				return nil
			}
			apiRequest.Header.Set("Authorization", "Bearer "+grant.Token)
			response, err := client.Do(apiRequest)
			if err != nil {
				t.Errorf("call grant API %s: %v", path, err)
				return nil
			}
			return response
		}
		if request.Input.IdempotencyKey == "plugin-cancel" {
			cancelResponse := callPluginDataAPI(http.MethodPost, "/cancel", strings.NewReader(`{"expected_revision":1}`))
			if cancelResponse == nil {
				return
			}
			if cancelResponse.StatusCode != http.StatusOK {
				t.Errorf("cancel plugin operation: status=%d", cancelResponse.StatusCode)
				cancelResponse.Body.Close()
				return
			}
			cancelResponse.Body.Close()
			denied := callPluginDataAPI(http.MethodGet, "/source", nil)
			if denied == nil {
				return
			}
			cancellationRejected = denied.StatusCode == http.StatusForbidden
			if !cancellationRejected {
				t.Errorf("cancelled operation still allowed source access: status=%d", denied.StatusCode)
			}
			denied.Body.Close()
			_, _ = fmt.Fprint(w, `{"summary":"cancelled"}`)
			return
		}
		if request.Input.IdempotencyKey == "plugin-revoke" {
			disableRequest := pluginRequest(http.MethodPut, "/capabilities/enabled",
				[]byte(`{"enabled":false,"expected_revision":1}`), map[string]string{"id": agentID, "bindingId": bindingID})
			disableRequest.Header.Set("X-Workspace-ID", workspaceID)
			disableResponse := httptest.NewRecorder()
			h.SetAgentCapabilityEnabled(disableResponse, disableRequest)
			if disableResponse.Code != http.StatusNoContent {
				t.Errorf("revoke capability during hook execution: status=%d body=%s", disableResponse.Code, disableResponse.Body.String())
				return
			}
			denied := callPluginDataAPI(http.MethodGet, "/source", nil)
			if denied == nil {
				return
			}
			revocationRejected = denied.StatusCode == http.StatusForbidden
			if !revocationRejected {
				t.Errorf("revoked operation still allowed source access: status=%d", denied.StatusCode)
			}
			denied.Body.Close()
			_, _ = fmt.Fprint(w, `{"summary":"revoked"}`)
			return
		}
		if request.Input.IdempotencyKey == "plugin-round-trip" {
			if _, err := testPool.Exec(r.Context(), "DELETE FROM member WHERE workspace_id=$1 AND user_id=$2", scope.ws, scope.member); err != nil {
				t.Errorf("remove originating member during Plugin execution: %v", err)
				return
			}
		}
		readResponse := callPluginDataAPI(http.MethodGet, "/source", nil)
		if readResponse == nil {
			return
		}
		var source service.PluginDataOperationSource
		if readResponse.StatusCode != http.StatusOK || json.NewDecoder(readResponse.Body).Decode(&source) != nil {
			t.Errorf("read source manifest: status=%d", readResponse.StatusCode)
			readResponse.Body.Close()
			return
		}
		readResponse.Body.Close()
		if len(source.Files) != 1 {
			t.Errorf("source files=%d, want one", len(source.Files))
			return
		}
		fileResponse := callPluginDataAPI(http.MethodGet, "/source/files/"+source.Files[0].ID, nil)
		if fileResponse == nil {
			return
		}
		body, readErr := io.ReadAll(fileResponse.Body)
		fileResponse.Body.Close()
		if fileResponse.StatusCode != http.StatusOK || readErr != nil || string(body) != "source dataset" {
			t.Errorf("read source file: status=%d body=%q err=%v", fileResponse.StatusCode, body, readErr)
			return
		}
		sourceRead = true

		outputFile := service.AssetFileInput{
			RelativePath: "normalized.txt", Role: "data", ContentType: "text/plain",
			SizeBytes: int64Pointer(int64(len(outputBytes))), SHA256: outputSHA,
		}
		declaration, _ := json.Marshal(map[string]any{"files": []service.AssetFileInput{outputFile}})
		declareResponse := callPluginDataAPI(http.MethodPost, "/outputs", bytes.NewReader(declaration))
		if declareResponse == nil {
			return
		}
		var output service.PluginDataOperationOutput
		if declareResponse.StatusCode != http.StatusOK || json.NewDecoder(declareResponse.Body).Decode(&output) != nil || len(output.Files) != 1 {
			t.Errorf("declare output: status=%d", declareResponse.StatusCode)
			declareResponse.Body.Close()
			return
		}
		declareResponse.Body.Close()

		reserveBody, _ := json.Marshal(service.AssetUploadInput{
			ClientToken: "7bea2147-eed1-41ab-b485-29be32da0170", Revision: output.Revision,
			FileID: output.Files[0].ID,
		})
		reserveResponse := callPluginDataAPI(http.MethodPost, "/outputs/"+output.Files[0].ID, bytes.NewReader(reserveBody))
		if reserveResponse == nil {
			return
		}
		var upload struct {
			ID string `json:"id"`
		}
		if reserveResponse.StatusCode != http.StatusAccepted || json.NewDecoder(reserveResponse.Body).Decode(&upload) != nil || upload.ID == "" {
			t.Errorf("reserve output upload: status=%d", reserveResponse.StatusCode)
			reserveResponse.Body.Close()
			return
		}
		reserveResponse.Body.Close()

		startResponse := callPluginDataAPI(http.MethodPost, "/uploads/"+upload.ID+"/start", strings.NewReader("{}"))
		if startResponse == nil {
			return
		}
		if startResponse.StatusCode != http.StatusOK {
			t.Errorf("start upload: status=%d", startResponse.StatusCode)
			startResponse.Body.Close()
			return
		}
		startResponse.Body.Close()

		partRequest, _ := http.NewRequestWithContext(r.Context(), http.MethodPut, grant.URL+"/uploads/"+upload.ID+"/parts/1", bytes.NewReader(outputBytes))
		partRequest.Header.Set("Authorization", "Bearer "+grant.Token)
		partRequest.Header.Set("Content-Type", "application/octet-stream")
		partRequest.Header.Set("X-Asset-Part-SHA256", outputSHA)
		partResponse, err := client.Do(partRequest)
		if err != nil {
			t.Errorf("upload output part: %v", err)
			return
		}
		if partResponse.StatusCode != http.StatusNoContent {
			t.Errorf("upload output part: status=%d", partResponse.StatusCode)
			partResponse.Body.Close()
			return
		}
		partResponse.Body.Close()
		completeResponse := callPluginDataAPI(http.MethodPost, "/uploads/"+upload.ID+"/complete", strings.NewReader("{}"))
		if completeResponse == nil {
			return
		}
		if completeResponse.StatusCode != http.StatusOK {
			t.Errorf("complete upload: status=%d", completeResponse.StatusCode)
			completeResponse.Body.Close()
			return
		}
		completeResponse.Body.Close()

		finishResponse := callPluginDataAPI(http.MethodPost, "/finish", strings.NewReader(`{"summary":"normalized"}`))
		if finishResponse == nil {
			return
		}
		if finishResponse.StatusCode != http.StatusOK {
			t.Errorf("finish operation: status=%d", finishResponse.StatusCode)
			finishResponse.Body.Close()
			return
		}
		finishResponse.Body.Close()
		outputUploaded = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"summary":"finished"}`)
	})
	var mcpResult struct {
		OutputVersionID         string
		OutputSHA256            string
		CancellationRejected    bool
		RevocationRejected      bool
		RevokeCapability        func() bool
		RemoveOriginatingMember func(context.Context) error
	}
	mcpResult.RemoveOriginatingMember = func(ctx context.Context) error {
		_, err := testPool.Exec(ctx, "DELETE FROM member WHERE workspace_id=$1 AND user_id=$2", scope.ws, scope.member)
		return err
	}
	mcpServer := managedAssetMCPServer(t, &mcpResult)
	caPath := filepath.Join(t.TempDir(), "managed-mcp-ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: mcpServer.Certificate().Raw}), 0o600); err != nil {
		t.Fatalf("write Remote MCP test CA: %v", err)
	}
	t.Setenv(remotemcp.DevCAEnv, caPath)
	t.Setenv(remotemcp.DevOriginsEnv, mcpServer.URL)

	manifest := fmt.Sprintf(`{
	  "manifest_version": 1,
	  "key": "com.example.dataset",
	  "name": "Dataset Processor",
	  "version": "1.0.0",
	  "author": {"name":"test"},
	  "scopes": ["assets:dataset_read", "assets:dataset_output", "net:%s"],
	  "contributes": {"hooks": [{
	    "key": "normalize",
	    "name": "Normalize",
	    "description": "Normalize the selected dataset files and write a managed output version.",
	    "input_schema": {"type":"object","properties":{
	      "asset_id":{"type":"string"},
	      "version_id":{"type":"string"},
	      "idempotency_key":{"type":"string"}
	    },"required":["asset_id","version_id","idempotency_key"]},
	    "triggers": ["agent"],
	    "transport": {"type":"http","url":"%s/normalize"},
	    "timeout_ms": 10000,
	    "managed_assets": [{
	      "mode":"sync","result":"dataset",
	      "arguments":{"asset_id":"asset_id","version_id":"version_id","idempotency_key":"idempotency_key"}
	    }]
	  }, {
	    "key": "mcp_dataset",
	    "name": "MCP Dataset",
	    "description": "Inspect a dataset through a reviewed Remote MCP tool.",
	    "triggers": ["agent"],
	    "transport": {"type":"mcp","url":"%s"}
	  }]}
	}`, hostOf(t, pluginHook.URL), pluginHook.URL, mcpServer.URL)
	versionID := withLocalPluginSourceIn(t, t.TempDir(), manifest, scope.ws, scope.member)
	plugins := testHandler.PluginService
	previous := *plugins
	plugins.DevOrigins = []string{pluginHook.URL, mcpServer.URL}
	plugins.HookClient = pluginHook.Client()
	plugins.DeploymentKey = bytes.Repeat([]byte{5}, 32)
	plugins.CallbackBaseURL = callbackURL
	plugins.Callbacks = service.NewCallbackTokens()
	t.Cleanup(func() { *plugins = previous })
	installBody, _ := json.Marshal(map[string]any{
		"version_id":     versionID,
		"granted_scopes": []string{"assets:dataset_read", "assets:dataset_output", "net:" + hostOf(t, pluginHook.URL)},
	})
	installResponse := httptest.NewRecorder()
	testHandler.InstallPlugin(installResponse, pluginRequest(http.MethodPost, "/plugins", installBody, map[string]string{"id": scope.ws}))
	if installResponse.Code != http.StatusCreated {
		t.Fatalf("install managed-asset plugin: status=%d body=%s", installResponse.Code, installResponse.Body.String())
	}
	var installation struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(installResponse.Body.Bytes(), &installation); err != nil {
		t.Fatal(err)
	}
	defer func() {
		request := pluginRequest(http.MethodDelete, "/plugins", nil, map[string]string{"id": scope.ws, "installationId": installation.ID})
		testHandler.UninstallPlugin(httptest.NewRecorder(), request)
	}()
	mcpList := httptest.NewRecorder()
	testHandler.ListPluginMCPTools(mcpList, pluginRequest(http.MethodGet, "/mcp/tools", nil, map[string]string{
		"id": scope.ws, "installationId": installation.ID, "hookKey": "mcp_dataset",
	}))
	if mcpList.Code != http.StatusOK {
		t.Fatalf("discover managed Remote MCP tools: status=%d body=%s", mcpList.Code, mcpList.Body.String())
	}
	var discovered struct {
		Tools []struct {
			Name                string `json:"name"`
			SchemaDigest        string `json:"schema_digest"`
			ManagedAssetsDigest string `json:"managed_assets_digest"`
		} `json:"tools"`
		InstallationVersion     string `json:"installation_version"`
		ManifestDigest          string `json:"manifest_digest"`
		AuthorizationGeneration int64  `json:"authorization_generation"`
	}
	if err := json.Unmarshal(mcpList.Body.Bytes(), &discovered); err != nil || len(discovered.Tools) != 1 {
		t.Fatalf("decode discovered managed MCP tool: tools=%+v err=%v", discovered.Tools, err)
	}
	approveBody, _ := json.Marshal(map[string]any{
		"tools":                             []string{discovered.Tools[0].Name},
		"schema_digests":                    map[string]string{discovered.Tools[0].Name: discovered.Tools[0].SchemaDigest},
		"managed_assets_digests":            map[string]string{discovered.Tools[0].Name: discovered.Tools[0].ManagedAssetsDigest},
		"expected_installation_version":     discovered.InstallationVersion,
		"expected_manifest_digest":          discovered.ManifestDigest,
		"expected_authorization_generation": discovered.AuthorizationGeneration,
	})
	approval := httptest.NewRecorder()
	testHandler.ApprovePluginMCPTools(approval, pluginRequest(http.MethodPut, "/mcp/tools", approveBody, map[string]string{
		"id": scope.ws, "installationId": installation.ID, "hookKey": "mcp_dataset",
	}))
	if approval.Code != http.StatusOK {
		t.Fatalf("approve managed Remote MCP tool: status=%d body=%s", approval.Code, approval.Body.String())
	}

	sourceBytes := []byte("source dataset")
	sourceSpec := assetTestSpec(string(sourceBytes))
	asset := scope.create(t, "Plugin source", service.AssetVersionInput{
		Label: "source", SourceSummary: "Generated fixture",
		Files: []service.AssetFileInput{{
			RelativePath: "source.txt", Role: "data", ContentType: "text/plain",
			SizeBytes: int64Pointer(sourceSpec.Size), SHA256: sourceSpec.SHA256,
		}},
	})
	files, err := h.Queries.ListAssetFiles(ctx, dbListAssetFilesParams(scope.ws, asset))
	if err != nil || len(files) != 1 {
		t.Fatalf("load source asset file: %v %v", files, err)
	}
	upload, err := h.AssetTransfers.Reserve(ctx, parseUUID(scope.ws), asset.Asset.ID, asset.Version.ID, parseUUID(scope.member), service.AssetUploadInput{
		ClientToken: "521453ef-d852-49dd-90b7-2e228f0c51dd", Revision: asset.Version.Revision, FileID: files[0].ID.String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.AssetTransfers.Initialize(ctx, parseUUID(scope.ws), upload.ID, parseUUID(scope.member)); err != nil {
		t.Fatal(err)
	}
	if err := h.AssetTransfers.PutPart(ctx, parseUUID(scope.ws), upload.ID, parseUUID(scope.member), 1, sourceSpec, bytes.NewReader(sourceBytes)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.AssetTransfers.Complete(ctx, parseUUID(scope.ws), upload.ID, parseUUID(scope.member)); err != nil {
		t.Fatal(err)
	}

	fixture := testutil.New(testPool, scope.ws, scope.member)
	runtimeID := fixture.Runtime(t, "Managed Plugin runtime", testutil.Cols{
		"owner_id": scope.owner, "visibility": "public", "daemon_id": "managed-plugin-test",
	})
	agentID = fixture.Agent(t, "Managed Plugin agent", runtimeID)
	workspaceID = scope.ws
	issueID := fixture.Issue(t, "Run managed Plugin processing")
	taskID := fixture.Task(t, agentID, testutil.Cols{
		"runtime_id": runtimeID, "issue_id": issueID, "status": "running", "originator_user_id": scope.member,
		"accountable_user_id": scope.member, "originator_source": "direct_human",
	})
	tools, err := plugins.AgentHookTools(ctx, parseUUID(scope.ws))
	if err != nil || len(tools) != 1 {
		t.Fatalf("list agent hook tools: %v %+v", err, tools)
	}
	agent, err := h.Queries.GetAgent(ctx, parseUUID(agentID))
	if err != nil {
		t.Fatal(err)
	}
	binding := saveAgentCapabilityBindingRequest{
		Provider: "plugin_hook", ProviderID: installation.ID, CapabilityKey: "normalize", Tools: []string{tools[0].Name},
	}
	_, providerVersion, providerDigest, schemaDigests, valid := h.validateAgentCapabilityBinding(
		pluginRequest(http.MethodPut, "/capabilities", nil, map[string]string{"id": agentID}), agent, binding,
	)
	if !valid {
		t.Fatal("managed Plugin hook was unavailable for binding")
	}
	bindingBody, _ := json.Marshal(map[string]any{
		"provider": binding.Provider, "provider_id": binding.ProviderID, "capability_key": binding.CapabilityKey,
		"provider_version": providerVersion, "provider_digest": providerDigest,
		"tools": binding.Tools, "schema_digests": schemaDigests, "enabled": true, "expected_revision": 0,
	})
	var savedBinding agentCapabilityBindingResponse
	testutil.Call(t, h.SaveAgentCapability, pluginRequest(http.MethodPut, "/capabilities", bindingBody,
		map[string]string{"id": agentID})).Want(http.StatusOK).JSON(&savedBinding)
	bindingID = savedBinding.ID
	mcpBinding := saveAgentCapabilityBindingRequest{
		Provider: "plugin_mcp", ProviderID: installation.ID + ":mcp_dataset",
		CapabilityKey: "mcp_dataset", Tools: []string{discovered.Tools[0].Name},
	}
	_, mcpProviderVersion, mcpProviderDigest, mcpSchemaDigests, valid := h.validateAgentCapabilityBinding(
		pluginRequest(http.MethodPut, "/capabilities", nil, map[string]string{"id": agentID}), agent, mcpBinding,
	)
	if !valid {
		t.Fatal("managed Remote MCP tool was unavailable for binding")
	}
	mcpBindingBody, _ := json.Marshal(map[string]any{
		"provider": mcpBinding.Provider, "provider_id": mcpBinding.ProviderID, "capability_key": mcpBinding.CapabilityKey,
		"provider_version": mcpProviderVersion, "provider_digest": mcpProviderDigest,
		"tools": mcpBinding.Tools, "schema_digests": mcpSchemaDigests, "enabled": true, "expected_revision": 0,
	})
	var savedMCPBinding agentCapabilityBindingResponse
	testutil.Call(t, h.SaveAgentCapability, pluginRequest(http.MethodPut, "/capabilities", mcpBindingBody,
		map[string]string{"id": agentID})).Want(http.StatusOK).JSON(&savedMCPBinding)
	mcpResult.RevokeCapability = func() bool {
		revokeRequest := pluginRequest(http.MethodPut, "/capabilities/enabled",
			[]byte(`{"enabled":false,"expected_revision":1}`), map[string]string{"id": agentID, "bindingId": savedMCPBinding.ID})
		revokeRequest.Header.Set("X-Workspace-ID", scope.ws)
		revokeResponse := httptest.NewRecorder()
		h.SetAgentCapabilityEnabled(revokeResponse, revokeRequest)
		return revokeResponse.Code == http.StatusNoContent
	}
	task, err := h.Queries.GetAgentTask(ctx, parseUUID(taskID))
	if err != nil {
		t.Fatal(err)
	}
	var claim AgentTaskResponse
	if err := h.snapshotClaimedAgentCapabilities(ctx, task, scope.ws, &claim); err != nil {
		t.Fatal(err)
	}
	invoke := func(idempotencyKey string) *httptest.ResponseRecorder {
		t.Helper()
		input, _ := json.Marshal(map[string]any{
			"asset_id": asset.Asset.ID.String(), "version_id": asset.Version.ID.String(), "idempotency_key": idempotencyKey,
		})
		requestBody, _ := json.Marshal(invokeAgentHookRequest{InstallationID: installation.ID, HookKey: "normalize", Input: input})
		request := newDaemonTokenRequest(http.MethodPost, "/api/daemon/tasks/"+taskID+"/plugin-hooks", nil, scope.ws, "managed-plugin-test")
		request.Body = io.NopCloser(bytes.NewReader(requestBody))
		request.Header.Set("Content-Type", "application/json")
		request = withURLParam(request, "id", taskID)
		response := httptest.NewRecorder()
		h.InvokeAgentPluginHook(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("invoke managed hook %q: status=%d body=%s", idempotencyKey, response.Code, response.Body.String())
		}
		return response
	}
	response := invoke("plugin-round-trip")
	if _, err := testPool.Exec(ctx, `INSERT INTO member (workspace_id, user_id, role)
		VALUES ($1, $2, 'member') ON CONFLICT (workspace_id, user_id) DO NOTHING`, scope.ws, scope.member); err != nil {
		t.Fatalf("restore originating workspace member after Plugin execution: %v", err)
	}
	if !sourceRead || !outputUploaded {
		t.Fatalf("Plugin transfer did not complete after its originating member left: source_read=%v output_uploaded=%v", sourceRead, outputUploaded)
	}
	var result struct {
		Output json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	var operation plugincontract.ManagedAssetRun
	if err := json.Unmarshal(result.Output, &operation); err != nil {
		t.Fatalf("decode model-visible operation result: %v; %s", err, result.Output)
	}
	if operation.Status != "succeeded" || operation.OutputVersionID == "" {
		t.Fatalf("plugin operation did not finish with a managed output version: %+v", operation)
	}
	outputVersionID, err := util.ParseUUID(operation.OutputVersionID)
	if err != nil {
		t.Fatal(err)
	}
	version, err := h.Queries.GetAssetVersion(ctx, db.GetAssetVersionParams{
		WorkspaceID: parseUUID(scope.ws), AssetID: asset.Asset.ID, ID: outputVersionID,
	})
	if err != nil || version.VerificationStatus != "verified" || !version.ManifestDigest.Valid {
		t.Fatalf("Plugin output version is not verified: version=%+v err=%v", version, err)
	}
	outputFiles, err := h.Queries.ListAssetFiles(ctx, db.ListAssetFilesParams{
		WorkspaceID: parseUUID(scope.ws), AssetID: asset.Asset.ID, VersionID: outputVersionID, PageLimit: 10,
	})
	if err != nil || len(outputFiles) != 1 || !outputFiles[0].Sha256.Valid || outputFiles[0].Sha256.String != outputSHA {
		t.Fatalf("Plugin output manifest does not match the uploaded file: files=%+v err=%v", outputFiles, err)
	}
	receipt, err := h.Queries.GetActiveAssetObjectReceipt(ctx, db.GetActiveAssetObjectReceiptParams{
		WorkspaceID: parseUUID(scope.ws), AssetID: asset.Asset.ID, VersionID: outputVersionID, FileID: outputFiles[0].ID,
	})
	if err != nil || receipt.Sha256 != outputSHA || receipt.SizeBytes != int64(len(outputBytes)) {
		t.Fatalf("Plugin output object receipt does not match uploaded bytes: receipt=%+v err=%v", receipt, err)
	}
	stored, err := store.Open(ctx, receipt.ObjectKey, nil)
	if err != nil {
		t.Fatalf("read sealed Plugin output: %v", err)
	}
	storedBytes, err := io.ReadAll(stored)
	stored.Close()
	if err != nil || !bytes.Equal(storedBytes, outputBytes) {
		t.Fatalf("sealed Plugin output bytes=%q err=%v", storedBytes, err)
	}
	contributionID := remotemcp.PluginContributionPrefix + installation.ID + ":mcp_dataset"
	callMCP := func(idempotencyKey string) ([]byte, int) {
		t.Helper()
		arguments, _ := json.Marshal(map[string]any{
			"asset_id": asset.Asset.ID.String(), "version_id": asset.Version.ID.String(), "idempotency_key": idempotencyKey,
		})
		authorizeBody, _ := json.Marshal(map[string]any{
			"tool_name": discovered.Tools[0].Name, "arguments": json.RawMessage(arguments),
		})
		authorizeRequest := newDaemonTokenRequest(http.MethodPost, "/api/daemon/tasks/"+taskID+"/plugin-mcp/"+contributionID+"/authorize", nil, scope.ws, "managed-plugin-test")
		authorizeRequest.Body = io.NopCloser(bytes.NewReader(authorizeBody))
		authorizeRequest.Header.Set("Content-Type", "application/json")
		authorizeRequest = withURLParams(authorizeRequest, "id", taskID, "contributionId", contributionID)
		authorizeResponse := httptest.NewRecorder()
		h.AuthorizePluginMCPTool(authorizeResponse, authorizeRequest)
		if authorizeResponse.Code != http.StatusOK {
			t.Fatalf("authorize managed MCP tool %q task=%q path=%q: status=%d body=%s", idempotencyKey, taskID, authorizeRequest.URL.Path, authorizeResponse.Code, authorizeResponse.Body.String())
		}
		var mcpInvocation struct {
			ManagedAsset plugincontract.ManagedAssetInvocation `json:"managed_asset"`
		}
		if err := json.Unmarshal(authorizeResponse.Body.Bytes(), &mcpInvocation); err != nil || mcpInvocation.ManagedAsset.Grant == nil {
			t.Fatalf("decode managed MCP grant: invocation=%+v err=%v", mcpInvocation, err)
		}
		grantMetadata, _ := json.Marshal(mcpInvocation.ManagedAsset.Grant)
		mcpRequestBody, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{
				"name": discovered.Tools[0].Name, "arguments": json.RawMessage(arguments),
				"_meta": map[string]json.RawMessage{plugincontract.ManagedAssetGrantMetadataKey: grantMetadata},
			},
		})
		mcpResponse, err := mcpServer.Client().Post(mcpServer.URL, "application/json", bytes.NewReader(mcpRequestBody))
		if err != nil {
			t.Fatalf("call managed Remote MCP tool %q: %v", idempotencyKey, err)
		}
		defer mcpResponse.Body.Close()
		mcpResponseBody, err := io.ReadAll(mcpResponse.Body)
		if err != nil {
			t.Fatalf("read managed Remote MCP response %q: %v", idempotencyKey, err)
		}
		return mcpResponseBody, mcpResponse.StatusCode
	}
	if _, err := testPool.Exec(ctx, `INSERT INTO member (workspace_id, user_id, role)
		VALUES ($1, $2, 'member') ON CONFLICT (workspace_id, user_id) DO NOTHING`, scope.ws, scope.member); err != nil {
		t.Fatalf("restore originating workspace member before MCP execution: %v", err)
	}
	mcpResponseBody, mcpStatus := callMCP("mcp-round-trip")
	if _, err := testPool.Exec(ctx, `INSERT INTO member (workspace_id, user_id, role)
		VALUES ($1, $2, 'member') ON CONFLICT (workspace_id, user_id) DO NOTHING`, scope.ws, scope.member); err != nil {
		t.Fatalf("restore originating workspace member after MCP execution: %v", err)
	}
	if mcpStatus != http.StatusOK || !bytes.Contains(mcpResponseBody, []byte("mcp dataset finished")) {
		t.Fatalf("MCP transfer did not complete after its originating member left: status=%d body=%s", mcpStatus, mcpResponseBody)
	}
	if mcpResult.OutputVersionID == "" || mcpResult.OutputSHA256 == "" {
		t.Fatalf("managed MCP execution did not record its output: %+v", mcpResult)
	}
	mcpOutputVersionID, err := util.ParseUUID(mcpResult.OutputVersionID)
	if err != nil {
		t.Fatal(err)
	}
	mcpVersion, err := h.Queries.GetAssetVersion(ctx, db.GetAssetVersionParams{
		WorkspaceID: parseUUID(scope.ws), AssetID: asset.Asset.ID, ID: mcpOutputVersionID,
	})
	if err != nil || mcpVersion.VerificationStatus != "verified" || !mcpVersion.ManifestDigest.Valid {
		t.Fatalf("MCP output version is not verified: version=%+v err=%v", mcpVersion, err)
	}
	mcpFiles, err := h.Queries.ListAssetFiles(ctx, db.ListAssetFilesParams{
		WorkspaceID: parseUUID(scope.ws), AssetID: asset.Asset.ID, VersionID: mcpOutputVersionID, PageLimit: 10,
	})
	if err != nil || len(mcpFiles) != 1 || !mcpFiles[0].Sha256.Valid || mcpFiles[0].Sha256.String != mcpResult.OutputSHA256 {
		t.Fatalf("MCP output manifest does not match uploaded file: files=%+v err=%v", mcpFiles, err)
	}
	mcpReceipt, err := h.Queries.GetActiveAssetObjectReceipt(ctx, db.GetActiveAssetObjectReceiptParams{
		WorkspaceID: parseUUID(scope.ws), AssetID: asset.Asset.ID, VersionID: mcpOutputVersionID, FileID: mcpFiles[0].ID,
	})
	if err != nil || mcpReceipt.Sha256 != mcpResult.OutputSHA256 {
		t.Fatalf("MCP output receipt does not match uploaded bytes: receipt=%+v err=%v", mcpReceipt, err)
	}
	mcpStored, err := store.Open(ctx, mcpReceipt.ObjectKey, nil)
	if err != nil {
		t.Fatalf("read sealed MCP output: %v", err)
	}
	mcpStoredBytes, err := io.ReadAll(mcpStored)
	mcpStored.Close()
	if err != nil || string(mcpStoredBytes) != "mcp normalized dataset" {
		t.Fatalf("sealed MCP output bytes=%q err=%v", mcpStoredBytes, err)
	}
	mcpCancelResponse, mcpCancelStatus := callMCP("mcp-cancel")
	if mcpCancelStatus != http.StatusOK || !bytes.Contains(mcpCancelResponse, []byte("mcp cancelled")) || !mcpResult.CancellationRejected {
		t.Fatalf("MCP cancellation did not revoke transfer access: status=%d rejected=%v body=%s", mcpCancelStatus, mcpResult.CancellationRejected, mcpCancelResponse)
	}
	mcpRevokeResponse, mcpRevokeStatus := callMCP("mcp-revoke")
	if mcpRevokeStatus != http.StatusOK || !bytes.Contains(mcpRevokeResponse, []byte("mcp revoked")) || !mcpResult.RevocationRejected {
		t.Fatalf("MCP capability revocation did not revoke transfer access: status=%d rejected=%v body=%s", mcpRevokeStatus, mcpResult.RevocationRejected, mcpRevokeResponse)
	}
	invoke("plugin-cancel")
	if !cancellationRejected {
		t.Fatal("the grant remained usable after cancelling the Plugin operation")
	}
	invoke("plugin-revoke")
	if !revocationRejected {
		t.Fatal("the grant remained usable after revoking the agent capability")
	}
}

func registerTestPluginDataOperationRoutes(router chi.Router, h *Handler) {
	router.Route("/dataset-runs/{workspaceId}/{runId}", func(router chi.Router) {
		router.Get("/", h.GetPluginDataOperation)
		router.Get("/source", h.GetPluginDataOperationSource)
		router.Get("/source/files/{fileId}", h.GetPluginDataOperationSourceFile)
		router.Post("/outputs", h.DeclarePluginDataOperationOutput)
		router.Post("/outputs/{fileId}", h.ReservePluginDataOperationOutputUpload)
		router.Post("/uploads/{uploadId}/start", h.StartPluginDataOperationUpload)
		router.Put("/uploads/{uploadId}/parts/{partNumber}", h.PutPluginDataOperationUploadPart)
		router.Post("/uploads/{uploadId}/complete", h.CompletePluginDataOperationUpload)
		router.Post("/finish", h.FinishPluginDataOperation)
		router.Post("/cancel", h.CancelPluginDataOperation)
	})
}

func managedAssetMCPServer(t *testing.T, executionResult *struct {
	OutputVersionID         string
	OutputSHA256            string
	CancellationRejected    bool
	RevocationRejected      bool
	RevokeCapability        func() bool
	RemoveOriginatingMember func(context.Context) error
}) *httptest.Server {
	t.Helper()
	metadata := json.RawMessage(`[{"mode":"sync","result":"dataset","arguments":{"asset_id":"asset_id","version_id":"version_id","idempotency_key":"idempotency_key"}}]`)
	schema := json.RawMessage(`{"type":"object","properties":{"asset_id":{"type":"string"},"version_id":{"type":"string"},"idempotency_key":{"type":"string"}},"required":["asset_id","version_id","idempotency_key"]}`)
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		writeResult := func(result any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
		}
		switch request.Method {
		case "initialize":
			writeResult(map[string]any{
				"protocolVersion": "2025-03-26", "capabilities": map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]string{"name": "managed-dataset-fixture", "version": "1.0.0"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeResult(map[string]any{"tools": []any{map[string]any{
				"name": "inspect_dataset", "description": "Read and inspect an authorized dataset.",
				"inputSchema": schema,
				"_meta":       map[string]json.RawMessage{plugincontract.ManagedAssetMCPMetadataKey: metadata},
			}}})
		case "tools/call":
			var params struct {
				Name      string `json:"name"`
				Arguments struct {
					IdempotencyKey string `json:"idempotency_key"`
				} `json:"arguments"`
				Metadata map[string]json.RawMessage `json:"_meta"`
			}
			if err := json.Unmarshal(request.Params, &params); err != nil || params.Name != "inspect_dataset" {
				http.Error(w, "invalid managed tool call", http.StatusBadRequest)
				return
			}
			var grant plugincontract.ManagedAssetGrant
			if err := json.Unmarshal(params.Metadata[plugincontract.ManagedAssetGrantMetadataKey], &grant); err != nil || grant.Token == "" {
				http.Error(w, "managed grant missing", http.StatusBadRequest)
				return
			}
			client := &http.Client{}
			call := func(method, path string, body io.Reader) (*http.Response, error) {
				apiRequest, err := http.NewRequestWithContext(r.Context(), method, grant.URL+path, body)
				if err != nil {
					return nil, err
				}
				apiRequest.Header.Set("Authorization", "Bearer "+grant.Token)
				return client.Do(apiRequest)
			}
			if params.Arguments.IdempotencyKey == "mcp-cancel" {
				stateResponse, err := call(http.MethodGet, "/", nil)
				if err != nil {
					http.Error(w, "operation state request failed", http.StatusBadGateway)
					return
				}
				var state plugincontract.ManagedAssetRun
				stateBody, readErr := io.ReadAll(stateResponse.Body)
				if stateResponse.StatusCode != http.StatusOK || readErr != nil || json.Unmarshal(stateBody, &state) != nil {
					stateResponse.Body.Close()
					http.Error(w, fmt.Sprintf("operation state unavailable: status=%d body=%s", stateResponse.StatusCode, stateBody), http.StatusForbidden)
					return
				}
				stateResponse.Body.Close()
				cancelBody, _ := json.Marshal(map[string]int64{"expected_revision": state.Revision})
				cancelResponse, err := call(http.MethodPost, "/cancel", bytes.NewReader(cancelBody))
				if err != nil || cancelResponse.StatusCode != http.StatusOK {
					if cancelResponse != nil {
						cancelResponse.Body.Close()
					}
					http.Error(w, "operation cancellation failed", http.StatusConflict)
					return
				}
				cancelResponse.Body.Close()
				denied, err := call(http.MethodGet, "/source", nil)
				if err != nil {
					http.Error(w, "source request failed", http.StatusBadGateway)
					return
				}
				executionResult.CancellationRejected = denied.StatusCode == http.StatusForbidden
				denied.Body.Close()
				writeResult(map[string]any{"content": []any{map[string]string{"type": "text", "text": "mcp cancelled"}}})
				return
			}
			if params.Arguments.IdempotencyKey == "mcp-revoke" {
				if executionResult.RevokeCapability == nil || !executionResult.RevokeCapability() {
					http.Error(w, "capability revocation failed", http.StatusConflict)
					return
				}
				denied, err := call(http.MethodGet, "/source", nil)
				if err != nil {
					http.Error(w, "source request failed", http.StatusBadGateway)
					return
				}
				executionResult.RevocationRejected = denied.StatusCode == http.StatusForbidden
				denied.Body.Close()
				writeResult(map[string]any{"content": []any{map[string]string{"type": "text", "text": "mcp revoked"}}})
				return
			}
			if params.Arguments.IdempotencyKey == "mcp-round-trip" {
				if executionResult.RemoveOriginatingMember == nil || executionResult.RemoveOriginatingMember(r.Context()) != nil {
					http.Error(w, "remove originating member failed", http.StatusInternalServerError)
					return
				}
			}
			sourceResponse, err := call(http.MethodGet, "/source", nil)
			if err != nil {
				http.Error(w, "source request failed", http.StatusBadGateway)
				return
			}
			var source struct {
				Files []struct {
					ID string `json:"id"`
				} `json:"files"`
			}
			if sourceResponse.StatusCode != http.StatusOK || json.NewDecoder(sourceResponse.Body).Decode(&source) != nil || len(source.Files) != 1 {
				sourceResponse.Body.Close()
				http.Error(w, "source manifest denied", http.StatusForbidden)
				return
			}
			sourceResponse.Body.Close()
			fileResponse, err := call(http.MethodGet, "/source/files/"+source.Files[0].ID, nil)
			if err != nil {
				http.Error(w, "source file request failed", http.StatusBadGateway)
				return
			}
			fileBytes, fileErr := io.ReadAll(fileResponse.Body)
			fileResponse.Body.Close()
			if fileResponse.StatusCode != http.StatusOK || fileErr != nil || string(fileBytes) != "source dataset" {
				http.Error(w, "source file denied", http.StatusForbidden)
				return
			}
			outputBytes := []byte("mcp normalized dataset")
			outputDigest := sha256.Sum256(outputBytes)
			outputSHA := hex.EncodeToString(outputDigest[:])
			files, _ := json.Marshal(map[string]any{"files": []service.AssetFileInput{{
				RelativePath: "mcp-normalized.txt", Role: "data", ContentType: "text/plain",
				SizeBytes: int64Pointer(int64(len(outputBytes))), SHA256: outputSHA,
			}}})
			declareResponse, err := call(http.MethodPost, "/outputs", bytes.NewReader(files))
			if err != nil {
				http.Error(w, "output declaration failed", http.StatusBadGateway)
				return
			}
			var output service.PluginDataOperationOutput
			if declareResponse.StatusCode != http.StatusOK || json.NewDecoder(declareResponse.Body).Decode(&output) != nil || len(output.Files) != 1 {
				declareResponse.Body.Close()
				http.Error(w, "output declaration denied", http.StatusForbidden)
				return
			}
			declareResponse.Body.Close()
			reserveBody, _ := json.Marshal(service.AssetUploadInput{
				ClientToken: "9c9271e0-50f9-4e3e-94cf-b0919feac13b", Revision: output.Revision, FileID: output.Files[0].ID,
			})
			reserveResponse, err := call(http.MethodPost, "/outputs/"+output.Files[0].ID, bytes.NewReader(reserveBody))
			if err != nil {
				http.Error(w, "output reservation failed", http.StatusBadGateway)
				return
			}
			var upload struct {
				ID string `json:"id"`
			}
			if reserveResponse.StatusCode != http.StatusAccepted || json.NewDecoder(reserveResponse.Body).Decode(&upload) != nil || upload.ID == "" {
				reserveResponse.Body.Close()
				http.Error(w, "output reservation denied", http.StatusForbidden)
				return
			}
			reserveResponse.Body.Close()
			startResponse, err := call(http.MethodPost, "/uploads/"+upload.ID+"/start", strings.NewReader("{}"))
			if err != nil || startResponse.StatusCode != http.StatusOK {
				if startResponse != nil {
					startResponse.Body.Close()
				}
				http.Error(w, "output upload start denied", http.StatusForbidden)
				return
			}
			startResponse.Body.Close()
			partRequest, _ := http.NewRequestWithContext(r.Context(), http.MethodPut, grant.URL+"/uploads/"+upload.ID+"/parts/1", bytes.NewReader(outputBytes))
			partRequest.Header.Set("Authorization", "Bearer "+grant.Token)
			partRequest.Header.Set("Content-Type", "application/octet-stream")
			partRequest.Header.Set("X-Asset-Part-SHA256", outputSHA)
			partResponse, err := client.Do(partRequest)
			if err != nil || partResponse.StatusCode != http.StatusNoContent {
				if partResponse != nil {
					partResponse.Body.Close()
				}
				http.Error(w, "output part upload denied", http.StatusForbidden)
				return
			}
			partResponse.Body.Close()
			completeResponse, err := call(http.MethodPost, "/uploads/"+upload.ID+"/complete", strings.NewReader("{}"))
			if err != nil || completeResponse.StatusCode != http.StatusOK {
				if completeResponse != nil {
					completeResponse.Body.Close()
				}
				http.Error(w, "output upload completion denied", http.StatusForbidden)
				return
			}
			completeResponse.Body.Close()
			finishResponse, err := call(http.MethodPost, "/finish", strings.NewReader(`{"summary":"mcp dataset finished"}`))
			if err != nil {
				http.Error(w, "finish request failed", http.StatusBadGateway)
				return
			}
			var finished plugincontract.ManagedAssetRun
			if finishResponse.StatusCode != http.StatusOK || json.NewDecoder(finishResponse.Body).Decode(&finished) != nil || finished.Status != "succeeded" {
				finishResponse.Body.Close()
				http.Error(w, "operation did not finish", http.StatusConflict)
				return
			}
			finishResponse.Body.Close()
			executionResult.OutputVersionID = finished.OutputVersionID
			executionResult.OutputSHA256 = outputSHA
			writeResult(map[string]any{"content": []any{map[string]string{"type": "text", "text": "mcp dataset finished"}}})
		default:
			http.Error(w, "unsupported MCP method", http.StatusBadRequest)
		}
	}))
}

func int64Pointer(value int64) *int64 { return &value }

func dbListAssetFilesParams(workspaceID string, asset service.AssetRecord) db.ListAssetFilesParams {
	return db.ListAssetFilesParams{WorkspaceID: parseUUID(workspaceID), AssetID: asset.Asset.ID, VersionID: asset.Version.ID, PageLimit: 1}
}
