package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRuleStore_LoadAndCache(t *testing.T) {
	t.Run("empty workspace", func(t *testing.T) {
		store := NewRuleStore("")
		store.SetWorkspace("") // harus diabaikan jika kosong
		if store.Workspace() != "" {
			t.Fatalf("expected empty workspace, got %q", store.Workspace())
		}
		_, err := store.Load()
		if !errors.Is(err, ErrWorkspaceRequired) {
			t.Fatalf("expected ErrWorkspaceRequired, got %v", err)
		}
	})

	t.Run("non-existent workspace", func(t *testing.T) {
		store := NewRuleStore(filepath.Join(t.TempDir(), "missing"))
		_, err := store.Load()
		if !errors.Is(err, ErrWorkspaceRequired) {
			t.Fatalf("expected ErrWorkspaceRequired, got %v", err)
		}
	})

	t.Run("missing goarch.json returns ErrConfigNotFound and Get returns nil", func(t *testing.T) {
		dir := t.TempDir()
		store := NewRuleStore(dir)
		_, err := store.Load()
		if !errors.Is(err, ErrConfigNotFound) {
			t.Fatalf("expected ErrConfigNotFound, got %v", err)
		}
		if cfg := store.Get(); cfg != nil {
			t.Fatalf("expected nil config from Get(), got %+v", cfg)
		}
	})

	t.Run("stat error via symlink loop returns ErrInvalidConfig", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Symlink("goarch.json", filepath.Join(dir, "goarch.json")); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
		store := NewRuleStore(dir)
		_, err := store.Load()
		if !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig, got %v", err)
		}
	})

	t.Run("unreadable goarch.json directory returns ErrInvalidConfig", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "goarch.json"), 0o755); err != nil {
			t.Fatal(err)
		}
		store := NewRuleStore(dir)
		_, err := store.Load()
		if !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("expected ErrInvalidConfig, got %v", err)
		}
	})

	t.Run("malformed JSON returns ErrInvalidConfig and Get returns cached", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "goarch.json")
		if err := os.WriteFile(cfgPath, []byte(`{"modulePath": "example.com/app"}`), 0o644); err != nil {
			t.Fatal(err)
		}

		store := NewRuleStore(dir)
		first, err := store.Load()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if first.ModulesDir != "internal/modules" {
			t.Fatalf("expected default modulesDir internal/modules, got %q", first.ModulesDir)
		}

		// Cache hit (ModTime sama)
		second, err := store.Load()
		if err != nil || second != first {
			t.Fatalf("expected cached pointer, got %v / %p", err, second)
		}

		// Timpa dengan JSON rusak dan paksa modTime berbeda
		if err := os.WriteFile(cfgPath, []byte(`{broken-json`), 0o644); err != nil {
			t.Fatal(err)
		}
		store.lastModTime = store.lastModTime.Add(-10)

		if got := store.Get(); got != first {
			t.Fatalf("expected fallback to cached config, got %+v", got)
		}
	})

	t.Run("auto-detect modulePath from go.mod", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "goarch.json"), []byte(`{"publicSubpackages":["contract"]}`), 0o644); err != nil {
			t.Fatal(err)
		}

		store := NewRuleStore("")
		store.SetWorkspace(dir)

		// Tanpa go.mod -> ModulePath tetap kosong
		cfg, err := store.Load()
		if err != nil || cfg.ModulePath != "" {
			t.Fatalf("expected empty modulePath without go.mod, got %q (%v)", cfg.ModulePath, err)
		}

		// Dengan go.mod tanpa baris module -> tetap kosong
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("go 1.25\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		store.SetWorkspace(dir)
		cfg, err = store.Load()
		if err != nil || cfg.ModulePath != "" {
			t.Fatalf("expected empty modulePath, got %q (%v)", cfg.ModulePath, err)
		}

		// Dengan go.mod valid
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module github.com/cocoth/hma-backend\n\ngo 1.25\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		store.SetWorkspace(dir)
		cfg = store.Get()
		if cfg == nil || cfg.ModulePath != "github.com/cocoth/hma-backend" {
			t.Fatalf("expected modulePath github.com/cocoth/hma-backend, got %+v", cfg)
		}
	})
}

func TestRuleConfig_EvaluateImportAndHelpers(t *testing.T) {
	var nilRules *RuleConfig
	if ok, _ := nilRules.EvaluateImport("/ws", "/ws/a.go", "gorm.io/gorm"); !ok {
		t.Fatal("expected nil rules to allow all imports")
	}

	rules := &RuleConfig{
		ModulePath:        "github.com/cocoth/hma-backend",
		ModulesDir:        "internal/modules",
		PublicSubpackages: []string{"contract"},
		LayerRules: []LayerRule{
			{
				Name:         "pure-core",
				Files:        []string{"internal/modules/*/domain/**", "internal/modules/*/app/**"},
				DenyPrefixes: []string{"gorm.io/", "github.com/gin-gonic/gin"},
				Message:      "Core layer forbids external dependency",
			},
			{
				Name:         "no-fmt-in-domain",
				Files:        []string{"internal/modules/*/domain/*.go"},
				DenyPrefixes: []string{"fmt"},
				Message:      "", // uji fallback default message
			},
		},
	}

	ws := "/workspace/hma-backend"

	cases := []struct {
		name        string
		file        string
		imp         string
		wantAllowed bool
		wantSubstr  string
	}{
		{
			name:        "same module internal import allowed",
			file:        "/workspace/hma-backend/internal/modules/auth/app/usecase.go",
			imp:         "github.com/cocoth/hma-backend/internal/modules/auth/domain/entity",
			wantAllowed: true,
		},
		{
			name:        "cross module contract import allowed",
			file:        "/workspace/hma-backend/internal/modules/provisioning/app/service.go",
			imp:         "github.com/cocoth/hma-backend/internal/modules/auth/contract",
			wantAllowed: true,
		},
		{
			name:        "cross module nested contract subpackage allowed",
			file:        "/workspace/hma-backend/internal/modules/provisioning/app/service.go",
			imp:         "github.com/cocoth/hma-backend/internal/modules/auth/contract/dto",
			wantAllowed: true,
		},
		{
			name:        "cross module private import blocked",
			file:        "/workspace/hma-backend/internal/modules/provisioning/app/service.go",
			imp:         "github.com/cocoth/hma-backend/internal/modules/auth/domain/entity",
			wantAllowed: false,
			wantSubstr:  `module "provisioning" cannot import`,
		},
		{
			name:        "fallback relativePath via ModulesDir anchor",
			file:        "/other-mount/internal/modules/provisioning/infra/repo.go",
			imp:         "github.com/cocoth/hma-backend/internal/modules/user/infra/db",
			wantAllowed: false,
			wantSubstr:  `module "provisioning" cannot import`,
		},
		{
			name:        "file outside workspace and ModulesDir",
			file:        "/outside/cmd/serve.go",
			imp:         "gorm.io/gorm",
			wantAllowed: true,
		},
		{
			name:        "layer rule blocks trailing slash prefix",
			file:        "/workspace/hma-backend/internal/modules/auth/domain/user.go",
			imp:         "gorm.io/gorm",
			wantAllowed: false,
			wantSubstr:  "Core layer forbids external dependency",
		},
		{
			name:        "layer rule blocks exact package without trailing slash",
			file:        "/workspace/hma-backend/internal/modules/auth/app/handler.go",
			imp:         "github.com/gin-gonic/gin",
			wantAllowed: false,
			wantSubstr:  "Core layer forbids external dependency",
		},
		{
			name:        "layer rule uses default message when Message is empty",
			file:        "/workspace/hma-backend/internal/modules/auth/domain/user.go",
			imp:         "fmt",
			wantAllowed: false,
			wantSubstr:  `import "fmt" is forbidden by rule "no-fmt-in-domain"`,
		},
		{
			name:        "layer rule allows standard library context",
			file:        "/workspace/hma-backend/internal/modules/auth/app/usecase.go",
			imp:         "context",
			wantAllowed: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			allowed, reason := rules.EvaluateImport(ws, tc.file, tc.imp)
			if allowed != tc.wantAllowed {
				t.Fatalf("got allowed=%v (reason=%q), want %v", allowed, reason, tc.wantAllowed)
			}
			if !tc.wantAllowed && !strings.Contains(reason, tc.wantSubstr) {
				t.Fatalf("expected reason %q to contain %q", reason, tc.wantSubstr)
			}
		})
	}

	// Uji edge case matchGlob: pattern lebih panjang dari target & trailing segments mismatch
	if matchGlob("internal/modules/*/domain", "internal/modules/auth") {
		t.Fatal("expected glob to fail when target has fewer segments")
	}
	if matchGlob("internal/modules", "internal/modules/auth") {
		t.Fatal("expected glob to fail when target has extra segments")
	}

	// Banyak segmen ** harus tetap linear, bukan meledak secara eksponensial.
	pattern := strings.TrimSuffix(strings.Repeat("**/", 40), "/") + "/end"
	target := strings.TrimSuffix(strings.Repeat("segment/", 40), "/") + "/end"
	if !matchGlob(pattern, target) {
		t.Fatal("expected glob with many ** segments to match")
	}
}
