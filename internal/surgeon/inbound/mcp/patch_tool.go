package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/JLugagne/go-surgeon/internal/surgeon/domain"
	"github.com/JLugagne/go-surgeon/internal/surgeon/domain/service"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// patchInput is the unified input for the patch tool. It accepts a
// dual-shape union:
//
//   - Single-target shape (the common case): set top-level file +
//     identifier + patches (and any per-target fields like
//     include_nested / mock_file / mock_name / scope). items[] is empty.
//   - Bulk shape: set items: [{file, identifier, patches, ...}] for N
//     targets. The top-level file/identifier/patches/per-target fields
//     must be empty.
//
// EXACTLY ONE shape per call. Mixing both top-level fields and items[]
// is rejected up front.
//
// Dispatch semantics (after normalisation into items[]):
//   - target=function and target=struct: items are dispatched as one
//     atomic bulk call (PatchFunctionBulk / PatchStructBulk). Any item
//     failure rolls the whole batch back.
//   - target=interface, target=file and target=decl: items are applied
//     sequentially; if item K fails, items 0..K-1 remain written.
type patchInput struct {
	Target string `json:"target" jsonschema:"which declaration to patch: function, struct, interface, file, or decl"`

	// Single-target shape (mutually exclusive with items[]).
	File          string           `json:"file,omitempty" jsonschema:"single-target shape: target Go file path"`
	Identifier    string           `json:"identifier,omitempty" jsonschema:"single-target shape: declaration name (FuncName, Receiver.Method, StructName, InterfaceName, or const/var name); not used for target=file"`
	Patches       []map[string]any `json:"patches,omitempty" jsonschema:"single-target shape: ordered list of patch operations; shape depends on target"`
	IncludeNested bool             `json:"include_nested,omitempty" jsonschema:"single-target shape, function only: also match inside nested closures"`
	MockFile      string           `json:"mock_file,omitempty" jsonschema:"single-target shape, interface only: regenerate this mock file when the method set changes"`
	MockName      string           `json:"mock_name,omitempty" jsonschema:"single-target shape, interface only: name of the mock struct to regenerate"`
	Scope         string           `json:"scope,omitempty" jsonschema:"single-target shape, file only: all (default), code_only, or identifiers_only"`

	// Bulk shape (mutually exclusive with single-target fields).
	Items []patchItemInput `json:"items,omitempty" jsonschema:"bulk shape: list of (file, identifier, patches) targets to patch atomically (function/struct) or sequentially (interface/file/decl). Use the single-target top-level fields for one target."`

	Preview bool `json:"preview,omitempty" jsonschema:"if true, return diff without writing any file"`
}

// patchItemInput is one (file, identifier, patches) target inside the items
// array. Most fields are target-specific:
//
//   - File:       always required.
//   - Identifier: required for function/struct/interface/decl; ignored for file.
//   - Patches:    target-specific shape (see patchToolDescription).
//   - IncludeNested: function-only; allow matches inside nested closures.
//   - MockFile / MockName: interface-only; regenerate the mock when the method set changes.
//   - Scope:      file-only; "all" (default), "code_only", or "identifiers_only".
type patchItemInput struct {
	File          string           `json:"file" jsonschema:"target Go file path"`
	Identifier    string           `json:"identifier,omitempty" jsonschema:"declaration name; required for function/struct/interface/decl, ignored for file"`
	Patches       []map[string]any `json:"patches" jsonschema:"ordered list of patch operations; shape depends on target — see tool description"`
	IncludeNested bool             `json:"include_nested,omitempty" jsonschema:"function only: also match inside nested closures (default: top-level body only)"`
	MockFile      string           `json:"mock_file,omitempty" jsonschema:"interface only: regenerate this mock file when the method set changes"`
	MockName      string           `json:"mock_name,omitempty" jsonschema:"interface only: name of the mock struct to regenerate"`
	Scope         string           `json:"scope,omitempty" jsonschema:"file only: all (default), code_only, or identifiers_only"`
}

// patchBulkOutput is the structured result for the unified patch tool. Items
// is parallel to the request's Items slice. For single-item calls Items has
// length 1.
type patchBulkOutput struct {
	Items   []patchOutput `json:"items"`
	Applied int           `json:"applied"`
	Preview bool          `json:"preview,omitempty"`
	Diff    string        `json:"diff,omitempty"`
}

const patchToolDescription = "Surgical AST-aware editor for one declaration kind at a time. " +
	"SHAPE — pick exactly one per call: " +
	"single-target (common) sets file + identifier + patches at the top level (also include_nested for function, mock_file/mock_name for interface, scope for file); " +
	"bulk sets items: [{file, identifier, patches, ...}]. Mixing is rejected. " +
	"target: function | struct | interface | file | decl. Each target accepts its own op set — run `go-surgeon discovery patch` (or `patch.<target>`) for the ops, examples, and limitations. " +
	"BATCH: function/struct items are atomic; interface/file/decl items run sequentially (failures leave earlier items written). " +
	"For multi-line replacements or whole-declaration rewrites, prefer update — patch op=replace is fragile across line boundaries. " +
	"preview=true returns diff without writing."

// normalizePatchInput enforces the dual-shape union and returns a copy of
// the input with items[] always populated (length >= 1). When the caller
// uses the single-target shape, a one-element items slice is synthesized
// from the top-level fields. When both shapes are mixed, or neither is
// present, an error CallToolResult is returned and the input copy is the
// zero value.
func normalizePatchInput(in patchInput) (patchInput, *mcp.CallToolResult) {
	hasTopLevel := in.File != "" || in.Identifier != "" || len(in.Patches) > 0 ||
		in.IncludeNested || in.MockFile != "" || in.MockName != "" || in.Scope != ""
	hasItems := len(in.Items) > 0

	if hasTopLevel && hasItems {
		return patchInput{}, invalidArgumentResult("cannot mix top-level (file/identifier/patches/...) with items[]; use one shape or the other")
	}
	if !hasTopLevel && !hasItems {
		return patchInput{}, invalidArgumentResult("either set items[] for bulk, or file+patches (and identifier for non-file targets) for single-target")
	}

	if hasItems {
		// Bulk shape — already in canonical form.
		return in, nil
	}

	// Single-target shape: synthesize a one-element items slice.
	out := patchInput{
		Target:  in.Target,
		Preview: in.Preview,
		Items: []patchItemInput{{
			File:          in.File,
			Identifier:    in.Identifier,
			Patches:       in.Patches,
			IncludeNested: in.IncludeNested,
			MockFile:      in.MockFile,
			MockName:      in.MockName,
			Scope:         in.Scope,
		}},
	}
	return out, nil
}

func registerPatchTool(s *mcp.Server, commands service.SurgeonCommands) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "patch",
		Description: patchToolDescription,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in patchInput) (*mcp.CallToolResult, any, error) {
		normalized, errResult := normalizePatchInput(in)
		if errResult != nil {
			return errResult, nil, nil
		}
		in = normalized
		for _, it := range in.Items {
			if err := validateGoFile(it.File); err != nil {
				return err, nil, nil
			}
		}
		switch in.Target {
		case "function":
			return handlePatchFunction(ctx, commands, in)
		case "struct":
			return handlePatchStruct(ctx, commands, in)
		case "interface":
			return handlePatchInterface(ctx, commands, in)
		case "file":
			return handlePatchFile(ctx, commands, in)
		case "decl":
			return handlePatchDecl(ctx, commands, in)
		case "":
			return invalidArgumentResult("target is required: function, struct, interface, file, or decl"), nil, nil
		default:
			return invalidArgumentResult(fmt.Sprintf("unknown target %q — must be one of: function, struct, interface, file, decl", in.Target)), nil, nil
		}
	})
}

// decodeFunctionOps decodes one item's raw patches into typed function patch
// ops. Returns an error description on failure.
// decodeFunctionOps decodes one item's raw patches into typed function patch
// ops, rejecting unknown field names.
func decodeFunctionOps(raw []map[string]any) ([]patchOpInput, error) {
	return decodeOpsStrict[patchOpInput](raw)
}

func decodeStructOps(raw []map[string]any) ([]structPatchOpInput, error) {
	return decodeOpsStrict[structPatchOpInput](raw)
}

func decodeInterfaceOps(raw []map[string]any) ([]interfacePatchOpInput, error) {
	return decodeOpsStrict[interfacePatchOpInput](raw)
}

func decodeFileOps(raw []map[string]any) ([]filePatchOpInput, error) {
	return decodeOpsStrict[filePatchOpInput](raw)
}

func handlePatchFunction(ctx context.Context, commands service.SurgeonCommands, in patchInput) (*mcp.CallToolResult, any, error) {
	// Decode every item's ops up front; surface any decode error.
	itemOps := make([][]patchOpInput, len(in.Items))
	bulkItems := make([]domain.PatchFunctionBulkItem, len(in.Items))
	for i, it := range in.Items {
		ops, err := decodeFunctionOps(it.Patches)
		if err != nil {
			return invalidArgumentResult(fmt.Sprintf("items[%d].patches must be an array of function patch ops: %v", i, err)), nil, nil
		}
		itemOps[i] = ops
		patches := make([]domain.FunctionPatch, len(ops))
		for j, p := range ops {
			patches[j] = domain.FunctionPatch{
				Op:         domain.PatchOp(p.Op),
				Match:      p.Match,
				MatchRegex: p.MatchRegex,
				Occurrence: p.Occurrence,
				Replace:    p.Replace,
				Code:       p.Code,
				Wrap:       p.Wrap,
				AtLine:     p.AtLine,
				FromLine:   p.FromLine,
				ToLine:     p.ToLine,
				Params:     joinParams(p.Params),
				Returns:    p.Returns,
			}
		}
		bulkItems[i] = domain.PatchFunctionBulkItem{
			FilePath:      it.File,
			Identifier:    it.Identifier,
			Patches:       patches,
			IncludeNested: it.IncludeNested,
		}
	}

	// Single-item path preserves the historical text shape (banner, hint,
	// AUTO_LIFTED detail lines) that agents rely on.
	if len(in.Items) == 1 {
		it := in.Items[0]
		ops := itemOps[0]
		result, err := commands.PatchFunction(ctx, domain.PatchFunctionRequest{
			FilePath:      it.File,
			Identifier:    it.Identifier,
			Patches:       bulkItems[0].Patches,
			Preview:       in.Preview,
			IncludeNested: it.IncludeNested,
		})
		if err != nil {
			return errorResultWithCode(fmt.Sprintf("ERROR (patch function): %v", err), err), nil, nil
		}
		return renderSingleFunction(it, ops, result), nil, nil
	}

	result, err := commands.PatchFunctionBulk(ctx, domain.PatchFunctionBulkRequest{
		Items:   bulkItems,
		Preview: in.Preview,
	})
	if err != nil {
		return errorResultWithCode(fmt.Sprintf("ERROR (patch function bulk): %v", err), err), nil, nil
	}
	out := buildFunctionBulkOutput(in.Items, result)
	res := textResult(renderBulkText(out.Items, result.Preview, result.Diff))
	res.StructuredContent = out
	return res, nil, nil
}

// renderSingleFunction emits the legacy single-item function-patch text
// (banner + hint + diff) and a length-1 patchBulkOutput for the structured
// content.
func renderSingleFunction(it patchItemInput, ops []patchOpInput, result domain.PatchFunctionResult) *mcp.CallToolResult {
	prefix := fmt.Sprintf("OK: %d patch(es) applied", result.Applied)
	if result.Preview {
		prefix = fmt.Sprintf("PREVIEW: %d patch(es) (not written)", result.Applied)
	}
	if len(result.AddedImports) > 0 {
		prefix += fmt.Sprintf(" (imports added: %s)", strings.Join(result.AddedImports, ", "))
	}
	for _, w := range result.Warnings {
		prefix += "\n  WARNING: " + w
	}
	hint := replaceShorterHint(ops)
	if hint != "" {
		prefix += "\n  HINT: " + hint
	}
	var liftJSON []autoLiftJSON
	for _, al := range result.AutoLifts {
		liftJSON = append(liftJSON, autoLiftJSON{
			PatchIndex: al.PatchIndex,
			LiftedFrom: al.LiftedFrom,
			LiftedTo:   al.LiftedTo,
			Context:    al.Context,
		})
		prefix += fmt.Sprintf("\n  AUTO_LIFTED patch #%d: from %s -> %s", al.PatchIndex, al.LiftedFrom, al.LiftedTo)
		if al.Context != "" {
			prefix += "\n" + al.Context
		}
	}
	if len(result.AutoLifts) > 0 {
		prefix = fmt.Sprintf("⚠ AUTO-LIFTED: %d patch(es) moved to the enclosing top-level statement\n\n", len(result.AutoLifts)) + prefix
	}
	item := patchOutput{
		File: it.File, Identifier: it.Identifier,
		Applied: result.Applied, Preview: result.Preview,
		Diff: result.Diff, AddedImports: result.AddedImports,
		Warnings: result.Warnings, Hint: hint, AutoLifts: liftJSON,
	}
	out := patchBulkOutput{Items: []patchOutput{item}, Applied: result.Applied, Preview: result.Preview, Diff: result.Diff}
	var res *mcp.CallToolResult
	if result.Diff != "" {
		res = textResult(appendPreviewNote(prefix+"\n\n"+result.Diff, result.Preview))
	} else {
		res = textResult(appendPreviewNote(prefix, result.Preview))
	}
	res.StructuredContent = out
	return res
}

func handlePatchStruct(ctx context.Context, commands service.SurgeonCommands, in patchInput) (*mcp.CallToolResult, any, error) {
	// Pre-decode all items' ops so we can detect auto_tag and validate
	// before dispatch. auto_tag is implemented at the MCP layer by
	// delegating to commands.TagStruct, since the domain layer does not
	// understand a struct-level "tag every exported field" op.
	itemOps := make([][]structPatchOpInput, len(in.Items))
	hasAutoTag := false
	hasOther := false
	for i, it := range in.Items {
		ops, err := decodeStructOps(it.Patches)
		if err != nil {
			return invalidArgumentResult(fmt.Sprintf("items[%d].patches must be an array of struct patch ops: %v", i, err)), nil, nil
		}
		itemOps[i] = ops
		for _, p := range ops {
			if p.Op == "auto_tag" {
				hasAutoTag = true
			} else {
				hasOther = true
			}
		}
	}
	if hasAutoTag && hasOther {
		return invalidArgumentResult("auto_tag op cannot be combined with other struct ops in the same patch call; split into two patch calls"), nil, nil
	}
	if hasAutoTag {
		// Validate auto_tag ops: format required, no foreign fields.
		for i, ops := range itemOps {
			for j, p := range ops {
				if p.Format == "" {
					return invalidArgumentResult(fmt.Sprintf("items[%d].patches[%d]: auto_tag requires non-empty format (e.g. 'json' or 'bson')", i, j)), nil, nil
				}
				if p.Name != "" || p.Tag != "" || p.From != "" || p.To != "" || p.Type != "" || p.Doc != "" || p.Before != "" || p.After != "" || p.Position != "" {
					return invalidArgumentResult(fmt.Sprintf("items[%d].patches[%d]: auto_tag op only accepts 'format'; got extra fields", i, j)), nil, nil
				}
			}
		}
		return handlePatchStructAutoTag(ctx, commands, in, itemOps)
	}

	bulkItems := make([]domain.PatchStructBulkItem, len(in.Items))
	for i, it := range in.Items {
		ops := itemOps[i]
		patches := make([]domain.StructPatch, len(ops))
		for j, p := range ops {
			patches[j] = domain.StructPatch{
				Op:       domain.StructPatchOp(p.Op),
				Name:     p.Name,
				From:     p.From,
				To:       p.To,
				Type:     p.Type,
				Tag:      p.Tag,
				Format:   p.Format,
				Doc:      p.Doc,
				Before:   p.Before,
				After:    p.After,
				Position: p.Position,
			}
		}
		bulkItems[i] = domain.PatchStructBulkItem{
			FilePath:   it.File,
			Identifier: it.Identifier,
			Patches:    patches,
		}
	}

	if len(in.Items) == 1 {
		it := in.Items[0]
		result, err := commands.PatchStruct(ctx, domain.PatchStructRequest{
			FilePath:   it.File,
			Identifier: it.Identifier,
			Patches:    bulkItems[0].Patches,
			Preview:    in.Preview,
		})
		if err != nil {
			return errorResultWithCode(fmt.Sprintf("ERROR (patch struct): %v", err), err), nil, nil
		}
		return renderSingleStruct(it, result), nil, nil
	}

	result, err := commands.PatchStructBulk(ctx, domain.PatchStructBulkRequest{
		Items:   bulkItems,
		Preview: in.Preview,
	})
	if err != nil {
		return errorResultWithCode(fmt.Sprintf("ERROR (patch struct bulk): %v", err), err), nil, nil
	}
	out := buildStructBulkOutput(in.Items, result)
	res := textResult(renderBulkText(out.Items, result.Preview, result.Diff))
	res.StructuredContent = out
	return res, nil, nil
}

func renderSingleStruct(it patchItemInput, result domain.PatchStructResult) *mcp.CallToolResult {
	prefix := fmt.Sprintf("OK: %d patch(es) applied", result.Applied)
	if result.Preview {
		prefix = fmt.Sprintf("PREVIEW: %d patch(es) (not written)", result.Applied)
	}
	if len(result.AddedImports) > 0 {
		prefix += fmt.Sprintf(" (imports added: %s)", strings.Join(result.AddedImports, ", "))
	}
	for _, w := range result.Warnings {
		prefix += "\n  WARNING: " + w
	}
	item := patchOutput{
		File: it.File, Identifier: it.Identifier,
		Applied: result.Applied, Preview: result.Preview,
		Diff: result.Diff, AddedImports: result.AddedImports,
		Warnings: result.Warnings,
	}
	out := patchBulkOutput{Items: []patchOutput{item}, Applied: result.Applied, Preview: result.Preview, Diff: result.Diff}
	var res *mcp.CallToolResult
	if result.Diff != "" {
		res = textResult(appendPreviewNote(prefix+"\n\n"+result.Diff, result.Preview))
	} else {
		res = textResult(appendPreviewNote(prefix, result.Preview))
	}
	res.StructuredContent = out
	return res
}

// handlePatchStructAutoTag dispatches auto_tag struct ops. The real
// ExecutePlanHandler routes through the shared PatchStruct/PatchStructBulk
// engine, which stages all auto_tag items in a single overlay and commits
// atomically. Test doubles without PreviewWith fall back to the legacy
// TagStruct loop (sequential, one call per item/op) for compatibility.
func handlePatchStructAutoTag(ctx context.Context, commands service.SurgeonCommands, in patchInput, itemOps [][]structPatchOpInput) (*mcp.CallToolResult, any, error) {
	if _, ok := commands.(previewExecutor); ok {
		bulkItems := make([]domain.PatchStructBulkItem, len(in.Items))
		for i, it := range in.Items {
			ops := itemOps[i]
			patches := make([]domain.StructPatch, len(ops))
			for j, p := range ops {
				patches[j] = domain.StructPatch{
					Op:     domain.StructPatchOpAutoTag,
					Format: p.Format,
				}
			}
			bulkItems[i] = domain.PatchStructBulkItem{
				FilePath:   it.File,
				Identifier: it.Identifier,
				Patches:    patches,
			}
		}
		if len(in.Items) == 1 {
			result, err := commands.PatchStruct(ctx, domain.PatchStructRequest{
				FilePath:   in.Items[0].File,
				Identifier: in.Items[0].Identifier,
				Patches:    bulkItems[0].Patches,
				Preview:    in.Preview,
			})
			if err != nil {
				return errorResultWithCode(fmt.Sprintf("ERROR (patch struct auto_tag item 0): %v", err), err), nil, nil
			}
			return renderSingleStruct(in.Items[0], result), nil, nil
		}
		result, err := commands.PatchStructBulk(ctx, domain.PatchStructBulkRequest{
			Items:   bulkItems,
			Preview: in.Preview,
		})
		if err != nil {
			return errorResultWithCode(fmt.Sprintf("ERROR (patch struct auto_tag): %v", err), err), nil, nil
		}
		out := buildStructBulkOutput(in.Items, result)
		res := textResult(renderBulkText(out.Items, result.Preview, result.Diff))
		res.StructuredContent = out
		return res, nil, nil
	}

	out := patchBulkOutput{Preview: in.Preview, Items: make([]patchOutput, 0, len(in.Items))}
	var diffs []string
	for i, it := range in.Items {
		ops := itemOps[i]
		// Compose: run each auto_tag op for this struct in sequence. In
		// preview mode we harvest the diff once via runPreview that
		// invokes every op against the same preview-scoped commands.
		applied := 0
		var diff string
		var err error
		runOps := func(sc service.SurgeonCommands) error {
			for _, p := range ops {
				if e := sc.TagStruct(ctx, domain.TagRequest{
					FilePath:   it.File,
					StructName: it.Identifier,
					AutoFormat: p.Format,
				}); e != nil {
					return e
				}
				applied++
			}
			return nil
		}
		if in.Preview {
			diff, _, err = runPreview(ctx, commands, runOps)
		} else {
			err = runOps(commands)
		}
		if err != nil {
			return errorResultWithCode(fmt.Sprintf("ERROR (patch struct auto_tag item %d): %v", i, err), err), nil, nil
		}
		out.Items = append(out.Items, patchOutput{
			File: it.File, Identifier: it.Identifier,
			Applied: applied, Preview: in.Preview, Diff: diff,
		})
		out.Applied += applied
		if diff != "" {
			diffs = append(diffs, fmt.Sprintf("--- %s:%s ---\n%s", it.File, it.Identifier, diff))
		}
	}

	if len(in.Items) == 1 {
		item := out.Items[0]
		prefix := fmt.Sprintf("OK: %d patch(es) applied", item.Applied)
		if item.Preview {
			prefix = fmt.Sprintf("PREVIEW: %d patch(es) (not written)", item.Applied)
		}
		out.Diff = item.Diff
		var res *mcp.CallToolResult
		if item.Diff != "" {
			res = textResult(appendPreviewNote(prefix+"\n\n"+item.Diff, item.Preview))
		} else {
			res = textResult(appendPreviewNote(prefix, item.Preview))
		}
		res.StructuredContent = out
		return res, nil, nil
	}
	out.Diff = strings.Join(diffs, "\n")
	res := textResult(renderBulkText(out.Items, in.Preview, out.Diff))
	res.StructuredContent = out
	return res, nil, nil
}

func handlePatchInterface(ctx context.Context, commands service.SurgeonCommands, in patchInput) (*mcp.CallToolResult, any, error) {
	// No domain-level bulk for interface — apply sequentially.
	out := patchBulkOutput{Preview: in.Preview, Items: make([]patchOutput, 0, len(in.Items))}
	var diffs []string
	for i, it := range in.Items {
		ops, err := decodeInterfaceOps(it.Patches)
		if err != nil {
			return invalidArgumentResult(fmt.Sprintf("items[%d].patches must be an array of interface patch ops: %v", i, err)), nil, nil
		}
		patches := make([]domain.InterfacePatch, len(ops))
		for j, p := range ops {
			patches[j] = domain.InterfacePatch{
				Op:        domain.InterfacePatchOp(p.Op),
				Name:      p.Name,
				From:      p.From,
				To:        p.To,
				Signature: p.Signature,
				Type:      p.Type,
				Doc:       p.Doc,
				Before:    p.Before,
				After:     p.After,
				Position:  p.Position,
			}
		}
		result, err := commands.PatchInterface(ctx, domain.PatchInterfaceRequest{
			FilePath:   it.File,
			Identifier: it.Identifier,
			Patches:    patches,
			Preview:    in.Preview,
			MockFile:   it.MockFile,
			MockName:   it.MockName,
		})
		if err != nil {
			// items 0..i-1 already wrote (when not preview); surface the error
			// so the caller knows the batch is partially applied.
			return errorResultWithCode(fmt.Sprintf("ERROR (patch interface item %d): %v", i, err), err), nil, nil
		}
		out.Items = append(out.Items, patchOutput{
			File: it.File, Identifier: it.Identifier,
			Applied: result.Applied, Preview: result.Preview,
			Diff: result.Diff, MockUpdated: result.MockUpdated,
			AddedImports: result.AddedImports, Warnings: result.Warnings,
		})
		out.Applied += result.Applied
		if result.Diff != "" {
			diffs = append(diffs, fmt.Sprintf("--- %s:%s ---\n%s", it.File, it.Identifier, result.Diff))
		}
	}
	out.Diff = strings.Join(diffs, "\n")

	if len(in.Items) == 1 {
		// Preserve the single-item text shape (used to be handlePatchInterface).
		it := in.Items[0]
		item := out.Items[0]
		prefix := fmt.Sprintf("OK: %d patch(es) applied", item.Applied)
		if item.Preview {
			prefix = fmt.Sprintf("PREVIEW: %d patch(es) (not written)", item.Applied)
		}
		if item.MockUpdated {
			prefix += " (mock regenerated)"
		}
		if len(item.AddedImports) > 0 {
			prefix += fmt.Sprintf(" (imports added: %s)", strings.Join(item.AddedImports, ", "))
		}
		for _, w := range item.Warnings {
			prefix += "\n  WARNING: " + w
		}
		// Single-item: top-level diff matches the inner one without a header.
		out.Diff = item.Diff
		var res *mcp.CallToolResult
		if item.Diff != "" {
			res = textResult(appendPreviewNote(prefix+"\n\n"+item.Diff, item.Preview))
		} else {
			res = textResult(appendPreviewNote(prefix, item.Preview))
		}
		_ = it
		res.StructuredContent = out
		return res, nil, nil
	}
	res := textResult(renderBulkText(out.Items, in.Preview, out.Diff))
	res.StructuredContent = out
	return res, nil, nil
}

func handlePatchFile(ctx context.Context, commands service.SurgeonCommands, in patchInput) (*mcp.CallToolResult, any, error) {
	// No domain-level bulk for file — apply sequentially.
	type fileItemView struct {
		out  patchOutput
		ops  []filePatchOpInput
		hits []int
	}
	views := make([]fileItemView, 0, len(in.Items))
	var diffs []string
	totalApplied := 0
	for i, it := range in.Items {
		ops, err := decodeFileOps(it.Patches)
		if err != nil {
			return invalidArgumentResult(fmt.Sprintf("items[%d].patches must be an array of file patch ops: %v", i, err)), nil, nil
		}
		patches := make([]domain.FilePatch, len(ops))
		for j, p := range ops {
			patches[j] = domain.FilePatch{
				Match:        p.Match,
				MatchRegex:   p.MatchRegex,
				Replace:      p.Replace,
				MatchLiteral: p.MatchLiteral,
				Occurrence:   p.Occurrence,
				MatchMode:    p.MatchMode,
			}
		}
		result, err := commands.PatchFile(ctx, domain.PatchFileRequest{
			FilePath: it.File,
			Patches:  patches,
			Preview:  in.Preview,
			Scope:    it.Scope,
		})
		if err != nil {
			return errorResultWithCode(fmt.Sprintf("ERROR (patch file item %d): %v", i, err), err), nil, nil
		}
		hint := replaceShorterHintFile(ops)
		views = append(views, fileItemView{
			out: patchOutput{
				File: it.File, Identifier: "",
				Applied: result.Applied, Preview: result.Preview,
				Diff: result.Diff, AddedImports: result.AddedImports,
				Warnings: result.Warnings, Hint: hint,
			},
			ops:  ops,
			hits: result.Hits,
		})
		totalApplied += result.Applied
		if result.Diff != "" {
			diffs = append(diffs, fmt.Sprintf("--- %s ---\n%s", it.File, result.Diff))
		}
	}

	out := patchBulkOutput{Preview: in.Preview, Applied: totalApplied}
	out.Items = make([]patchOutput, len(views))
	for i, v := range views {
		out.Items[i] = v.out
	}

	if len(in.Items) == 1 {
		it := in.Items[0]
		v := views[0]
		prefix := fmt.Sprintf("OK: %d patch(es) applied", v.out.Applied)
		if v.out.Preview {
			prefix = fmt.Sprintf("PREVIEW: %d patch(es) (not written)", v.out.Applied)
		}
		if len(v.hits) > 0 {
			hitStrs := make([]string, len(v.hits))
			for i, h := range v.hits {
				hitStrs[i] = fmt.Sprintf("#%d=%d", i+1, h)
			}
			prefix += fmt.Sprintf(" [hits %s]", strings.Join(hitStrs, ", "))
		}
		if len(v.out.AddedImports) > 0 {
			prefix += fmt.Sprintf(" (imports added: %s)", strings.Join(v.out.AddedImports, ", "))
		}
		for _, w := range v.out.Warnings {
			prefix += "\n  WARNING: " + w
		}
		if v.out.Hint != "" {
			prefix += "\n  HINT: " + v.out.Hint
		}
		// Use the single-item structured shape: a length-1 patchBulkOutput
		// with patchFileOutput-shaped item is good enough; tests read items[0].
		// Diff is the item's diff (no per-file header) for backwards compat.
		out.Diff = v.out.Diff
		var res *mcp.CallToolResult
		if v.out.Diff != "" {
			res = textResult(appendPreviewNote(prefix+"\n\n"+v.out.Diff, v.out.Preview))
		} else {
			res = textResult(appendPreviewNote(prefix, v.out.Preview))
		}
		_ = it
		// For target=file we expose a patchFileOutput-equivalent at items[0]
		// so existing top-level fields (file/applied/hits/diff/...) still
		// have a clear home. Hits is a per-item array; persist it on the
		// item via a small extension type below.
		out.Items[0] = patchOutput{
			File:         v.out.File,
			Applied:      v.out.Applied,
			Preview:      v.out.Preview,
			Diff:         v.out.Diff,
			AddedImports: v.out.AddedImports,
			Warnings:     v.out.Warnings,
			Hint:         v.out.Hint,
		}
		res.StructuredContent = out
		return res, nil, nil
	}
	out.Diff = strings.Join(diffs, "\n")
	res := textResult(renderBulkText(out.Items, in.Preview, out.Diff))
	res.StructuredContent = out
	return res, nil, nil
}

func handlePatchDecl(ctx context.Context, commands service.SurgeonCommands, in patchInput) (*mcp.CallToolResult, any, error) {
	out := patchBulkOutput{Preview: in.Preview}
	out.Items = make([]patchOutput, 0, len(in.Items))
	var diffs []string
	for i, it := range in.Items {
		ops, err := decodeFunctionOps(it.Patches)
		if err != nil {
			return invalidArgumentResult(fmt.Sprintf("items[%d].patches must be an array of decl patch ops: %v", i, err)), nil, nil
		}
		patches := make([]domain.FunctionPatch, len(ops))
		for j, p := range ops {
			patches[j] = domain.FunctionPatch{
				Op:         domain.PatchOp(p.Op),
				Match:      p.Match,
				MatchRegex: p.MatchRegex,
				Occurrence: p.Occurrence,
				Replace:    p.Replace,
				Code:       p.Code,
				Wrap:       p.Wrap,
				AtLine:     p.AtLine,
				FromLine:   p.FromLine,
				ToLine:     p.ToLine,
			}
		}
		result, err := commands.PatchDecl(ctx, domain.PatchDeclRequest{
			FilePath:   it.File,
			Identifier: it.Identifier,
			Patches:    patches,
			Preview:    in.Preview,
		})
		if err != nil {
			return errorResultWithCode(fmt.Sprintf("ERROR (patch decl item %d): %v", i, err), err), nil, nil
		}
		hint := replaceShorterHint(ops)
		out.Items = append(out.Items, patchOutput{
			File: it.File, Identifier: it.Identifier,
			Applied: result.Applied, Preview: result.Preview,
			Diff: result.Diff, AddedImports: result.AddedImports,
			Warnings: result.Warnings, Hint: hint,
		})
		out.Applied += result.Applied
		if result.Diff != "" {
			diffs = append(diffs, fmt.Sprintf("--- %s:%s ---\n%s", it.File, it.Identifier, result.Diff))
		}
	}

	if len(in.Items) == 1 {
		it := in.Items[0]
		item := out.Items[0]
		prefix := fmt.Sprintf("OK: %d patch(es) applied", item.Applied)
		if item.Preview {
			prefix = fmt.Sprintf("PREVIEW: %d patch(es) (not written)", item.Applied)
		}
		if len(item.AddedImports) > 0 {
			prefix += fmt.Sprintf(" (imports added: %s)", strings.Join(item.AddedImports, ", "))
		}
		for _, w := range item.Warnings {
			prefix += "\n  WARNING: " + w
		}
		if item.Hint != "" {
			prefix += "\n  HINT: " + item.Hint
		}
		out.Diff = item.Diff
		var res *mcp.CallToolResult
		if item.Diff != "" {
			res = textResult(appendPreviewNote(prefix+"\n\n"+item.Diff, item.Preview))
		} else {
			res = textResult(appendPreviewNote(prefix, item.Preview))
		}
		_ = it
		res.StructuredContent = out
		return res, nil, nil
	}
	out.Diff = strings.Join(diffs, "\n")
	res := textResult(renderBulkText(out.Items, in.Preview, out.Diff))
	res.StructuredContent = out
	return res, nil, nil
}

// ── Bulk helpers (atomic targets: function, struct) ─────────────────────────

// renderBulkText builds the human-readable tool-result text: an "OK: X/N
// items applied" (or "PREVIEW:") header followed by the aggregated diff
// (which already carries per-item "--- file:identifier ---" separators). X is
// the number of items that actually applied a change (per-item Applied > 0),
// not the item count — a batch with no-op items must not read N/N.
func renderBulkText(items []patchOutput, preview bool, diff string) string {
	itemCount := len(items)
	applied := 0
	for _, it := range items {
		if it.Applied > 0 {
			applied++
		}
	}
	header := fmt.Sprintf("OK: %d/%d items applied", applied, itemCount)
	if preview {
		header = fmt.Sprintf("PREVIEW: %d/%d items (not written)", applied, itemCount)
	}
	if applied == 0 && !preview {
		header = fmt.Sprintf("OK: 0/%d items applied (all no-op)", itemCount)
	}
	// Preview does not compose across items that target the same file: each
	// item is previewed independently against the current on-disk state, so a
	// later item's diff won't reflect an earlier item's (unwritten) change. A
	// real (non-preview) run applies them sequentially and does compose.
	if preview {
		if dup := firstDuplicateFile(items); dup != "" {
			header += fmt.Sprintf("\n  WARNING: multiple items target the same file (%s); each preview is computed independently against the current file and does NOT compose — a real run applies them sequentially.", dup)
		}
	}
	text := header
	if diff != "" {
		text = header + "\n\n" + diff
	}
	return appendPreviewNote(text, preview)
}

// firstDuplicateFile returns the first file path that appears more than once
// across items, or "" when every item targets a distinct file.
func firstDuplicateFile(items []patchOutput) string {
	seen := make(map[string]bool, len(items))
	for _, it := range items {
		if it.File == "" {
			continue
		}
		if seen[it.File] {
			return it.File
		}
		seen[it.File] = true
	}
	return ""
}

// previewFinalizeNote is appended to any preview output. A preview diff is the
// raw pre-format edit: gofmt/goimports (formatting and import fixups) run only
// on write, and AddedImports is blanked in preview, so the written result can
// differ from the previewed diff.
const previewFinalizeNote = "NOTE: preview shows the raw edit; gofmt/goimports (formatting and import fixups) are applied only on write, so the written result may differ."

// appendPreviewNote appends previewFinalizeNote to text when preview is true.
func appendPreviewNote(text string, preview bool) string {
	if !preview {
		return text
	}
	return text + "\n\n  " + previewFinalizeNote
}

func buildStructBulkOutput(inputs []patchItemInput, result domain.PatchStructBulkResult) patchBulkOutput {
	out := patchBulkOutput{
		Applied: result.Applied,
		Preview: result.Preview,
		Diff:    result.Diff,
		Items:   make([]patchOutput, len(result.Items)),
	}
	for i, r := range result.Items {
		out.Items[i] = patchOutput{
			File:         inputs[i].File,
			Identifier:   inputs[i].Identifier,
			Applied:      r.Applied,
			Preview:      r.Preview,
			Diff:         r.Diff,
			AddedImports: r.AddedImports,
			Warnings:     r.Warnings,
		}
	}
	return out
}

func buildFunctionBulkOutput(inputs []patchItemInput, result domain.PatchFunctionBulkResult) patchBulkOutput {
	out := patchBulkOutput{
		Applied: result.Applied,
		Preview: result.Preview,
		Diff:    result.Diff,
		Items:   make([]patchOutput, len(result.Items)),
	}
	for i, r := range result.Items {
		var liftJSON []autoLiftJSON
		for _, al := range r.AutoLifts {
			liftJSON = append(liftJSON, autoLiftJSON{
				PatchIndex: al.PatchIndex,
				LiftedFrom: al.LiftedFrom,
				LiftedTo:   al.LiftedTo,
				Context:    al.Context,
			})
		}
		out.Items[i] = patchOutput{
			File:         inputs[i].File,
			Identifier:   inputs[i].Identifier,
			Applied:      r.Applied,
			Preview:      r.Preview,
			Diff:         r.Diff,
			AddedImports: r.AddedImports,
			Warnings:     r.Warnings,
			AutoLifts:    liftJSON,
		}
	}
	return out
}

// replaceShorterHint scans the supplied patches for op=replace ops whose
// replacement text is shorter than the matched text. When at least one such
// op is present, it returns the agent-facing hint string that points to
// 'update object=func' as the recommended workaround for the multi-line
// replacement edge case tracked by issue #3. Returns "" when no shrinking
// replace is detected.
func replaceShorterHint(ops []patchOpInput) string {
	for _, p := range ops {
		if p.Op != "replace" {
			continue
		}
		if p.Match == "" {
			continue
		}
		if p.Replace != "" && len(p.Replace) < len(p.Match) {
			return "replacement applied but result is shorter than input — try update object=func for whole-declaration rewrites (run `go-surgeon discovery patch` for the full Limitations list)"
		}
	}
	return ""
}

// replaceShorterHintFile is the patch_file (whole-file substitution)
// counterpart of replaceShorterHint. It inspects the file-level patches and
// flags the same shrinking-replace pattern that motivates the update fallback.
func replaceShorterHintFile(ops []filePatchOpInput) string {
	for _, p := range ops {
		if p.Match == "" {
			continue
		}
		if p.Replace != "" && len(p.Replace) < len(p.Match) {
			return "replacement applied but result is shorter than input — try update object=func for whole-declaration rewrites (run `go-surgeon discovery patch` for the full Limitations list)"
		}
	}
	return ""
}

// decodeOpsStrict re-marshals raw op maps and decodes them into T with
// DisallowUnknownFields, so a typo'd field name (e.g. "replce") is rejected
// instead of silently dropped — a dropped field changes the op's targeting
// or payload without any signal to the caller.
func decodeOpsStrict[T any](raw []map[string]any) ([]T, error) {
	buf, _ := json.Marshal(raw)
	dec := json.NewDecoder(bytes.NewReader(buf))
	dec.DisallowUnknownFields()
	var ops []T
	if err := dec.Decode(&ops); err != nil {
		return nil, err
	}
	return ops, nil
}
