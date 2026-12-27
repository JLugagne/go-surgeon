package queries

import (
	"bytes"
	"context"
	"fmt"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"

	"github.com/JLugagne/go-surgeon/internal/surgeon/domain"
)

// FindDefinition returns only the declaration site of a symbol. It's a
// thin wrapper over the references machinery that stops after the
// object resolves — we still load packages with NeedTypes because the
// symbol might be a method whose receiver must be matched by type.
func (h *SurgeonQueriesHandler) FindDefinition(ctx context.Context, query domain.ReferencesQuery) (domain.ReferencesResult, error) {
	obj, pkg, loaded, moduleRoot, err := h.resolveSymbol(ctx, query)
	if err != nil {
		return domain.ReferencesResult{}, err
	}
	def := objectLocation(obj, loaded)
	relativizeLocation(&def, moduleRoot)
	return domain.ReferencesResult{
		Symbol:     symbolRefFromObject(obj, pkg),
		Kind:       classifyObject(obj),
		Definition: def,
	}, nil
}

// FindReferences resolves the symbol and then walks every file in every
// loaded package, consulting types.Info.Uses / types.Info.Defs to
// attribute every matching identifier back to the same types.Object.
// The resulting slice includes no duplicates and is sorted by
// file/line/column.
func (h *SurgeonQueriesHandler) FindReferences(ctx context.Context, query domain.ReferencesQuery) (domain.ReferencesResult, error) {
	obj, pkg, loaded, moduleRoot, err := h.resolveSymbol(ctx, query)
	if err != nil {
		return domain.ReferencesResult{}, err
	}

	def := objectLocation(obj, loaded)
	refs := collectReferences(obj, loaded)
	sortLocations(refs)
	relativizeLocation(&def, moduleRoot)
	for i := range refs {
		relativizeLocation(&refs[i], moduleRoot)
	}

	out := domain.ReferencesResult{
		Symbol:     symbolRefFromObject(obj, pkg),
		Kind:       classifyObject(obj),
		References: refs,
	}
	if query.IncludeDefinition {
		out.Definition = def
	}
	return out, nil
}

// loadedPackages bundles the output of packages.Load with a shared
// token.FileSet so callers can translate token.Pos values back to
// file:line:column without re-parsing.
type loadedPackages struct {
	fset *token.FileSet
	pkgs []*packages.Package
}

// resolveSymbol loads all packages rooted at query.Dir and then walks
// their type information until it finds the declaration of the named
// symbol. It is the workhorse that both FindDefinition, FindReferences,
// and the rename command rely on.
func (h *SurgeonQueriesHandler) resolveSymbol(ctx context.Context, query domain.ReferencesQuery) (types.Object, *packages.Package, *loadedPackages, string, error) {
	if query.Symbol.Name == "" {
		return nil, nil, nil, "", fmt.Errorf("symbol.name is required")
	}

	dir := query.Dir
	var moduleRoot string
	if query.Module != "" {
		info, err := h.resolver.Resolve(ctx, query.Module)
		if err != nil {
			return nil, nil, nil, "", err
		}
		moduleRoot = info.Dir
		switch {
		case dir == "" || dir == ".":
			dir = info.Dir
		case filepath.IsAbs(dir):
			return nil, nil, nil, "", fmt.Errorf("dir must be a relative path when module is set; got %q", dir)
		default:
			dir = filepath.Join(info.Dir, dir)
		}
	} else if dir == "" {
		dir = "."
	}
	absDir, err := h.anchorAbs(dir)
	if err != nil {
		return nil, nil, nil, "", fmt.Errorf("resolve dir %q: %w", dir, err)
	}

	loadedPkgs, err := h.loader.Load(ctx, absDir, query.Tests)
	if err != nil {
		return nil, nil, nil, "", err
	}
	fset := loadedPkgs.Fset
	pkgs := loadedPkgs.Pkgs
	if len(pkgs) == 0 {
		return nil, nil, nil, "", fmt.Errorf("no Go packages found under %q", absDir)
	}

	// Surface hard loader errors (list, parse, type-check failures). These
	// are fatal because we rely on Uses/Defs; hiding a list error turns a
	// packaging problem into a misleading "symbol not found".
	for _, p := range pkgs {
		for _, e := range p.Errors {
			// Only elevate errors from packages the user asked for.
			// Transitive-dep errors are surfaced with a package prefix.
			if e.Kind == packages.ListError || e.Kind == packages.TypeError || e.Kind == packages.ParseError {
				return nil, nil, nil, "", fmt.Errorf("%s: %s", p.PkgPath, e.Msg)
			}
		}
	}

	loaded := &loadedPackages{fset: fset, pkgs: pkgs}

	if query.Symbol.File != "" {
		query.Symbol.File = h.anchorPath(query.Symbol.File)
	}
	obj, pkg, err := findObject(loaded, query.Symbol)
	if err != nil {
		return nil, nil, nil, "", err
	}
	return obj, pkg, loaded, moduleRoot, nil
}

// findObject walks the type-checked packages looking for the symbol's
// defining types.Object. We first try an exact match using all the
// disambiguators the caller provided (receiver, package, file/line);
// on failure we fall back to a "single unambiguous result" search and
// report a useful error if the name is ambiguous.
func findObject(loaded *loadedPackages, ref domain.SymbolRef) (types.Object, *packages.Package, error) {
	type candidate struct {
		obj types.Object
		pkg *packages.Package
	}
	var candidates []candidate
	// Dedup by declaration position + name, not object identity: with
	// Tests=true the loader returns the same package twice (pkg and
	// pkg [pkg.test]) and each universe carries its own types.Object
	// for the same declaration. Pointer comparison would report every
	// symbol as "ambiguous (2 matches)".
	seen := make(map[string]struct{})
	addCandidate := func(obj types.Object, p *packages.Package) {
		key := objectPosKey(loaded.fset, obj)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		candidates = append(candidates, candidate{obj, p})
	}

	for _, p := range loaded.pkgs {
		if p.Types == nil || p.TypesInfo == nil {
			continue
		}
		if ref.Package != "" && !packageMatches(p, ref.Package) {
			continue
		}

		// Package-level scope first — covers functions, types,
		// package-level vars/consts.
		if obj := p.Types.Scope().Lookup(ref.Name); obj != nil {
			if ref.Receiver == "" && matchesFileLine(loaded.fset, obj.Pos(), ref) {
				addCandidate(obj, p)
			}
		}

		// Methods & fields: walk TypesInfo.Defs — this includes every
		// declaration the type-checker saw in the package's syntax.
		for id, obj := range p.TypesInfo.Defs {
			if obj == nil || id.Name != ref.Name {
				continue
			}
			if !matchesFileLine(loaded.fset, obj.Pos(), ref) {
				continue
			}
			// Method receiver filter.
			if ref.Receiver != "" {
				fn, ok := obj.(*types.Func)
				if !ok {
					continue
				}
				sig, ok := fn.Type().(*types.Signature)
				if !ok || sig.Recv() == nil {
					continue
				}
				if receiverTypeName(sig.Recv().Type()) != ref.Receiver {
					continue
				}
			}
			// addCandidate skips duplicates (package-scope lookup above
			// or another package universe may already have added it).
			addCandidate(obj, p)
		}
	}

	if len(candidates) == 0 {
		hint := ""
		if ref.Receiver != "" {
			hint = fmt.Sprintf(" (receiver=%s)", ref.Receiver)
		}
		return nil, nil, fmt.Errorf("symbol %q%s not found in loaded packages", ref.Name, hint)
	}
	if len(candidates) > 1 {
		var sb strings.Builder
		fmt.Fprintf(&sb, "symbol %q is ambiguous (%d matches); refine with receiver/package/file+line:\n", ref.Name, len(candidates))
		for _, c := range candidates {
			pos := loaded.fset.Position(c.obj.Pos())
			fmt.Fprintf(&sb, "  - %s at %s:%d\n", c.pkg.PkgPath, pos.Filename, pos.Line)
		}
		return nil, nil, fmt.Errorf("%s", sb.String())
	}
	return candidates[0].obj, candidates[0].pkg, nil
}

// packageMatches checks whether the caller's package hint matches a
// loaded package. We accept either the full import path or the bare
// package name so callers don't always have to know the import path.
func packageMatches(p *packages.Package, hint string) bool {
	if p == nil {
		return false
	}
	if p.PkgPath == hint {
		return true
	}
	if p.Name == hint {
		return true
	}
	return false
}

// matchesFileLine returns true when ref's File/Line are either unset
// (caller doesn't care about position) or line up with the given
// declaration position.
func matchesFileLine(fset *token.FileSet, pos token.Pos, ref domain.SymbolRef) bool {
	if ref.File == "" && ref.Line == 0 {
		return true
	}
	p := fset.Position(pos)
	if ref.Line != 0 && ref.Line != p.Line {
		return false
	}
	if ref.File != "" {
		if !samePath(ref.File, p.Filename) {
			return false
		}
	}
	return true
}

// samePath tolerates mismatched relative/absolute paths by comparing
// both forms.
func samePath(a, b string) bool {
	if a == b {
		return true
	}
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return false
	}
	return absA == absB
}

// receiverTypeName extracts the bare type name from a method's
// receiver type, stripping pointer stars and type parameters.
func receiverTypeName(t types.Type) string {
	switch tt := t.(type) {
	case *types.Pointer:
		return receiverTypeName(tt.Elem())
	case *types.Named:
		return tt.Obj().Name()
	case interface{ Obj() *types.TypeName }:
		// Covers *types.Alias and any future variant carrying a TypeName.
		return tt.Obj().Name()
	}
	return ""
}

// collectReferences walks every file's TypesInfo.Uses map and returns
// one Location per identifier whose resolved object matches target.
// It intentionally excludes the declaring identifier (that one lives
// in Defs, not Uses, and we surface it via Definition).
//
// References are deduplicated before any source file is read, and each
// file is read once with line offsets computed once, so line-preview
// extraction is O(refs*log(lines)) instead of rescanning from byte 0.
func collectReferences(target types.Object, loaded *loadedPackages) []domain.Location {
	type rawRef struct {
		file      string
		line      int
		column    int
		offset    int
		endOffset int
	}
	type refKey struct {
		file      string
		offset    int
		endOffset int
	}

	seen := make(map[refKey]struct{})
	var raws []rawRef
	for _, p := range loaded.pkgs {
		if p.TypesInfo == nil {
			continue
		}
		for id, obj := range p.TypesInfo.Uses {
			if !sameObject(loaded.fset, obj, target) {
				continue
			}
			pos := loaded.fset.Position(id.Pos())
			if pos.Filename == "" {
				continue
			}
			end := loaded.fset.Position(id.End())
			key := refKey{file: pos.Filename, offset: pos.Offset, endOffset: end.Offset}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			raws = append(raws, rawRef{
				file:      pos.Filename,
				line:      pos.Line,
				column:    pos.Column,
				offset:    pos.Offset,
				endOffset: end.Offset,
			})
		}
	}

	fileSrc := make(map[string][]byte)
	fileLines := make(map[string][]int)
	locations := make([]domain.Location, 0, len(raws))
	for _, r := range raws {
		src, ok := fileSrc[r.file]
		if !ok {
			src, _ = os.ReadFile(r.file)
			fileSrc[r.file] = src
			fileLines[r.file] = buildLineStarts(src)
		}
		locations = append(locations, domain.Location{
			File:      r.file,
			Line:      r.line,
			Column:    r.column,
			Offset:    r.offset,
			EndOffset: r.endOffset,
			LineText:  lineTextAtOffset(src, fileLines[r.file], r.offset),
		})
	}
	return locations
}

// sameObject handles two corner cases where go/types models the same
// declared symbol as distinct Objects: embedded-field /
// interface-method-satisfaction aliases, and the duplicate package
// universes produced by Tests=true (pkg vs pkg [pkg.test], whose
// *types.Package pointers differ). Declaration position in the shared
// fset plus name identifies the underlying declaration across all of
// them.
func sameObject(fset *token.FileSet, a, b types.Object) bool {
	if a == nil || b == nil {
		return false
	}
	if a == b {
		return true
	}
	if a.Name() != b.Name() || !a.Pos().IsValid() || !b.Pos().IsValid() {
		return false
	}
	pa := fset.Position(a.Pos())
	pb := fset.Position(b.Pos())
	return pa.Filename != "" && pa.Filename == pb.Filename && pa.Offset == pb.Offset
}

// objectPosKey builds a dedup key from an object's declaration position
// and name — stable across the duplicate package universes Tests=true
// produces, unlike the *types.Object pointer.
func objectPosKey(fset *token.FileSet, obj types.Object) string {
	pos := fset.Position(obj.Pos())
	return fmt.Sprintf("%s:%d:%s", pos.Filename, pos.Offset, obj.Name())
}

// buildLineStarts returns the byte offset of the start of each line in src.
func buildLineStarts(src []byte) []int {
	if len(src) == 0 {
		return nil
	}
	starts := make([]int, 1, 1+bytes.Count(src, []byte{'\n'}))
	for i, b := range src {
		if b == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

// lineTextAtOffset returns the raw text of the line containing offset,
// binary-searching the precomputed line-start offsets and trimming the line
// terminator.
func lineTextAtOffset(src []byte, starts []int, offset int) string {
	if len(src) == 0 || len(starts) == 0 || offset < 0 || offset > len(src) {
		return ""
	}
	idx := sort.Search(len(starts), func(i int) bool { return starts[i] > offset }) - 1
	if idx < 0 {
		idx = 0
	}
	start := starts[idx]
	end := len(src)
	if idx+1 < len(starts) {
		end = starts[idx+1] - 1
	}
	if start > end || start > len(src) {
		return ""
	}
	if end > len(src) {
		end = len(src)
	}
	return strings.TrimRight(string(src[start:end]), "\r\n")
}

// objectLocation mirrors identLocation but for a types.Object's
// declaration position. The identifier length is recovered from the
// object's Name so we can still report a useful EndOffset for the
// declaration site (handy for rename).
func objectLocation(obj types.Object, loaded *loadedPackages) domain.Location {
	if obj == nil {
		return domain.Location{}
	}
	pos := loaded.fset.Position(obj.Pos())
	if pos.Filename == "" {
		return domain.Location{}
	}
	src, _ := os.ReadFile(pos.Filename)
	line := lineTextAtOffset(src, buildLineStarts(src), pos.Offset)
	return domain.Location{
		File:      pos.Filename,
		Line:      pos.Line,
		Column:    pos.Column,
		Offset:    pos.Offset,
		EndOffset: pos.Offset + len(obj.Name()),
		LineText:  line,
	}
}

// sortLocations sorts by file, then line, then column.
func sortLocations(locs []domain.Location) {
	sort.Slice(locs, func(i, j int) bool {
		if locs[i].File != locs[j].File {
			return locs[i].File < locs[j].File
		}
		if locs[i].Line != locs[j].Line {
			return locs[i].Line < locs[j].Line
		}
		return locs[i].Column < locs[j].Column
	})
}

// symbolRefFromObject projects a resolved types.Object back into the
// domain SymbolRef so callers see the canonical receiver/package the
// loader resolved (even if their input was terse).
func symbolRefFromObject(obj types.Object, pkg *packages.Package) domain.SymbolRef {
	ref := domain.SymbolRef{Name: obj.Name()}
	if pkg != nil {
		ref.Package = pkg.PkgPath
	}
	if fn, ok := obj.(*types.Func); ok {
		if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
			ref.Receiver = receiverTypeName(sig.Recv().Type())
		}
	}
	return ref
}

// classifyObject returns a short string tag matching the constants
// used in the OutlineEntry kind field.
func classifyObject(obj types.Object) string {
	switch o := obj.(type) {
	case *types.Func:
		if sig, ok := o.Type().(*types.Signature); ok && sig.Recv() != nil {
			return "method"
		}
		return "func"
	case *types.TypeName:
		return "type"
	case *types.Var:
		if o.IsField() {
			return "field"
		}
		return "var"
	case *types.Const:
		return "const"
	case *types.PkgName:
		return "package"
	}
	return "symbol"
}

// relativizeLocation rewrites loc.File to a path relative to moduleRoot
// when the location lives under that root. Used so module-scoped lookups
// return paths consistent with FindSymbols (relative, no version marker).
func relativizeLocation(loc *domain.Location, moduleRoot string) {
	if moduleRoot == "" || loc == nil || loc.File == "" {
		return
	}
	if rel, err := filepath.Rel(moduleRoot, loc.File); err == nil && !strings.HasPrefix(rel, "..") {
		loc.File = rel
	}
}
