package commands

import (
	"bytes"
	"context"
	"fmt"
	"go/parser"
	"go/token"
	"go/types"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/JLugagne/go-surgeon/internal/surgeon/domain"
)

// Mock generates a function-field mock struct that satisfies an interface.
func (h *ExecutePlanHandler) Mock(ctx context.Context, req domain.MockRequest) (string, error) {
	ctx, unlock := h.lockFiles(ctx, req.FilePath)
	defer unlock()
	if req.Interface == "" || req.Receiver == "" || req.FilePath == "" {
		return "", fmt.Errorf("interface, receiver, and file path are required")
	}
	if req.Preview {
		child := req
		child.Preview = false
		previewH, _ := h.previewHandler()
		return previewH.Mock(ctx, child)
	}

	targetPkgPath := h.detectPackagePath(ctx, req.FilePath)
	// Resolve the interface (cached for MCP sessions)
	resolved, err := h.resolveInterfaceCached(req.Interface, req.FilePath, targetPkgPath)
	if err != nil {
		return "", fmt.Errorf("failed to resolve interface %s: %w", req.Interface, err)
	}

	targetPkg := h.detectPackageName(ctx, req.FilePath)
	receiverName := strings.TrimPrefix(req.Receiver, "*")

	// Track every package referenced through the qualifier so we can emit
	// explicit imports. goimports cannot resolve local project packages by
	// short name (e.g. "domain") — only the source interface knows the
	// canonical path, so we must propagate it ourselves. See issue #19.
	usedImports := make(map[string]string, len(resolved.imports)+1)
	for p, name := range resolved.imports {
		usedImports[p] = name
	}

	var body bytes.Buffer

	fmt.Fprintf(&body, "type %s struct {\n", receiverName)
	for _, m := range resolved.methods {
		fmt.Fprintf(&body, "\t%sFunc %s\n", m.Name, m.FuncTypeSrc)
	}
	body.WriteString("}\n")

	for _, m := range resolved.methods {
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
		recv := chooseReceiverName("m", usedNames)

		fmt.Fprintf(&body, "\nfunc (%s *%s) %s%s %s {\n", recv, receiverName, m.Name, m.ParamsSrc, m.MockResults)
		fmt.Fprintf(&body, "\tif %s.%sFunc == nil {\n", recv, m.Name)
		fmt.Fprintf(&body, "\t\tpanic(\"%s.%sFunc not set\")\n", receiverName, m.Name)
		body.WriteString("\t}\n")

		if m.MockResults != "" {
			fmt.Fprintf(&body, "\treturn %s.%sFunc(%s)\n", recv, m.Name, m.CallArgs)
		} else {
			fmt.Fprintf(&body, "\t%s.%sFunc(%s)\n", recv, m.Name, m.CallArgs)
		}
		body.WriteString("}\n")
	}

	body.WriteByte('\n')
	if targetPkg == resolved.pkgName && (targetPkgPath == "" || targetPkgPath == resolved.pkgPath) {
		fmt.Fprintf(&body, "var _ %s = (*%s)(nil)\n", resolved.typeName, receiverName)
	} else {
		fmt.Fprintf(&body, "var _ %s.%s = (*%s)(nil)\n", resolved.pkgName, resolved.typeName, receiverName)
		if resolved.pkgPath != "" && resolved.pkgName != "" {
			usedImports[resolved.pkgPath] = resolved.pkgName
		}
	}

	// Build the file: package clause + import block (if any) + body.
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "package %s\n\n", targetPkg)
	if len(usedImports) > 0 {
		paths := make([]string, 0, len(usedImports))
		for p := range usedImports {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		buf.WriteString("import (\n")
		for _, p := range paths {
			pkgName := usedImports[p]
			// Emit an alias when the package's declared name differs from
			// the last path segment — otherwise the bare path resolves to
			// the wrong selector.
			lastSeg := p
			if i := strings.LastIndex(p, "/"); i >= 0 {
				lastSeg = p[i+1:]
			}
			if pkgName != "" && pkgName != lastSeg {
				fmt.Fprintf(&buf, "\t%s %q\n", pkgName, p)
			} else {
				fmt.Fprintf(&buf, "\t%q\n", p)
			}
		}
		buf.WriteString(")\n\n")
	}
	buf.Write(body.Bytes())

	dir := filepath.Dir(req.FilePath)
	if err := h.fs.MkdirAll(ctx, dir); err != nil {
		return "", fmt.Errorf("failed to create directory: %w", err)
	}

	// If the file already exists, surgically replace only this mock's
	// declarations so sibling mocks in the same file survive, mirroring
	// MockFromSource.replaceMockInFile. Without this a second mock into the
	// same file destroyed the first. See issue #17.
	resolvedImports := usedImports
	if existingSrc, readErr := h.fs.ReadFile(ctx, req.FilePath); readErr == nil {
		updated, handled, mergeErr := replaceMockInFile(existingSrc, req.FilePath, receiverName, body.Bytes(), resolvedImports)
		if mergeErr != nil {
			return "", fmt.Errorf("failed to update mock in existing file: %w", mergeErr)
		}
		if handled {
			if valErr := validateGoSource(req.FilePath, updated); valErr != nil {
				return "", valErr
			}
			if _, err := h.fs.WriteFile(ctx, req.FilePath, updated); err != nil {
				return "", fmt.Errorf("failed to write file: %w", err)
			}
			return fmt.Sprintf("Generated %s with %d methods in %s", receiverName, resolved.NumMethods(), req.FilePath), nil
		}
	}

	if valErr := validateGoSource(req.FilePath, buf.Bytes()); valErr != nil {
		return "", valErr
	}
	if _, err := h.fs.WriteFile(ctx, req.FilePath, buf.Bytes()); err != nil {
		return "", fmt.Errorf("failed to write file: %w", err)
	}

	return fmt.Sprintf("Generated %s with %d methods in %s", receiverName, resolved.NumMethods(), req.FilePath), nil
}

// detectPackageName determines the Go package name for the target file's directory.
func (h *ExecutePlanHandler) detectPackageName(ctx context.Context, filePath string) string {
	dir := filepath.Dir(filePath)
	entries, err := h.fs.ReadDir(ctx, dir)
	if err == nil {
		fset := token.NewFileSet()
		for _, entry := range entries {
			if !strings.HasSuffix(entry, ".go") || strings.HasSuffix(entry, "_test.go") {
				continue
			}
			path := filepath.Join(dir, entry)
			content, err := h.fs.ReadFile(ctx, path)
			if err != nil {
				continue
			}
			f, err := parser.ParseFile(fset, path, content, parser.PackageClauseOnly)
			if err != nil {
				continue
			}
			return f.Name.Name
		}
	}
	return sanitizePackageName(filepath.Base(dir))
}

// sanitizePackageName turns a directory basename into a valid Go package
// identifier; temp directories and numeric/odd names otherwise produced
// syntactically invalid `package 001` headers.
func sanitizePackageName(name string) string {
	if token.IsIdentifier(name) && !token.Lookup(name).IsKeyword() {
		return name
	}
	var b strings.Builder
	for i, r := range name {
		if unicode.IsLetter(r) || r == '_' || (i > 0 && unicode.IsDigit(r)) {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" || !token.IsIdentifier(out) || token.Lookup(out).IsKeyword() {
		return "mock"
	}
	return out
}

// buildMockParams builds the method parameter list and the forwarding call
// arguments. Blank identifiers (`_`) and unnamed parameters are renamed to
// fresh positional pN names, avoiding collisions with any named parameter or
// result so the generated mock compiles and forwards every argument.
func buildMockParams(sig *types.Signature, qualifier types.Qualifier) (string, string, []string) {
	params := sig.Params()
	results := sig.Results()
	used := map[string]bool{}
	for i := 0; i < params.Len(); i++ {
		if n := params.At(i).Name(); n != "" && n != "_" {
			used[n] = true
		}
	}
	for i := 0; i < results.Len(); i++ {
		if n := results.At(i).Name(); n != "" && n != "_" {
			used[n] = true
		}
	}
	next := 0
	fresh := func() string {
		for {
			name := fmt.Sprintf("p%d", next)
			next++
			if !used[name] {
				used[name] = true
				return name
			}
		}
	}

	var paramParts []string
	var argParts []string
	var paramNames []string

	for i := 0; i < params.Len(); i++ {
		p := params.At(i)
		name := p.Name()
		if name == "" || name == "_" {
			name = fresh()
		} else {
			used[name] = true
		}
		paramNames = append(paramNames, name)

		typ := p.Type()
		if sig.Variadic() && i == params.Len()-1 {
			if slice, ok := typ.(*types.Slice); ok {
				paramParts = append(paramParts, fmt.Sprintf("%s ...%s", name, types.TypeString(slice.Elem(), qualifier)))
			} else {
				paramParts = append(paramParts, fmt.Sprintf("%s %s", name, types.TypeString(typ, qualifier)))
			}
			argParts = append(argParts, name+"...")
		} else {
			paramParts = append(paramParts, fmt.Sprintf("%s %s", name, types.TypeString(typ, qualifier)))
			argParts = append(argParts, name)
		}
	}

	return "(" + strings.Join(paramParts, ", ") + ")", strings.Join(argParts, ", "), paramNames
}

// buildMockResults builds the return type string for a method signature.
func buildMockResults(sig *types.Signature, qualifier types.Qualifier) string {
	results := sig.Results()
	switch results.Len() {
	case 0:
		return ""
	case 1:
		return types.TypeString(results.At(0).Type(), qualifier)
	default:
		return types.TypeString(results, qualifier)
	}
}

// detectPackagePath returns the canonical import path for the directory
// containing filePath, by shelling out to `go list`. Returns "" if the
// directory does not yet belong to a Go module (e.g. a brand-new test fixture)
// or `go list` fails for any reason.
func (h *ExecutePlanHandler) detectPackagePath(ctx context.Context, filePath string) string {
	dir := filepath.Dir(filePath)
	cmd := exec.CommandContext(ctx, "go", "list", "-f", "{{.ImportPath}}", ".")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
