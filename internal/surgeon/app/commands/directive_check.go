package commands

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"

	"github.com/JLugagne/go-surgeon/internal/surgeon/domain"
)

// checkDirectivesIntact verifies that no critical Go directives have been
// detached from their target declaration by a patch. Returns an error
// describing the first violation found, or nil if all directives are intact.
func checkDirectivesIntact(src []byte, filePath string) error {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filePath, src, parser.ParseComments)
	if err != nil {
		// If the source does not parse we cannot check directives; let the
		// caller's own parse/format validation catch this.
		return nil
	}

	// Build a CommentMap to know which comment groups are associated with
	// which AST nodes (declaration-adjacent comments).
	cmap := ast.NewCommentMap(fset, f, f.Comments)

	criticalPrefixes := []string{
		"//go:embed",
		"//go:generate",
		"//go:noescape",
		"//go:nosplit",
		"//go:linkname",
	}

	srcLines := strings.Split(string(src), "\n")

	// Build a map from declaration/spec start line to the node. A directive
	// inside a grouped declaration (e.g. var ( //go:embed ... )) is attached
	// by CommentMap to the *ast.ValueSpec, not the enclosing *ast.GenDecl,
	// so spec lines must be recognized as declaration targets too.
	declAtLine := make(map[int]ast.Node)
	for _, decl := range f.Decls {
		declAtLine[fset.Position(decl.Pos()).Line] = decl
		if gen, ok := decl.(*ast.GenDecl); ok {
			for _, spec := range gen.Specs {
				declAtLine[fset.Position(spec.Pos()).Line] = spec
			}
		}
	}

	for _, cg := range f.Comments {
		for _, c := range cg.List {
			directive := ""
			for _, prefix := range criticalPrefixes {
				if strings.HasPrefix(c.Text, prefix) {
					directive = prefix
					break
				}
			}
			if directive == "" {
				continue
			}

			// Stacked directives (several //go:embed lines) and trailing
			// comments in the same group are idiomatic and keep their
			// attachment — only group/declaration adjacency matters below.
			directiveLine := fset.Position(c.Pos()).Line

			// Find the declaration (or declaration spec) associated with this
			// comment group.
			var assocNode ast.Node
			for node := range cmap {
				switch node.(type) {
				case ast.Decl, ast.Spec:
				default:
					continue
				}
				if slices.Contains(cmap[node], cg) {
					assocNode = node
				}
				if assocNode != nil {
					break
				}
			}

			if assocNode == nil {
				// Not associated with any declaration: check for blank line
				// or non-declaration following the directive.
				nextLine := directiveLine + 1
				for nextLine-1 < len(srcLines) {
					line := strings.TrimSpace(srcLines[nextLine-1])
					if line == "" {
						return &domain.Error{
							Code: "PATCH_BREAKS_DIRECTIVE",
							Message: fmt.Sprintf(
								"patch would detach %s directive at line %d from its target declaration — insert code after the declaration, not between the directive and its target",
								directive, directiveLine,
							),
						}
					}
					if strings.HasPrefix(line, "//") {
						nextLine++
						continue
					}
					if _, ok := declAtLine[nextLine]; !ok {
						return &domain.Error{
							Code: "PATCH_BREAKS_DIRECTIVE",
							Message: fmt.Sprintf(
								"patch would detach %s directive at line %d from its target declaration — insert code after the declaration, not between the directive and its target",
								directive, directiveLine,
							),
						}
					}
					break
				}
			} else {
				// Associated with a declaration/spec: verify no blank line
				// between end of comment group and start of declaration.
				groupEndLine := fset.Position(cg.End()).Line
				declStartLine := fset.Position(assocNode.Pos()).Line
				if declStartLine != groupEndLine+1 {
					return &domain.Error{
						Code: "PATCH_BREAKS_DIRECTIVE",
						Message: fmt.Sprintf(
							"patch would detach %s directive at line %d from its target declaration — insert code after the declaration, not between the directive and its target",
							directive, directiveLine,
						),
					}
				}
			}
		}
	}

	return nil
}
