package main

import (
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

var (
	// ErrArchitectureViolation indicates that the workspace contains imports
	// that violate its configured architecture rules.
	ErrArchitectureViolation = errors.New("gopls-guard: architecture boundary violation")
)

// lspPosition is a zero-based position in an LSP document.
type lspPosition struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

// lspRange is a half-open source range in an LSP document.
type lspRange struct {
	Start lspPosition `json:"start"`
	End   lspPosition `json:"end"`
}

type Diagnostic struct {
	// Range is the zero-based source range of the import that violates a rule.
	Range lspRange `json:"range"`
	// Severity is the LSP diagnostic severity; architecture violations use 1 (Error).
	Severity int `json:"severity"` // 1 = Error
	// Source identifies the diagnostic producer.
	Source string `json:"source"`
	// Message explains the violated architecture rule.
	Message string `json:"message"`
}

// CheckContent parses Go imports in src and reports imports rejected by rules.
//
// workspaceRoot and filePath identify the workspace and source file for rule
// matching. A nil rules value, or source that cannot currently be parsed, yields
// no diagnostics.
func CheckContent(workspaceRoot, filePath string, src []byte, rules *RuleConfig) []Diagnostic {
	if rules == nil {
		return nil
	}

	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filePath, src, parser.ImportsOnly)
	if err != nil {
		// Ignore transient syntax errors while the user is mid-edit in the buffer.
		return nil
	}

	var diags []Diagnostic
	for _, imp := range f.Imports {
		importPath := strings.Trim(imp.Path.Value, `"`)
		allowed, reason := rules.EvaluateImport(workspaceRoot, filePath, importPath)
		if allowed {
			continue
		}

		start := fset.Position(imp.Pos())
		end := fset.Position(imp.End())
		diags = append(diags, Diagnostic{
			Range: lspRange{
				Start: lspPosition{Line: max(0, start.Line-1), Character: max(0, start.Column-1)},
				End:   lspPosition{Line: max(0, end.Line-1), Character: max(0, end.Column-1)},
			},
			Severity: 1,
			Source:   "gopls-guard",
			Message:  reason,
		})
	}

	return diags
}

// RunCLICheck loads goarch.json from rootDir and checks Go files beneath it.
//
// It returns an error wrapping ErrArchitectureViolation when any rule is
// violated, or an I/O/configuration error if the workspace cannot be checked.
func RunCLICheck(rootDir string) error {
	store := NewRuleStore(rootDir)
	rules, err := store.Load()
	if err != nil {
		return err
	}

	var totalViolations int
	walkErr := filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "vendor", "node_modules", "bin":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}

		src, readErr := os.ReadFile(path)
		if readErr != nil {
			return fmt.Errorf("read %s: %w", path, readErr)
		}

		diags := CheckContent(rootDir, path, src, rules)
		for _, diag := range diags {
			rel, relErr := filepath.Rel(rootDir, path)
			if relErr != nil {
				rel = path
			}
			fmt.Printf("%s:%d:%d: %s\n", rel, diag.Range.Start.Line+1, diag.Range.Start.Character+1, diag.Message)
			totalViolations++
		}
		return nil
	})
	if walkErr != nil {
		return walkErr
	}

	if totalViolations > 0 {
		return fmt.Errorf("%w: found %d violation(s)", ErrArchitectureViolation, totalViolations)
	}
	return nil
}
