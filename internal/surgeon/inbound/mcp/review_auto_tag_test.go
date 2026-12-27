package mcp_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JLugagne/go-surgeon/internal/surgeon/app/commands"
	"github.com/JLugagne/go-surgeon/internal/surgeon/domain/service"
	surgeonmcp "github.com/JLugagne/go-surgeon/internal/surgeon/inbound/mcp"
	"github.com/JLugagne/go-surgeon/internal/surgeon/outbound/filesystem"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupRealCommandsTest(t *testing.T, commands service.SurgeonCommands) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	server := surgeonmcp.NewServer(commands, &mockQueries{}, "test-version")
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, serverTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ss.Close()) })
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	cs, err := client.Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cs.Close()) })
	return cs
}

func TestReview_MCPPatchStructAutoTagBulkAtomic(t *testing.T) {
	dir := t.TempDir()
	aPath := filepath.Join(dir, "a.go")
	bPath := filepath.Join(dir, "b.go")
	require.NoError(t, os.WriteFile(aPath, []byte("package p\n\ntype A struct {\n\tID int\n}\n"), 0o644))
	require.NoError(t, os.WriteFile(bPath, []byte("package p\n\ntype B struct {\n\tName string\n}\n"), 0o644))

	h := commands.NewExecutePlanHandler(filesystem.NewFileSystem())
	cs := setupRealCommandsTest(t, h)

	result := callTool(t, cs, "patch", map[string]any{
		"target": "struct",
		"items": []map[string]any{
			{
				"file":       aPath,
				"identifier": "A",
				"patches":    []map[string]any{{"op": "auto_tag", "format": "json"}},
			},
			{
				"file":       bPath,
				"identifier": "B",
				"patches":    []map[string]any{{"op": "auto_tag", "format": "json"}},
			},
		},
	})
	require.False(t, result.IsError, resultText(t, result))
	aBytes, err := os.ReadFile(aPath)
	require.NoError(t, err)
	bBytes, err := os.ReadFile(bPath)
	require.NoError(t, err)
	assert.Contains(t, string(aBytes), `json:"id"`)
	assert.Contains(t, string(bBytes), `json:"name"`)

	// Failure in the second item must roll back the first item as well.
	require.NoError(t, os.WriteFile(aPath, []byte("package p\n\ntype A struct {\n\tID int\n}\n"), 0o644))
	originalA, err := os.ReadFile(aPath)
	require.NoError(t, err)
	result = callTool(t, cs, "patch", map[string]any{
		"target": "struct",
		"items": []map[string]any{
			{
				"file":       aPath,
				"identifier": "A",
				"patches":    []map[string]any{{"op": "auto_tag", "format": "json"}},
			},
			{
				"file":       bPath,
				"identifier": "DoesNotExist",
				"patches":    []map[string]any{{"op": "auto_tag", "format": "json"}},
			},
		},
	})
	assert.True(t, result.IsError)
	assert.Contains(t, strings.ToLower(resultText(t, result)), "not found")
	afterA, err := os.ReadFile(aPath)
	require.NoError(t, err)
	assert.Equal(t, string(originalA), string(afterA), "failed bulk auto_tag must not leave earlier file tagged")
}
