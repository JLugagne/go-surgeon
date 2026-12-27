package commands

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/JLugagne/go-surgeon/internal/surgeon/domain"
	"golang.org/x/tools/go/packages"
)

// Implement generates and appends missing interface methods to a struct.
func (h *ExecutePlanHandler) Implement(ctx context.Context, req domain.ImplementRequest) ([]domain.SymbolResult, error) {
	ctx, unlock := h.lockFiles(ctx, req.FilePath)
	defer unlock()
	if req.Interface == "" || req.Receiver == "" || req.FilePath == "" {
		return nil, fmt.Errorf("interface, receiver, and file path are required")
	}
	// Preview: run the real path against an in-memory filesystem and
	// return the stubs the real call would have appended, but without
	// writing them to disk. The diff is harvested by PreviewWith.
	if req.Preview {
		child := req
		child.Preview = false
		previewH, _ := h.previewHandler()
		return previewH.Implement(ctx, child)
	}

	// 1. Resolve the interface (cached for MCP sessions). Types declared in
	// the target package must stay unqualified — a stub in `package store`
	// referencing `store.ID` does not compile. Compare each type's package
	// against the target package path, mirroring Mock (#19). Foreign packages
	// keep their qualifier and are resolved by goimports on write (#18).
	targetPkgPath := h.detectPackagePath(ctx, req.FilePath)
	resolved, err := h.resolveInterfaceCached(req.Interface, req.FilePath, targetPkgPath)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve interface: %w", err)
	}

	// 2. Read the target file
	src, err := h.fs.ReadFile(ctx, req.FilePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read file %s: %w", req.FilePath, err)
	}

	// 3. Find existing methods in the entire package/directory to avoid duplicates
	targetDir := filepath.Dir(req.FilePath)
	receiverBaseName := strings.TrimPrefix(req.Receiver, "*")
	type existingMethod struct {
		fn   *ast.FuncDecl
		src  []byte
		fset *token.FileSet
	}
	existingMethods := make(map[string]existingMethod)

	entries, err := h.fs.ReadDir(ctx, targetDir)
	if err == nil {
		for _, entry := range entries {
			if !strings.HasSuffix(entry, ".go") {
				continue
			}
			path := filepath.Join(targetDir, entry)
			content, err := h.fs.ReadFile(ctx, path)
			if err != nil {
				continue
			}
			fileFset := token.NewFileSet()
			f, err := parser.ParseFile(fileFset, path, content, parser.ParseComments)
			if err != nil {
				continue
			}
			for _, decl := range f.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv != nil {
					for _, field := range fn.Recv.List {
						var typeIdent *ast.Ident
						switch t := field.Type.(type) {
						case *ast.Ident:
							typeIdent = t
						case *ast.StarExpr:
							if ident, ok := t.X.(*ast.Ident); ok {
								typeIdent = ident
							}
						}
						if typeIdent != nil && typeIdent.Name == receiverBaseName {
							existingMethods[fn.Name.Name] = existingMethod{fn: fn, src: content, fset: fileFset}
						}
					}
				}
			}
		}
	}

	// 4. Generate the missing methods
	var newContent bytes.Buffer
	var generatedMethodNames []string

	for _, m := range resolved.methods {
		if existing, ok := existingMethods[m.Name]; ok {
			astParams, astResults, astVariadic := astSignatureTypeLists(existing.fset, existing.fn.Type)
			if !slices.Equal(astParams, m.ParamTypes) || !slices.Equal(astResults, m.ResultTypes) || astVariadic != m.Variadic {
				return nil, fmt.Errorf("conflict: method '%s' already exists on %s but signature mismatches! Expected parameters %v and results %v, got parameters %v and results %v", m.Name, receiverBaseName, m.ParamTypes, m.ResultTypes, astParams, astResults)
			}
			continue
		}

		usedNames := make(map[string]bool, len(m.ParamNames)+len(m.ResultNames))
		for _, n := range m.ParamNames {
			if n != "" && n != "_" {
				usedNames[n] = true
			}
		}
		for _, n := range m.ResultNames {
			if n != "" && n != "_" {
				usedNames[n] = true
			}
		}
		recv := chooseReceiverName("r", usedNames)

		methodStr := fmt.Sprintf("\n// %s implements %s.\nfunc (%s %s) %s%s %s {\n\t// TODO(go-surgeon): implement %s\n\tpanic(\"not implemented\")\n}\n",
			m.Name, req.Interface, recv, req.Receiver, m.Name, m.ParamsSrc, m.ImplResults, m.Name)
		newContent.WriteString(methodStr)
		generatedMethodNames = append(generatedMethodNames, m.Name)
	}

	if newContent.Len() == 0 {
		return nil, nil
	}

	// 5. Append to the file
	updatedSrc := append(src, newContent.Bytes()...)

	formattedSrc, err := format.Source(updatedSrc)
	if err != nil {
		return nil, &domain.Error{
			Code:    "FORMAT_ERROR",
			Message: fmt.Sprintf("failed to format generated methods in %s: %v", req.FilePath, err),
			Err:     err,
		}
	}
	updatedSrc = formattedSrc
	if valErr := validateGoSource(req.FilePath, updatedSrc); valErr != nil {
		return nil, valErr
	}

	if _, err := h.fs.WriteFile(ctx, req.FilePath, updatedSrc); err != nil {
		return nil, fmt.Errorf("failed to write file: %w", err)
	}

	// 6. Re-parse the updated file to extract SymbolResults
	fsetNew := token.NewFileSet()
	fNew, err := parser.ParseFile(fsetNew, req.FilePath, updatedSrc, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("failed to re-parse file: %w", err)
	}

	var results []domain.SymbolResult
	for _, decl := range fNew.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv != nil {
			isNew := slices.Contains(generatedMethodNames, fn.Name.Name)
			if !isNew {
				continue
			}
			res := extractFuncResult(fsetNew, updatedSrc, fn, req.FilePath, h.ReceiverBaseName(req.Receiver))
			results = append(results, res)
		}
	}

	return results, nil
}

func (h *ExecutePlanHandler) ReceiverBaseName(receiver string) string {
	return strings.TrimPrefix(receiver, "*")
}

// resolvedMethod holds pre-rendered method metadata for an interface. Only
// strings and primitive metadata are retained — no *types.Package or
// *types.Interface — so the optional LRU cache cannot pin huge type graphs.
type resolvedMethod struct {
	Name        string
	ParamsSrc   string   // "(ctx context.Context, x int)"
	CallArgs    string   // "ctx, x"
	MockResults string   // "" / "error" / "(a int, b error)"
	FuncTypeSrc string   // full func type for the mock field
	ImplResults string   // result list for generated method stubs
	ParamTypes  []string // type-only normalized list for signature comparison
	ResultTypes []string
	ParamNames  []string
	ResultNames []string
	Variadic    bool
}

// resolvedIface holds rendered interface metadata and its package identity.
type resolvedIface struct {
	pkgName  string // e.g. "book"
	pkgPath  string // e.g. "github.com/example/project/internal/book"
	typeName string // e.g. "BookRepository"
	methods  []resolvedMethod
	imports  map[string]string // import path -> package name referenced by signatures
}

func (r resolvedIface) NumMethods() int { return len(r.methods) }

func resolveInterface(ifacePath string, targetPkgPathArg ...string) (resolvedIface, error) {
	targetPkgPath := ""
	if len(targetPkgPathArg) > 0 {
		targetPkgPath = targetPkgPathArg[0]
	}
	parts := strings.Split(ifacePath, ".")
	if len(parts) < 2 {
		return resolvedIface{}, fmt.Errorf("invalid interface path (expected package.Interface): %s", ifacePath)
	}

	name := parts[len(parts)-1]
	pkgPath := strings.Join(parts[:len(parts)-1], ".")

	// NeedDeps is intentionally omitted: loading dependency type graphs is
	// expensive and unnecessary here, and keeping the result lightweight is
	// part of avoiding large retained type metadata.
	cfg := &packages.Config{Mode: packages.NeedTypes | packages.NeedImports}
	pkgs, err := packages.Load(cfg, pkgPath)
	if err != nil {
		return resolvedIface{}, err
	}

	if len(pkgs) == 0 {
		return resolvedIface{}, fmt.Errorf("package %s not found", pkgPath)
	}

	pkg := pkgs[0]
	if len(pkg.Errors) > 0 {
		return resolvedIface{}, pkg.Errors[0]
	}

	obj := pkg.Types.Scope().Lookup(name)
	if obj == nil {
		return resolvedIface{}, fmt.Errorf("symbol %s not found in package %s", name, pkgPath)
	}

	iface, ok := obj.Type().Underlying().(*types.Interface)
	if !ok {
		return resolvedIface{}, fmt.Errorf("%s is not an interface", ifacePath)
	}
	iface = iface.Complete()

	imports := map[string]string{}
	qualifier := func(p *types.Package) string {
		if p == nil {
			return ""
		}
		if targetPkgPath != "" && p.Path() == targetPkgPath {
			return ""
		}
		imports[p.Path()] = p.Name()
		return p.Name()
	}

	methods := make([]resolvedMethod, 0, iface.NumMethods())
	for i := 0; i < iface.NumMethods(); i++ {
		m := iface.Method(i)
		sig := m.Type().(*types.Signature)
		paramsSrc, callArgs, paramNames := buildMockParams(sig, qualifier)
		paramTypes, resultTypes, variadic := signatureTypeLists(sig, qualifier)
		resultNames := signatureResultNames(sig)
		implResults := ""
		if len(resultTypes) > 0 {
			implResults = types.TypeString(sig.Results(), qualifier)
		}
		methods = append(methods, resolvedMethod{
			Name:        m.Name(),
			ParamsSrc:   paramsSrc,
			CallArgs:    callArgs,
			MockResults: buildMockResults(sig, qualifier),
			FuncTypeSrc: types.TypeString(sig, qualifier),
			ImplResults: implResults,
			ParamTypes:  paramTypes,
			ResultTypes: resultTypes,
			ParamNames:  paramNames,
			ResultNames: resultNames,
			Variadic:    variadic,
		})
	}

	return resolvedIface{
		pkgName:  pkg.Types.Name(),
		pkgPath:  pkg.Types.Path(),
		typeName: name,
		methods:  methods,
		imports:  imports,
	}, nil
}

func signatureTypeLists(sig *types.Signature, qualifier types.Qualifier) (paramTypes, resultTypes []string, variadic bool) {
	variadic = sig.Variadic()
	params := sig.Params()
	paramTypes = make([]string, 0, params.Len())
	for i := 0; i < params.Len(); i++ {
		v := params.At(i)
		if variadic && i == params.Len()-1 {
			if sl, ok := v.Type().(*types.Slice); ok {
				paramTypes = append(paramTypes, "..."+types.TypeString(sl.Elem(), qualifier))
				continue
			}
		}
		paramTypes = append(paramTypes, types.TypeString(v.Type(), qualifier))
	}
	results := sig.Results()
	resultTypes = make([]string, 0, results.Len())
	for i := 0; i < results.Len(); i++ {
		resultTypes = append(resultTypes, types.TypeString(results.At(i).Type(), qualifier))
	}
	return paramTypes, resultTypes, variadic
}

func signatureResultNames(sig *types.Signature) []string {
	results := sig.Results()
	names := make([]string, 0, results.Len())
	for i := 0; i < results.Len(); i++ {
		names = append(names, results.At(i).Name())
	}
	return names
}

// astSignatureTypeLists renders a parsed function type's parameter/result
// types in the same canonical form as signatureTypeLists, ignoring parameter
// and result names. Used to verify an existing method fully satisfies the
// interface rather than just matching parameter/result counts.
func astSignatureTypeLists(fset *token.FileSet, ft *ast.FuncType) (paramTypes, resultTypes []string, variadic bool) {
	collect := func(list *ast.FieldList) []string {
		if list == nil {
			return nil
		}
		var out []string
		for _, field := range list.List {
			typ := astTypeString(fset, field.Type)
			count := len(field.Names)
			if count == 0 {
				count = 1
			}
			for i := 0; i < count; i++ {
				out = append(out, typ)
			}
		}
		return out
	}
	if ft.Params != nil && len(ft.Params.List) > 0 {
		last := ft.Params.List[len(ft.Params.List)-1]
		if _, ok := last.Type.(*ast.Ellipsis); ok {
			variadic = true
		}
	}
	return collect(ft.Params), collect(ft.Results), variadic
}

func astTypeString(fset *token.FileSet, expr ast.Expr) string {
	if ell, ok := expr.(*ast.Ellipsis); ok {
		return "..." + astTypeString(fset, ell.Elt)
	}
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, expr); err != nil {
		return ""
	}
	s := buf.String()
	s = strings.ReplaceAll(s, "interface{}", "any")
	return strings.Join(strings.Fields(s), " ")
}

func extractFuncResult(fset *token.FileSet, src []byte, fn *ast.FuncDecl, path, recv string) domain.SymbolResult {
	startPos := fset.Position(fn.Pos())
	endPos := fset.Position(fn.End())

	doc := ""
	if fn.Doc != nil {
		doc = strings.TrimSpace(fn.Doc.Text())
	}

	sigEnd := fn.End()
	if fn.Body != nil {
		sigEnd = fn.Body.Pos()
	}
	sigBytes := src[startPos.Offset:fset.Position(sigEnd).Offset]
	signature := strings.TrimSpace(string(sigBytes))

	codeLines := strings.Split(string(src[startPos.Offset:endPos.Offset]), "\n")
	var buf bytes.Buffer
	currentLine := startPos.Line
	for _, line := range codeLines {
		if strings.TrimSpace(line) != "" {
			fmt.Fprintf(&buf, "%d: %s\n", currentLine, line)
		}
		currentLine++
	}

	return domain.SymbolResult{
		File:      path,
		LineStart: startPos.Line,
		LineEnd:   endPos.Line,
		Name:      fn.Name.Name,
		Receiver:  recv,
		Signature: signature,
		Doc:       doc,
		Code:      strings.TrimSuffix(buf.String(), "\n"),
	}
}

// resolveInterfaceCached wraps resolveInterface with the handler's small LRU
// cache. On a cache hit the expensive packages.Load call is skipped entirely.
// Only external interfaces (stdlib, third-party) are cached — local project
// interfaces are always re-resolved so edits take effect immediately without
// requiring a session restart.
func (h *ExecutePlanHandler) resolveInterfaceCached(ifacePath string, targetArgs ...string) (resolvedIface, error) {
	targetFilePath, targetPkgPath := "", ""
	if len(targetArgs) > 0 {
		targetFilePath = targetArgs[0]
	}
	if len(targetArgs) > 1 {
		targetPkgPath = targetArgs[1]
	}
	local := h.isLocalInterface(ifacePath, targetFilePath)
	cacheKey := ifacePath + "\x00" + targetPkgPath
	if h.ifaceCache != nil && !local {
		if v, ok := h.ifaceCache.get(cacheKey); ok {
			return v, nil
		}
	}
	v, err := resolveInterface(ifacePath, targetPkgPath)
	if err != nil {
		return resolvedIface{}, err
	}
	if h.ifaceCache != nil && !local {
		h.ifaceCache.set(cacheKey, v)
	}
	return v, nil
}

// invalidateIfaceCache drops every cached interface resolution. Called after
// writes to local source so subsequent calls cannot observe stale metadata.
func (h *ExecutePlanHandler) invalidateIfaceCache() {
	if h.ifaceCache != nil {
		h.ifaceCache.clear()
	}
}

// isLocalInterface reports whether ifacePath belongs to the same Go module
// as the target file. The module root is discovered from the target file's
// directory (falling back to cwd when the target has no module), and the
// package path comparison respects path boundaries so module
// "example.com/foo" does not match "example.com/foobar".
func (h *ExecutePlanHandler) isLocalInterface(ifacePath string, targetFileArgs ...string) bool {
	targetFilePath := ""
	if len(targetFileArgs) > 0 {
		targetFilePath = targetFileArgs[0]
	}
	startDir := "."
	if targetFilePath != "" {
		startDir = filepath.Dir(targetFilePath)
	}
	modulePath, err := findModulePathFromDir(startDir)
	if err != nil {
		modulePath, err = findModulePathFromDir(".")
	}
	if err != nil || modulePath == "" {
		return false
	}
	pkgPath := ifacePath
	if i := strings.LastIndex(ifacePath, "."); i >= 0 {
		pkgPath = ifacePath[:i]
	}
	return pkgPath == modulePath || strings.HasPrefix(pkgPath, modulePath+"/")
}

// findModulePathFromDir walks up from dir looking for go.mod and returns the module path.
func findModulePathFromDir(dir string) (string, error) {
	for {
		data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err == nil {
			for line := range strings.SplitSeq(string(data), "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "module ") {
					return strings.TrimSpace(line[len("module "):]), nil
				}
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("go.mod not found")
		}
		dir = parent
	}
}
