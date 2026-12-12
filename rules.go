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
	ErrWorkspaceRequired = errors.New("gopls-guard: workspace root is required")
	ErrConfigNotFound    = errors.New("gopls-guard: goarch.json not found")
	ErrInvalidConfig     = errors.New("gopls-guard: invalid goarch.json configuration")
)

type LayerRule struct {
	Name         string   `json:"name"`
	Files        []string `json:"files"`
	DenyPrefixes []string `json:"denyPrefixes"`
	Message      string   `json:"message"`
}

type RuleConfig struct {
	ModulePath        string      `json:"modulePath"`
	ModulesDir        string      `json:"modulesDir"`
	PublicSubpackages []string    `json:"publicSubpackages"`
	LayerRules        []LayerRule `json:"layerRules"`
}

type RuleStore struct {
	mu            sync.RWMutex
	workspaceRoot string
	lastModTime   time.Time
	lastContent   [32]byte
	cfg           *RuleConfig
}

func NewRuleStore(root string) *RuleStore {
	return &RuleStore{workspaceRoot: root}
}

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

func (s *RuleStore) Workspace() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.workspaceRoot
}

// Load reads and caches goarch.json from the workspace root, returning sentinel errors on failure.
func (s *RuleStore) Load() (*RuleConfig, error) {
	return s.load(false)
}

func (s *RuleStore) Reload() (*RuleConfig, error) {
	return s.load(true)
}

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

// Get returns the active RuleConfig for LSP mode. Missing config is ignored for transparent passthrough.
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

func (r *RuleConfig) isPublicSubpackage(subPkg string) bool {
	for _, pub := range r.PublicSubpackages {
		pub = strings.Trim(pub, "/")
		if subPkg == pub || strings.HasPrefix(subPkg, pub+"/") {
			return true
		}
	}
	return false
}

func matchesPrefix(importPath, prefix string) bool {
	if base, ok := strings.CutSuffix(prefix, "/"); ok {
		return importPath == base || strings.HasPrefix(importPath, prefix)
	}
	return importPath == prefix || strings.HasPrefix(importPath, prefix+"/")
}

func matchesAnyPattern(patterns []string, target string) bool {
	for _, p := range patterns {
		if matchGlob(strings.TrimPrefix(filepath.ToSlash(p), "/"), target) {
			return true
		}
	}
	return false
}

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
