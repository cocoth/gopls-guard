package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var (
	// ErrWorkspaceRequired indicates that no usable workspace root is configured.
	ErrWorkspaceRequired = errors.New("gopls-guard: workspace root is required")
	// ErrConfigNotFound indicates that the workspace has no goarch.json file.
	ErrConfigNotFound = errors.New("gopls-guard: goarch.json not found")
	// ErrInvalidConfig indicates that goarch.json could not be read or parsed.
	ErrInvalidConfig = errors.New("gopls-guard: invalid goarch.json configuration")
)

// LayerRule forbids selected import paths in source files matching Files.
type LayerRule struct {
	// Name identifies the rule and is included in the default diagnostic message.
	Name string `json:"name"`
	// Files contains workspace-relative file glob patterns.
	Files []string `json:"files"`
	// DenyPrefixes lists import paths forbidden in matching files.
	DenyPrefixes []string `json:"denyPrefixes"`
	// Message optionally replaces the default diagnostic message.
	Message string `json:"message"`
}

// RuleConfig defines module boundaries and layer dependency rules for a workspace.
type RuleConfig struct {
	// ModulePath is the module directive from go.mod; it is inferred when empty.
	ModulePath string `json:"modulePath"`
	// ModulesDir is the workspace-relative directory containing feature modules.
	ModulesDir string `json:"modulesDir"`
	// PublicSubpackages lists subpackages that other modules may import.
	PublicSubpackages []string `json:"publicSubpackages"`
	// LayerRules contains import restrictions for selected source files.
	LayerRules []LayerRule `json:"layerRules"`
}

// RuleStore loads and caches the architecture rules for a workspace.
//
// Its methods are safe for concurrent use.
type RuleStore struct {
	mu            sync.RWMutex
	workspaceRoot string
	lastModTime   time.Time
	lastContent   [32]byte
	cfg           *RuleConfig
}

// NewRuleStore creates a rule store associated with root.
func NewRuleStore(root string) *RuleStore {
	return &RuleStore{workspaceRoot: root}
}

// SetWorkspace changes the workspace root and invalidates the cached config.
//
// An empty root is ignored.
func (s *RuleStore) SetWorkspace(root string) {
	if root == "" {
		return
	}
	s.mu.Lock()
	s.workspaceRoot = root
	s.lastModTime = time.Time{}
	s.lastContent = [32]byte{}
	s.cfg = nil
	s.mu.Unlock()
}

// Workspace returns the currently configured workspace root.
func (s *RuleStore) Workspace() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.workspaceRoot
}

// Load reads and caches goarch.json from the workspace root.
//
// It avoids re-reading an unchanged file based on its modification time and
// returns ErrWorkspaceRequired, ErrConfigNotFound, or ErrInvalidConfig when
// loading fails.
func (s *RuleStore) Load() (*RuleConfig, error) {
	return s.load(false)
}

// Reload forces goarch.json to be read even if its modification time is unchanged.
//
// The cache is updated for valid JSON. A missing file clears the cache, while a
// parse failure leaves the last valid configuration in place.
func (s *RuleStore) Reload() (*RuleConfig, error) {
	return s.load(true)
}

// load reads, validates, and optionally refreshes the cached workspace config.
func (s *RuleStore) load(force bool) (*RuleConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if strings.TrimSpace(s.workspaceRoot) == "" {
		return nil, ErrWorkspaceRequired
	}

	root, err := os.OpenRoot(s.workspaceRoot)
	if err != nil {
		return nil, fmt.Errorf("%w: open workspace %q: %w", ErrWorkspaceRequired, s.workspaceRoot, err)
	}
	defer func() { _ = root.Close() }()

	info, err := root.Stat("goarch.json")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.cfg = nil
			return nil, fmt.Errorf("%w in %q", ErrConfigNotFound, s.workspaceRoot)
		}
		return nil, fmt.Errorf("%w: stat goarch.json: %w", ErrInvalidConfig, err)
	}

	if !force && s.cfg != nil && info.ModTime().Equal(s.lastModTime) {
		return s.cfg, nil
	}

	raw, err := root.ReadFile("goarch.json")
	if err != nil {
		return nil, fmt.Errorf("%w: read goarch.json: %w", ErrInvalidConfig, err)
	}
	contentHash := sha256.Sum256(raw)
	if s.cfg != nil && contentHash == s.lastContent {
		s.lastModTime = info.ModTime()
		return s.cfg, nil
	}

	var parsed RuleConfig
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}

	if strings.TrimSpace(parsed.ModulePath) == "" {
		parsed.ModulePath = readModulePathFromGoMod(root)
	}
	parsed.ModulePath = strings.TrimSuffix(parsed.ModulePath, "/")

	parsed.ModulesDir = strings.Trim(filepath.ToSlash(parsed.ModulesDir), "/")
	if parsed.ModulesDir == "" {
		parsed.ModulesDir = "internal/modules"
	}

	s.cfg = &parsed
	s.lastModTime = info.ModTime()
	s.lastContent = contentHash
	return s.cfg, nil
}

// Get returns the active configuration for LSP processing.
//
// A missing configuration disables custom rules. If a changed config is
// invalid, the last successfully loaded configuration remains active.
func (s *RuleStore) Get() *RuleConfig {
	cfg, err := s.Load()
	if err != nil {
		if !errors.Is(err, ErrConfigNotFound) && !errors.Is(err, ErrWorkspaceRequired) {
			fmt.Fprintf(os.Stderr, "[gopls-guard] %v\n", err)
		}
		s.mu.RLock()
		cached := s.cfg
		s.mu.RUnlock()
		return cached
	}
	return cfg
}

// readModulePathFromGoMod returns the module directive from a go.mod file.
//
// It returns an empty string if the file cannot be read or has no module line.
func readModulePathFromGoMod(root *os.Root) string {
	raw, err := root.ReadFile("go.mod")
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(raw)) {
		line = strings.TrimSpace(line)
		if modPath, ok := strings.CutPrefix(line, "module "); ok {
			return strings.TrimSpace(modPath)
		}
	}
	return ""
}

// relativePath converts filePath to a workspace-relative slash-separated path.
func (r *RuleConfig) relativePath(workspaceRoot, filePath string) string {
	slashFile := filepath.ToSlash(filePath)
	slashRoot := strings.TrimSuffix(filepath.ToSlash(workspaceRoot), "/")
	if slashRoot != "" {
		if rel, ok := strings.CutPrefix(slashFile, slashRoot+"/"); ok {
			return rel
		}
	}
	if _, after, ok := strings.Cut(slashFile, "/"+r.ModulesDir+"/"); ok {
		return r.ModulesDir + "/" + after
	}
	return strings.TrimPrefix(slashFile, "/")
}

// EvaluateImport reports whether importPath is allowed from filePath.
//
// It applies cross-module visibility rules and matching layer rules. When an
// import is denied, the returned reason describes the first rule that rejects it.
func (r *RuleConfig) EvaluateImport(workspaceRoot, filePath, importPath string) (bool, string) {
	if r == nil {
		return true, ""
	}

	relFile := r.relativePath(workspaceRoot, filePath)
	modPrefix := r.ModulesDir + "/"

	// 1. Cross-module isolation: modules may only import configured public subpackages (e.g. /contract).
	if r.ModulePath != "" {
		if restFile, ok := strings.CutPrefix(relFile, modPrefix); ok {
			ownerModule, _, _ := strings.Cut(restFile, "/")
			fullModulesImportPrefix := r.ModulePath + "/" + modPrefix

			if restImp, ok := strings.CutPrefix(importPath, fullModulesImportPrefix); ok {
				targetModule, subPkg, _ := strings.Cut(restImp, "/")
				if targetModule != "" && targetModule != ownerModule && !r.isPublicSubpackage(subPkg) {
					return false, fmt.Sprintf(
						"module %q cannot import %q; use %s%s/contract instead",
						ownerModule, importPath, fullModulesImportPrefix, targetModule,
					)
				}
			}
		}
	}

	// 2. Layer dependency rules (e.g. keeping domain and app layers free from external packages).
	for _, rule := range r.LayerRules {
		if !matchesAnyPattern(rule.Files, relFile) {
			continue
		}
		for _, deny := range rule.DenyPrefixes {
			if matchesPrefix(importPath, deny) {
				msg := rule.Message
				if msg == "" {
					msg = fmt.Sprintf("import %q is forbidden by rule %q", importPath, rule.Name)
				}
				return false, fmt.Sprintf("%s (%q)", msg, importPath)
			}
		}
	}

	return true, ""
}

// isPublicSubpackage reports whether subPkg is listed as public or nested below one.
func (r *RuleConfig) isPublicSubpackage(subPkg string) bool {
	for _, pub := range r.PublicSubpackages {
		pub = strings.Trim(pub, "/")
		if subPkg == pub || strings.HasPrefix(subPkg, pub+"/") {
			return true
		}
	}
	return false
}

// matchesPrefix matches an import path exactly or as a descendant of prefix.
//
// A trailing slash on prefix is treated as a path boundary, not a literal part
// of the import path.
func matchesPrefix(importPath, prefix string) bool {
	if base, ok := strings.CutSuffix(prefix, "/"); ok {
		return importPath == base || strings.HasPrefix(importPath, prefix)
	}
	return importPath == prefix || strings.HasPrefix(importPath, prefix+"/")
}

// matchesAnyPattern reports whether target matches at least one file pattern.
func matchesAnyPattern(patterns []string, target string) bool {
	for _, p := range patterns {
		if matchGlob(strings.TrimPrefix(filepath.ToSlash(p), "/"), target) {
			return true
		}
	}
	return false
}

// matchGlob matches slash-separated paths with * and recursive ** segments.
func matchGlob(pattern, target string) bool {
	pSegs := strings.Split(pattern, "/")
	tSegs := strings.Split(target, "/")

	prev := make([]bool, len(tSegs)+1)
	prev[0] = true
	for _, pSeg := range pSegs {
		current := make([]bool, len(tSegs)+1)
		if pSeg == "**" {
			current[0] = prev[0]
			for ti := 1; ti <= len(tSegs); ti++ {
				current[ti] = prev[ti] || current[ti-1]
			}
		} else {
			for ti := 1; ti <= len(tSegs); ti++ {
				ok, err := filepath.Match(pSeg, tSegs[ti-1])
				current[ti] = err == nil && ok && prev[ti-1]
			}
		}
		prev = current
	}

	return prev[len(tSegs)]
}
