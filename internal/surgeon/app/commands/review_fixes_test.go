package commands_test

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JLugagne/go-surgeon/internal/surgeon/app/commands"
	"github.com/JLugagne/go-surgeon/internal/surgeon/domain"
	repofs "github.com/JLugagne/go-surgeon/internal/surgeon/domain/repositories/filesystem"
	"github.com/JLugagne/go-surgeon/internal/surgeon/outbound/filesystem"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func parseMethodDecl(t *testing.T, src, name string) (*ast.FuncDecl, *token.FileSet, []byte) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "generated.go", []byte(src), parser.ParseComments)
	require.NoError(t, err, "generated source must parse:\n%s", src)
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Name.Name == name {
			return fn, fset, []byte(src)
		}
	}
	t.Fatalf("method %s not found in:\n%s", name, src)
	return nil, nil, nil
}

func methodParamNames(fn *ast.FuncDecl) []string {
	var names []string
	if fn.Type.Params == nil {
		return names
	}
	for _, field := range fn.Type.Params.List {
		for _, n := range field.Names {
			names = append(names, n.Name)
		}
	}
	return names
}

func methodReceiverName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 || len(fn.Recv.List[0].Names) == 0 {
		return ""
	}
	return fn.Recv.List[0].Names[0].Name
}

func methodCallArgNames(t *testing.T, fn *ast.FuncDecl) []string {
	t.Helper()
	var args []string
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || !strings.HasSuffix(sel.Sel.Name, "Func") {
			return true
		}
		for _, arg := range call.Args {
			id, ok := arg.(*ast.Ident)
			if !ok {
				return false
			}
			args = append(args, id.Name)
		}
		return false
	})
	return args
}

func assertSanitizedMockMethod(t *testing.T, src, method string) {
	t.Helper()
	fn, _, _ := parseMethodDecl(t, src, method)
	params := methodParamNames(fn)
	recv := methodReceiverName(fn)
	require.NotEmpty(t, recv)
	seen := map[string]bool{}
	for _, p := range params {
		assert.NotEqual(t, "_", p, "blank identifier must be renamed in mock parameters")
		assert.False(t, seen[p], "duplicate parameter name %q", p)
		seen[p] = true
		assert.NotEqual(t, recv, p, "receiver %q collides with parameter", recv)
	}
	assert.Equal(t, params, methodCallArgNames(t, fn), "forwarded call args must match sanitized params")
}

func TestReview_PatchFunction_ToLinePastEndRejected(t *testing.T) {
	h, fs := newPatchHandler()
	original := "package p\n\nfunc F() {\n\ta := 1\n\tb := 2\n}\n"
	setFile(fs, "p.go", original)
	_, err := h.PatchFunction(context.Background(), domain.PatchFunctionRequest{
		FilePath:   "p.go",
		Identifier: "F",
		Patches: []domain.FunctionPatch{{
			Op:       domain.PatchOpReplace,
			FromLine: 4,
			ToLine:   99,
			Replace:  "c := 3",
		}},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "out of")
	assert.Equal(t, original, getFile(fs, "p.go"))
}

func TestReview_PatchFunction_LineModeUnknownOpAndBadOccurrence(t *testing.T) {
	t.Run("unknown op in line mode is rejected", func(t *testing.T) {
		h, fs := newPatchHandler()
		original := "package p\n\nfunc F() {\n\ta := 1\n}\n"
		setFile(fs, "p.go", original)
		_, err := h.PatchFunction(context.Background(), domain.PatchFunctionRequest{
			FilePath:   "p.go",
			Identifier: "F",
			Patches: []domain.FunctionPatch{{
				Op:      domain.PatchOp("bogus"),
				AtLine:  4,
				Replace: "b := 2",
			}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown op")
		assert.Equal(t, original, getFile(fs, "p.go"))
	})

	t.Run("occurrence below -1 is rejected", func(t *testing.T) {
		h, fs := newPatchHandler()
		original := "package p\n\nfunc F() string {\n\tx := \"x\"\n\ty := \"x\"\n\treturn x + y\n}\n"
		setFile(fs, "p.go", original)
		_, err := h.PatchFunction(context.Background(), domain.PatchFunctionRequest{
			FilePath:   "p.go",
			Identifier: "F",
			Patches: []domain.FunctionPatch{{
				Op:         domain.PatchOpReplace,
				Match:      `"x"`,
				Occurrence: -2,
				Replace:    `"y"`,
			}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "occurrence")
		assert.Equal(t, original, getFile(fs, "p.go"))
	})
}

func TestReview_PatchFunction_AutoLiftContextUsesShiftedOffset(t *testing.T) {
	h, fs := newPatchHandler()
	original := "package p\n\nfunc F() {\n\tsetup()\n\tif cond {\n\t\tbody()\n\t}\n}\n"
	setFile(fs, "p.go", original)
	replacement := "setup()\n" + strings.Repeat("\tstep()\n", 30)
	res, err := h.PatchFunction(context.Background(), domain.PatchFunctionRequest{
		FilePath:   "p.go",
		Identifier: "F",
		Patches: []domain.FunctionPatch{
			{Op: domain.PatchOpReplace, Match: "setup()", Replace: replacement},
			{Op: domain.PatchOpInsertBefore, Match: "body()", Code: "guard()"},
		},
	})
	require.NoError(t, err)
	require.Len(t, res.AutoLifts, 1)
	assert.Contains(t, res.AutoLifts[0].Context, "guard()", "auto-lift context must point at the shifted insertion location")
	assert.Contains(t, res.AutoLifts[0].Context, "if cond")
}

func TestReview_PatchFunction_ClosureSetSignatureWithBodyShift(t *testing.T) {
	h, fs := newPatchHandler()
	original := "package p\n\nfunc Parent() {\n\tfn := func(x int) {\n\t\ta := 1\n\t}\n\tfn(1)\n}\n"
	setFile(fs, "p.go", original)
	_, err := h.PatchFunction(context.Background(), domain.PatchFunctionRequest{
		FilePath:   "p.go",
		Identifier: "Parent>closure[0]",
		Patches: []domain.FunctionPatch{
			{Op: domain.PatchOpReplace, Match: "a := 1", Replace: "a := 1\n\t\tb := 2\n\t\tc := 3"},
			{Op: domain.PatchOpSetSignature, Params: "(x int, y string)"},
		},
	})
	require.NoError(t, err)
	got := getFile(fs, "p.go")
	assert.Contains(t, got, "func(x int, y string)")
	assert.Contains(t, got, "b := 2")
}

func TestReview_Rename_RejectsKeyword(t *testing.T) {
	dir := t.TempDir()
	writeRenameModule(t, dir)

	originalLib, err := os.ReadFile(filepath.Join(dir, "lib", "lib.go"))
	require.NoError(t, err)

	handler := commands.NewExecutePlanHandler(filesystem.NewFileSystem())
	runInDir(t, dir, func() {
		_, err := handler.Rename(context.Background(), domain.RenameRequest{
			Symbol:  domain.SymbolRef{Name: "Greeter"},
			NewName: "func",
			Dir:     ".",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "valid Go identifier")
	})

	after, err := os.ReadFile(filepath.Join(dir, "lib", "lib.go"))
	require.NoError(t, err)
	assert.Equal(t, string(originalLib), string(after))
}

func TestReview_MockFromSource_BlankAndReceiverCollidingParams(t *testing.T) {
	h, fs := newPatchHandler()
	src := `type Service interface {
	Handle(_ int, m string) error
}`
	setFile(fs, "repo.go", "package svc\n")
	_, err := h.MockFromSource(context.Background(), src, "MockService", "mock.go", "repo.go")
	require.NoError(t, err)
	assertSanitizedMockMethod(t, getFile(fs, "mock.go"), "Handle")
}

func TestReview_MockFromSource_EmbeddedInterfaceErrors(t *testing.T) {
	h, fs := newPatchHandler()
	src := `type ReadCloser interface {
	Reader
	Close() error
}`
	setFile(fs, "repo.go", "package svc\n")
	_, err := h.MockFromSource(context.Background(), src, "MockReadCloser", "mock.go", "repo.go")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "embedded")
	_, exists := fs.files["mock.go"]
	assert.False(t, exists, "no mock file may be written on failure")
}

func TestReview_MockFromTypes_BlankAndReceiverCollidingParams(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/mockmod\n\ngo 1.21\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "svc.go"), []byte(`package mockmod

type Service interface {
	Handle(_ int, m string) error
}
`), 0o644))
	mockDir := filepath.Join(dir, "mocks")
	require.NoError(t, os.MkdirAll(mockDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(mockDir, "base.go"), []byte("package mocks\n"), 0o644))
	mockFile := filepath.Join(mockDir, "mock.go")

	runInDir(t, dir, func() {
		t.Setenv("MCP_WORKTREE_ROOT", "")
		t.Setenv("GO_SURGEON_ROOT", dir)
		h := commands.NewExecutePlanHandler(filesystem.NewFileSystem())
		_, err := h.Mock(context.Background(), domain.MockRequest{
			Interface: "example.com/mockmod.Service",
			Receiver:  "MockService",
			FilePath:  mockFile,
		})
		require.NoError(t, err)
	})

	content, err := os.ReadFile(mockFile)
	require.NoError(t, err)
	assertSanitizedMockMethod(t, string(content), "Handle")
}

func TestReview_Implement_RejectsWrongTypesAndVariadic(t *testing.T) {
	t.Run("same counts but wrong result type conflicts", func(t *testing.T) {
		fs := &mockFS{files: map[string][]byte{
			"x.go": []byte(`package p

import "time"

type S struct{}

func (s *S) Deadline() (time.Time, error) { return time.Time{}, nil }
`),
		}}
		original := string(fs.files["x.go"])
		h := commands.NewExecutePlanHandler(fs)
		_, err := h.Implement(context.Background(), domain.ImplementRequest{
			Interface: "context.Context",
			Receiver:  "*S",
			FilePath:  "x.go",
		})
		require.Error(t, err)
		assert.Contains(t, strings.ToLower(err.Error()), "mismatch")
		assert.Equal(t, original, string(fs.files["x.go"]))
	})

	t.Run("variadic mismatch conflicts", func(t *testing.T) {
		fs := &mockFS{files: map[string][]byte{
			"x.go": []byte(`package p

type S struct{}

func (s *S) Value(keys ...any) any { return nil }
`),
		}}
		h := commands.NewExecutePlanHandler(fs)
		_, err := h.Implement(context.Background(), domain.ImplementRequest{
			Interface: "context.Context",
			Receiver:  "*S",
			FilePath:  "x.go",
		})
		require.Error(t, err)
		assert.Contains(t, strings.ToLower(err.Error()), "mismatch")
	})
}

func TestReview_Implement_ReceiverDoesNotCollideWithParam(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/implmod\n\ngo 1.21\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "iface.go"), []byte(`package implmod

type Runner interface {
	Run(r int) error
}
`), 0o644))
	jobPath := filepath.Join(dir, "job.go")
	require.NoError(t, os.WriteFile(jobPath, []byte("package implmod\n\ntype Job struct{}\n"), 0o644))

	runInDir(t, dir, func() {
		t.Setenv("MCP_WORKTREE_ROOT", "")
		t.Setenv("GO_SURGEON_ROOT", dir)
		h := commands.NewExecutePlanHandler(filesystem.NewFileSystem())
		_, err := h.Implement(context.Background(), domain.ImplementRequest{
			Interface: "example.com/implmod.Runner",
			Receiver:  "*Job",
			FilePath:  jobPath,
		})
		require.NoError(t, err)
	})

	content, err := os.ReadFile(jobPath)
	require.NoError(t, err)
	fn, _, _ := parseMethodDecl(t, string(content), "Run")
	params := methodParamNames(fn)
	recv := methodReceiverName(fn)
	require.NotEmpty(t, recv)
	assert.NotContains(t, params, recv, "receiver must not collide with parameter names")
}

func TestReview_AddInterface_MockFailureLeavesInterfaceUntouched(t *testing.T) {
	dir := t.TempDir()
	ifaceFile := filepath.Join(dir, "repo", "repo.go")
	mockFile := filepath.Join(dir, "mock", "mock.go")
	original := "package repo\n"
	fs := &mockFS{files: map[string][]byte{
		ifaceFile:                             []byte(original),
		filepath.Join(dir, "mock", "base.go"): []byte("package mock\n"),
	}}
	h := commands.NewExecutePlanHandler(fs)
	_, _, err := h.AddInterface(context.Background(), domain.InterfaceActionRequest{
		FilePath: ifaceFile,
		Content:  "type Reader interface {\n\tio.Reader\n}",
		MockFile: mockFile,
		MockName: "MockReader",
	})
	require.Error(t, err)
	assert.Equal(t, original, string(fs.files[ifaceFile]), "interface file must be unchanged on mock failure")
	_, exists := fs.files[mockFile]
	assert.False(t, exists)
}

func TestReview_UpdateInterface_MockFailureLeavesInterfaceUntouched(t *testing.T) {
	dir := t.TempDir()
	ifaceFile := filepath.Join(dir, "repo", "repo.go")
	mockFile := filepath.Join(dir, "mock", "mock.go")
	original := "package repo\n\ntype Reader interface {\n\tRead() error\n}\n"
	originalMock := "package mock\n\ntype MockReader struct {}\n"
	fs := &mockFS{files: map[string][]byte{
		ifaceFile:                             []byte(original),
		mockFile:                              []byte(originalMock),
		filepath.Join(dir, "mock", "base.go"): []byte("package mock\n"),
	}}
	h := commands.NewExecutePlanHandler(fs)
	_, _, err := h.UpdateInterface(context.Background(), domain.InterfaceActionRequest{
		FilePath:   ifaceFile,
		Identifier: "Reader",
		Content:    "type Reader interface {\n\tio.Reader\n}",
		MockFile:   mockFile,
		MockName:   "MockReader",
	})
	require.Error(t, err)
	assert.Equal(t, original, string(fs.files[ifaceFile]))
	assert.Equal(t, originalMock, string(fs.files[mockFile]))
}

func TestReview_DeleteInterface_MockFailureLeavesInterfaceUntouched(t *testing.T) {
	dir := t.TempDir()
	ifaceFile := filepath.Join(dir, "repo", "repo.go")
	mockFile := filepath.Join(dir, "repo", "mock.go")
	original := "package repo\n\ntype Reader interface {\n\tRead() error\n}\n"
	fs := &mockFS{files: map[string][]byte{
		ifaceFile: []byte(original),
		mockFile:  []byte("package repo\n\nfunc {{{\n"),
	}}
	h := commands.NewExecutePlanHandler(fs)
	_, _, err := h.DeleteInterface(context.Background(), domain.InterfaceActionRequest{
		FilePath:   ifaceFile,
		Identifier: "Reader",
		MockFile:   mockFile,
		MockName:   "MockReader",
		DeleteMock: true,
	})
	require.Error(t, err)
	assert.Equal(t, original, string(fs.files[ifaceFile]))
}

func TestReview_PatchInterface_MockFailureLeavesInterfaceUntouched(t *testing.T) {
	dir := t.TempDir()
	ifaceFile := filepath.Join(dir, "repo", "reader.go")
	mockFile := filepath.Join(dir, "repo", "mock.go")
	original := "package repo\n\ntype Reader interface {\n\tRead() error\n}\n"
	fs := &mockFS{files: map[string][]byte{
		ifaceFile: []byte(original),
		mockFile:  []byte("package repo\n\nfunc {{{\n"),
	}}
	h := commands.NewExecutePlanHandler(fs)
	_, err := h.PatchInterface(context.Background(), domain.PatchInterfaceRequest{
		FilePath:   ifaceFile,
		Identifier: "Reader",
		Patches: []domain.InterfacePatch{{
			Op:        domain.InterfacePatchOpAddMethod,
			Signature: "Close() error",
		}},
		MockFile: mockFile,
		MockName: "MockReader",
	})
	require.Error(t, err)
	assert.Equal(t, original, string(fs.files[ifaceFile]))
}

func TestReview_PatchInterface_PreviewIncludesMockDiff(t *testing.T) {
	dir := t.TempDir()
	ifaceFile := filepath.Join(dir, "repo", "reader.go")
	mockFile := filepath.Join(dir, "repo", "mock.go")
	originalIface := "package repo\n\ntype Reader interface {\n\tRead() error\n}\n"
	originalMock := "package repo\n\ntype MockReader struct {\n\tReadFunc func() error\n}\n\nfunc (m *MockReader) Read() error {\n\treturn m.ReadFunc()\n}\n\nvar _ Reader = (*MockReader)(nil)\n"
	fs := &mockFS{files: map[string][]byte{
		ifaceFile: []byte(originalIface),
		mockFile:  []byte(originalMock),
	}}
	h := commands.NewExecutePlanHandler(fs)
	res, err := h.PatchInterface(context.Background(), domain.PatchInterfaceRequest{
		FilePath:   ifaceFile,
		Identifier: "Reader",
		Patches: []domain.InterfacePatch{{
			Op:        domain.InterfacePatchOpAddMethod,
			Signature: "Close() error",
		}},
		MockFile: mockFile,
		MockName: "MockReader",
		Preview:  true,
	})
	require.NoError(t, err)
	assert.Contains(t, res.Diff, "Close()")
	assert.Contains(t, res.Diff, "CloseFunc", "preview diff must include regenerated mock")
	assert.Equal(t, originalIface, string(fs.files[ifaceFile]))
	assert.Equal(t, originalMock, string(fs.files[mockFile]))
}

type failWriteFS struct {
	*mockFS
	failSuffix string
}

func (f *failWriteFS) WriteFile(ctx context.Context, path string, content []byte) ([]string, error) {
	if strings.HasSuffix(path, f.failSuffix) {
		return nil, errors.New("write failed")
	}
	return f.mockFS.WriteFile(ctx, path, content)
}

func (f *failWriteFS) DeleteFile(_ context.Context, path string) error {
	delete(f.files, path)
	return nil
}

func TestReview_ExecutePlan_MidCommitWriteFailureRollsBack(t *testing.T) {
	originalA := "package p\n\nvar A = 1\n"
	originalB := "package p\n\nvar B = 1\n"
	fs := &failWriteFS{
		mockFS: &mockFS{files: map[string][]byte{
			"a.go": []byte(originalA),
			"b.go": []byte(originalB),
		}},
		failSuffix: "b.go",
	}
	h := commands.NewExecutePlanHandler(fs)
	_, err := h.ExecutePlan(context.Background(), domain.Plan{Actions: []domain.Action{
		{Action: domain.ActionTypeReplaceFile, FilePath: "a.go", Content: "package p\n\nvar A = 2\n"},
		{Action: domain.ActionTypeReplaceFile, FilePath: "b.go", Content: "package p\n\nvar B = 2\n"},
	}})
	require.Error(t, err)
	assert.Equal(t, originalA, string(fs.files["a.go"]), "earlier committed write must be rolled back")
}

type failRenameWriteFS struct {
	repofs.FileSystem
	suffix string
}

func (f *failRenameWriteFS) WriteFile(ctx context.Context, path string, data []byte) ([]string, error) {
	if strings.HasSuffix(path, f.suffix) {
		return nil, errors.New("write failed")
	}
	return f.FileSystem.WriteFile(ctx, path, data)
}

func TestReview_Rename_MidCommitWriteFailureRollsBack(t *testing.T) {
	dir := t.TempDir()
	writeRenameModule(t, dir)
	libPath := filepath.Join(dir, "lib", "lib.go")
	originalLib, err := os.ReadFile(libPath)
	require.NoError(t, err)

	handler := commands.NewExecutePlanHandler(&failRenameWriteFS{
		FileSystem: filesystem.NewFileSystem(),
		suffix:     "main.go",
	})
	runInDir(t, dir, func() {
		_, err := handler.Rename(context.Background(), domain.RenameRequest{
			Symbol:  domain.SymbolRef{Name: "Greeter"},
			NewName: "Welcomer",
			Dir:     ".",
		})
		require.Error(t, err)
	})

	after, err := os.ReadFile(libPath)
	require.NoError(t, err)
	assert.Equal(t, string(originalLib), string(after), "earlier rewritten file must be restored")
}

func TestReview_PatchFile_LocalMultiLineDeclNotDropped(t *testing.T) {
	h, fs := newPatchHandler()
	setFile(fs, "p.go", "package p\n\nfunc F() {\n\told()\n}\n")
	replacement := "var (\n\t\ta = 1\n\t\tb = 2\n\t)"
	res, err := h.PatchFile(context.Background(), domain.PatchFileRequest{
		FilePath: "p.go",
		Patches: []domain.FilePatch{{
			Match:   "old()",
			Replace: replacement,
		}},
	})
	require.NoError(t, err, "function-local multi-line var declaration must not trigger dropped-content guard")
	assert.Equal(t, 1, res.Applied)
	got := getFile(fs, "p.go")
	assert.Contains(t, got, "a = 1")
	assert.Contains(t, got, "b = 2")
}

func TestReview_PatchStruct_AnchorRemovedEarlierErrors(t *testing.T) {
	h, fs := newPatchHandler()
	original := "package p\n\ntype User struct {\n\tA int\n\tB int\n}\n"
	setFile(fs, "u.go", original)
	_, err := h.PatchStruct(context.Background(), domain.PatchStructRequest{
		FilePath:   "u.go",
		Identifier: "User",
		Patches: []domain.StructPatch{
			{Op: domain.StructPatchOpRemoveField, Name: "A"},
			{Op: domain.StructPatchOpAddField, Name: "C", Type: "int", After: "A"},
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "anchor")
	assert.Contains(t, err.Error(), "not found")
	assert.Equal(t, original, getFile(fs, "u.go"))
}

func TestReview_GenerateTest_RejectsPackageClauseMismatch(t *testing.T) {
	h, fs := newPatchHandler()
	setFile(fs, "svc/service.go", "package svc\n\nfunc Greet() string { return \"hi\" }\n")
	originalTest := "package wrong\n"
	setFile(fs, "svc/service_test.go", originalTest)
	_, err := h.GenerateTest(context.Background(), "svc/service.go", "Greet")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "package")
	assert.Equal(t, originalTest, getFile(fs, "svc/service_test.go"))
}

func TestReview_PatchStruct_AutoTagSharedPath(t *testing.T) {
	h, fs := newPatchHandler()
	setFile(fs, "u.go", "package p\n\ntype User struct {\n\tID int\n\tCreatedAt string\n\tsecret string\n}\n")
	res, err := h.PatchStruct(context.Background(), domain.PatchStructRequest{
		FilePath:   "u.go",
		Identifier: "User",
		Patches: []domain.StructPatch{{
			Op:     domain.StructPatchOpAutoTag,
			Format: "json",
		}},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Applied)
	got := getFile(fs, "u.go")
	assert.Contains(t, got, `json:"id"`)
	assert.Contains(t, got, `json:"createdAt"`)
	assert.NotContains(t, got, `json:"secret"`)
}

func TestReview_ExecutePlan_AutoTagAction(t *testing.T) {
	h, fs := newPatchHandler()
	setFile(fs, "u.go", "package p\n\ntype User struct {\n\tCreatedAt string\n}\n")
	_, err := h.ExecutePlan(context.Background(), domain.Plan{Actions: []domain.Action{{
		Action:     domain.ActionTypePatchStruct,
		FilePath:   "u.go",
		Identifier: "User",
		PatchStructOps: []domain.StructPatch{{
			Op:     domain.StructPatchOpAutoTag,
			Format: "bson",
		}},
	}}})
	require.NoError(t, err)
	assert.Contains(t, getFile(fs, "u.go"), `bson:"created_at"`)
}
