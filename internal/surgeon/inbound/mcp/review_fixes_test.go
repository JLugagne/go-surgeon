package mcp_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/JLugagne/go-surgeon/internal/surgeon/domain"
	surgeonmcp "github.com/JLugagne/go-surgeon/internal/surgeon/inbound/mcp"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUpdate_RejectsMissingIdentifier verifies that update refuses non-file
// targets without an identifier instead of silently appending a duplicate.
func TestUpdate_RejectsMissingIdentifier(t *testing.T) {
	cases := []struct {
		name    string
		object  string
		content string
	}{
		{"explicit func", "func", "func Foo() error { return nil }"},
		{"explicit struct", "struct", "type Point struct { X int }"},
		{"auto func", "", "func Foo() error { return nil }"},
		{"auto struct", "auto", "type Point struct { X int }"},
		{"auto interface", "", "type Repo interface { Get(id string) error }"},
		{"auto decl", "", "type UserID string"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			commands := &mockCommands{executePlanFn: func(_ context.Context, _ domain.Plan) (domain.PlanResult, error) {
				called = true
				return domain.PlanResult{}, nil
			}}
			cs := setupTest(t, commands, &mockQueries{})

			args := map[string]any{
				"file":    "book.go",
				"content": tc.content,
			}
			if tc.object != "" {
				args["object"] = tc.object
			}
			result := callTool(t, cs, "update", args)
			require.True(t, result.IsError, "expected error, got: %s", resultText(t, result))
			assert.Contains(t, resultText(t, result), "identifier")
			assert.Equal(t, "INVALID_ARGUMENT", structuredErrorCode(t, result))
			assert.False(t, called, "invalid update must never reach ExecutePlan")
		})
	}
}

func TestUpdate_FileWithoutIdentifierAllowed(t *testing.T) {
	called := false
	commands := &mockCommands{executePlanFn: func(_ context.Context, plan domain.Plan) (domain.PlanResult, error) {
		called = true
		require.Len(t, plan.Actions, 1)
		assert.Equal(t, domain.ActionTypeReplaceFile, plan.Actions[0].Action)
		return domain.PlanResult{FilesModified: 1}, nil
	}}
	cs := setupTest(t, commands, &mockQueries{})

	result := callTool(t, cs, "update", map[string]any{
		"file":    "book.go",
		"content": "package book\n\nfunc A() {}\n",
	})
	require.False(t, result.IsError, resultText(t, result))
	assert.True(t, called)
}

func TestDelete_RejectsMissingIdentifierForSymbolTargets(t *testing.T) {
	for _, object := range []string{"func", "struct"} {
		t.Run(object, func(t *testing.T) {
			called := false
			commands := &mockCommands{executePlanFn: func(_ context.Context, _ domain.Plan) (domain.PlanResult, error) {
				called = true
				return domain.PlanResult{}, nil
			}}
			cs := setupTest(t, commands, &mockQueries{})

			result := callTool(t, cs, "delete", map[string]any{
				"object": object,
				"file":   "book.go",
			})
			require.True(t, result.IsError)
			assert.Contains(t, resultText(t, result), "identifier")
			assert.Equal(t, "INVALID_ARGUMENT", structuredErrorCode(t, result))
			assert.False(t, called)
		})
	}
}

func TestInterface_UpdateAndDeleteRequireIdentifier(t *testing.T) {
	cases := []struct {
		name string
		args map[string]any
	}{
		{"update missing identifier", map[string]any{
			"action":  "update",
			"file":    "repo.go",
			"content": "type Repository interface { Get(id string) error }",
		}},
		{"delete missing identifier", map[string]any{
			"action": "delete",
			"file":   "repo.go",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs := setupTest(t, &mockCommands{}, &mockQueries{})
			result := callTool(t, cs, "interface", tc.args)
			require.True(t, result.IsError)
			assert.Contains(t, resultText(t, result), "identifier")
			assert.Equal(t, "INVALID_ARGUMENT", structuredErrorCode(t, result))
		})
	}
}

func TestInterface_RejectsOneSidedMockPair(t *testing.T) {
	cases := []struct {
		name string
		args map[string]any
	}{
		{"add mock_file only", map[string]any{
			"action":    "add",
			"file":      "repo.go",
			"content":   "type Repository interface { Get(id string) error }",
			"mock_file": "mock_repo.go",
		}},
		{"add mock_name only", map[string]any{
			"action":    "add",
			"file":      "repo.go",
			"content":   "type Repository interface { Get(id string) error }",
			"mock_name": "MockRepository",
		}},
		{"update mock_file only", map[string]any{
			"action":     "update",
			"file":       "repo.go",
			"identifier": "Repository",
			"content":    "type Repository interface { Get(id string) error }",
			"mock_file":  "mock_repo.go",
		}},
		{"update mock_name only", map[string]any{
			"action":     "update",
			"file":       "repo.go",
			"identifier": "Repository",
			"content":    "type Repository interface { Get(id string) error }",
			"mock_name":  "MockRepository",
		}},
		{"delete mock_file only", map[string]any{
			"action":     "delete",
			"file":       "repo.go",
			"identifier": "Repository",
			"mock_file":  "mock_repo.go",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			commands := &mockCommands{
				addInterfaceFn: func(_ context.Context, _ domain.InterfaceActionRequest) (string, []string, error) {
					called = true
					return "", nil, nil
				},
				updateInterfaceFn: func(_ context.Context, _ domain.InterfaceActionRequest) (string, []string, error) {
					called = true
					return "", nil, nil
				},
				deleteInterfaceFn: func(_ context.Context, _ domain.InterfaceActionRequest) (string, []string, error) {
					called = true
					return "", nil, nil
				},
			}
			cs := setupTest(t, commands, &mockQueries{})
			result := callTool(t, cs, "interface", tc.args)
			require.True(t, result.IsError)
			assert.Contains(t, resultText(t, result), "mock_file and mock_name")
			assert.Equal(t, "INVALID_ARGUMENT", structuredErrorCode(t, result))
			assert.False(t, called)
		})
	}
}

func TestInterface_ValidatesMockFileExtension(t *testing.T) {
	cases := []struct {
		name string
		args map[string]any
	}{
		{"add", map[string]any{
			"action":    "add",
			"file":      "repo.go",
			"content":   "type Repository interface { Get(id string) error }",
			"mock_file": "mock_repo.txt",
			"mock_name": "MockRepository",
		}},
		{"update", map[string]any{
			"action":     "update",
			"file":       "repo.go",
			"identifier": "Repository",
			"content":    "type Repository interface { Get(id string) error }",
			"mock_file":  "mock_repo.txt",
			"mock_name":  "MockRepository",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs := setupTest(t, &mockCommands{}, &mockQueries{})
			result := callTool(t, cs, "interface", tc.args)
			require.True(t, result.IsError)
			assert.Contains(t, resultText(t, result), "not a Go file")
			assert.Equal(t, "INVALID_ARGUMENT", structuredErrorCode(t, result))
		})
	}
}

func repeatedQueries(n int) []map[string]any {
	queries := make([]map[string]any, n)
	for i := range queries {
		queries[i] = map[string]any{"op": "symbol", "query": "Foo"}
	}
	return queries
}

func TestValidationErrorsUseInvalidArgumentCode(t *testing.T) {
	cases := []struct {
		name   string
		tool   string
		args   map[string]any
		substr string
	}{
		{"symbol missing query", "symbol", map[string]any{}, "one of query"},
		{"symbol query and pattern", "symbol", map[string]any{"query": "Foo", "pattern": "Bar"}, "mutually exclusive"},
		{"read missing file", "read", map[string]any{"file": ""}, "file is required"},
		{"find_definition missing name", "find_definition", map[string]any{"name": ""}, "name is required"},
		{"find_references missing name", "find_references", map[string]any{"name": ""}, "name is required"},
		{"rename missing name", "rename_symbol", map[string]any{"name": "", "new_name": "Bar"}, "name is required"},
		{"rename missing new_name", "rename_symbol", map[string]any{"name": "Foo", "new_name": ""}, "new_name is required"},
		{"batch_query empty", "batch_query", map[string]any{"queries": []map[string]any{}}, "queries is required"},
		{"batch_query too many", "batch_query", map[string]any{"queries": repeatedQueries(11)}, "too many sub-queries"},
		{"scaffold missing kind", "scaffold", map[string]any{"kind": "", "file": "f.go"}, "kind is required"},
		{"scaffold unknown kind", "scaffold", map[string]any{"kind": "bogus", "file": "f.go"}, "unknown kind"},
		{"scaffold interface_from_type missing identifier", "scaffold", map[string]any{"kind": "interface_from_type", "file": "f.go", "target": "I"}, "identifier"},
		{"create invalid object", "create", map[string]any{"object": "bogus", "file": "f.go", "content": "func Foo() {}"}, "invalid object"},
		{"delete invalid file", "delete", map[string]any{"object": "func", "file": "f.txt", "identifier": "Foo"}, "not a Go file"},
		{"update ambiguous auto content", "update", map[string]any{"file": "f.go", "identifier": "Foo", "content": "not go {{{"}, "not parseable"},
		{"interface unknown action", "interface", map[string]any{"action": "bogus", "file": "repo.go"}, "unknown action"},
		{"execute_plan invalid file", "execute_plan", map[string]any{
			"actions": []map[string]any{{"action": "add_func", "file": "book.txt", "content": "func Foo() {}"}},
		}, "not a Go file"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs := setupTest(t, &mockCommands{}, &mockQueries{})
			result := callTool(t, cs, tc.tool, tc.args)
			require.True(t, result.IsError, "expected error, got: %s", resultText(t, result))
			assert.Contains(t, resultText(t, result), tc.substr)
			assert.Equal(t, "INVALID_ARGUMENT", structuredErrorCode(t, result))
		})
	}
}

func TestSymbol_ContextFileOutlineWithoutBody(t *testing.T) {
	var gotQuery domain.SymbolQuery
	queries := &mockQueries{
		findSymbolsFn: func(_ context.Context, query domain.SymbolQuery, _ string) ([]domain.SymbolResult, error) {
			gotQuery = query
			return []domain.SymbolResult{{
				Name:      "Foo",
				File:      "book.go",
				LineStart: 3,
				LineEnd:   5,
				Signature: "func Foo() {}",
				Code:      "func Foo() {}",
				FileOutline: []domain.OutlineEntry{
					{Kind: "func", Name: "Foo", Signature: "func Foo()", LineStart: 3, LineEnd: 5},
					{Kind: "func", Name: "Bar", Signature: "func Bar()", LineStart: 7, LineEnd: 9},
				},
			}}, nil
		},
	}
	cs := setupTest(t, &mockCommands{}, queries)

	result := callTool(t, cs, "symbol", map[string]any{
		"query":   "Foo",
		"context": "file",
	})
	require.False(t, result.IsError, resultText(t, result))
	assert.Equal(t, "file", gotQuery.Context)
	text := resultText(t, result)
	assert.Contains(t, text, "File outline:")
	assert.Contains(t, text, "L7-9 (func) Bar: func Bar()")
	assert.NotContains(t, text, "Code (line numbers")
}

func TestToolSchemasMatchSupportedActions(t *testing.T) {
	cs := setupTest(t, &mockCommands{}, &mockQueries{})
	list, err := cs.ListTools(context.Background(), nil)
	require.NoError(t, err)

	byName := map[string]*mcp.Tool{}
	for _, tool := range list.Tools {
		byName[tool.Name] = tool
	}

	propertyDescription := func(toolName string, path ...string) string {
		t.Helper()
		tool, ok := byName[toolName]
		require.True(t, ok, "missing tool %q", toolName)
		raw, err := json.Marshal(tool.InputSchema)
		require.NoError(t, err)
		var root map[string]any
		require.NoError(t, json.Unmarshal(raw, &root))
		cur := root
		for _, key := range path {
			next, ok := cur[key].(map[string]any)
			require.True(t, ok, "path %v missing %q in %s schema: %v", path, key, toolName, root)
			cur = next
		}
		desc, _ := cur["description"].(string)
		return desc
	}

	executePlanDesc := byName["execute_plan"].Description
	assert.True(t, strings.Contains(executePlanDesc, "delete_file"), executePlanDesc)
	assert.True(t, strings.Contains(executePlanDesc, "update_decl"), executePlanDesc)
	actionDesc := propertyDescription("execute_plan", "properties", "actions", "items", "properties", "action")
	assert.Contains(t, actionDesc, "delete_file")
	assert.Contains(t, actionDesc, "update_decl")

	createObjectDesc := propertyDescription("create", "properties", "object")
	assert.Contains(t, createObjectDesc, "auto")
	deleteObjectDesc := propertyDescription("delete", "properties", "object")
	assert.Contains(t, deleteObjectDesc, "file")
}

func TestServerReportsConfiguredVersion(t *testing.T) {
	ctx := context.Background()
	server := surgeonmcp.NewServer(&mockCommands{}, &mockQueries{}, "v9.9.9")
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, serverTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ss.Close()) })
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	cs, err := client.Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cs.Close()) })

	ir := cs.InitializeResult()
	require.NotNil(t, ir)
	require.NotNil(t, ir.ServerInfo)
	assert.Equal(t, "v9.9.9", ir.ServerInfo.Version)
}
