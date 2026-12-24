package handler

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/multica-ai/multica/server/pkg/plugincontract"
	"github.com/multica-ai/multica/server/pkg/remotemcp"
)

func TestManagedAssetToolDependencies(t *testing.T) {
	tests := []struct {
		name string
		hook plugincontract.Hook
		want []string
	}{
		{
			name: "async run needs the status tool",
			hook: plugincontract.Hook{ManagedAssets: []plugincontract.ManagedAssetTool{{Mode: plugincontract.ManagedAssetAsync}}},
			want: []string{"multica_get_data_operation"},
		},
		{
			name: "sync run has no polling dependency",
			hook: plugincontract.Hook{ManagedAssets: []plugincontract.ManagedAssetTool{{Mode: plugincontract.ManagedAssetSync}}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := managedAssetToolDependencies(test.hook); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("dependencies = %v, want %v", got, test.want)
			}
		})
	}
}

func TestManagedAssetCapabilityCatalogContract(t *testing.T) {
	declaration := plugincontract.ManagedAssetTool{
		Mode: plugincontract.ManagedAssetAsync, Result: plugincontract.ManagedAssetDataset,
		Arguments: plugincontract.ManagedAssetArguments{
			AssetID: "asset", VersionID: "version", FileIDs: "files", IdempotencyKey: "request",
		},
	}
	hookAssets, hookScopes := managedAssetToolContract([]plugincontract.ManagedAssetTool{declaration})
	if !reflect.DeepEqual(hookAssets, []plugincontract.ManagedAssetTool{declaration}) {
		t.Fatalf("HTTP managed asset contract = %#v, want %#v", hookAssets, declaration)
	}
	if !reflect.DeepEqual(hookScopes, []string{plugincontract.ScopeDatasetRead, plugincontract.ScopeDatasetOutput}) {
		t.Fatalf("HTTP required scopes = %v", hookScopes)
	}
	if got := managedAssetToolDependencies(plugincontract.Hook{ManagedAssets: hookAssets}); !reflect.DeepEqual(got, []string{"multica_get_data_operation"}) {
		t.Fatalf("HTTP dependencies = %v", got)
	}

	declaration.Tool = "transform"
	metadata, err := json.Marshal([]plugincontract.ManagedAssetTool{declaration})
	if err != nil {
		t.Fatal(err)
	}
	remoteAssets, remoteScopes := remoteManagedAssetToolContract(remotemcp.Tool{Name: "transform", ManagedAssets: metadata})
	if !reflect.DeepEqual(remoteAssets, []plugincontract.ManagedAssetTool{declaration}) {
		t.Fatalf("MCP managed asset contract = %#v, want %#v", remoteAssets, declaration)
	}
	if !reflect.DeepEqual(remoteScopes, hookScopes) {
		t.Fatalf("MCP required scopes = %v, want %v", remoteScopes, hookScopes)
	}
	if got := managedAssetToolDependenciesFromRemote(remotemcp.Tool{Name: "transform", ManagedAssets: metadata}); !reflect.DeepEqual(got, []string{"multica_get_data_operation"}) {
		t.Fatalf("MCP dependencies = %v", got)
	}
}
