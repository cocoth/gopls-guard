package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCheckContent(t *testing.T) {
	if diags := CheckContent("/ws", "/ws/a.go", []byte("package a"), nil); diags != nil {
		t.Fatalf("expected nil diagnostics when rules is nil, got %+v", diags)
	}

	rules := &RuleConfig{
		ModulePath:        "github.com/cocoth/hma-backend",
		ModulesDir:        "internal/modules",
		PublicSubpackages: []string{"contract"},
	}

	// Syntax error sementara saat mengetik harus diabaikan tanpa panic/error
	if diags := CheckContent("/ws", "/ws/internal/modules/auth/a.go", []byte("package auth\nimport (\n"), rules); diags != nil {
		t.Fatalf("expected nil diagnostics on incomplete syntax, got %+v", diags)
	}

	src := []byte(`package app

import (
	"context"
	"github.com/cocoth/hma-backend/internal/modules/auth/contract"
	"github.com/cocoth/hma-backend/internal/modules/auth/domain/entity"
)

var _ = context.Background
var _ = contract.Principal{}
var _ = entity.User{}
`)
	diags := CheckContent("/ws", "/ws/internal/modules/provisioning/app/usecase.go", src, rules)
	if len(diags) != 1 {
		t.Fatalf("expected 1 diagnostic, got %d (%+v)", len(diags), diags)
	}
	if diags[0].Source != "gopls-guard" || diags[0].Severity != 1 {
		t.Fatalf("unexpected diagnostic metadata: %+v", diags[0])
	}
}

func TestRunCLICheck(t *testing.T) {
	t.Run("missing config returns error", func(t *testing.T) {
		err := RunCLICheck(t.TempDir())
		if !errors.Is(err, ErrConfigNotFound) {
			t.Fatalf("expected ErrConfigNotFound, got %v", err)
		}
	})

	t.Run("clean project passes and skips ignored directories", func(t *testing.T) {
		dir := t.TempDir()
		cfg := `{"modulePath":"example.com/app","modulesDir":"internal/modules","publicSubpackages":["contract"]}`
		if err := os.WriteFile(filepath.Join(dir, "goarch.json"), []byte(cfg), 0o644); err != nil {
			t.Fatal(err)
		}

		// File non-Go dan folder yang di-skip (.git, vendor, node_modules, bin)
		if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# docs"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, ignored := range []string{".git", "vendor", "node_modules", "bin"} {
			igDir := filepath.Join(dir, ignored)
			if err := os.MkdirAll(igDir, 0o755); err != nil {
				t.Fatal(err)
			}
			// File melanggar di dalam folder ignored tidak boleh diperiksa
			bad := []byte(`package bad
import "example.com/app/internal/modules/auth/domain"
`)
			if err := os.WriteFile(filepath.Join(igDir, "bad.go"), bad, 0o644); err != nil {
				t.Fatal(err)
			}
		}

		appDir := filepath.Join(dir, "internal", "modules", "provisioning", "app")
		if err := os.MkdirAll(appDir, 0o755); err != nil {
			t.Fatal(err)
		}
		good := []byte(`package app
import "example.com/app/internal/modules/auth/contract"
`)
		if err := os.WriteFile(filepath.Join(appDir, "ok.go"), good, 0o644); err != nil {
			t.Fatal(err)
		}

		if err := RunCLICheck(dir); err != nil {
			t.Fatalf("expected clean check, got %v", err)
		}
	})

	t.Run("violation returns ErrArchitectureViolation", func(t *testing.T) {
		dir := t.TempDir()
		cfg := `{"modulePath":"example.com/app","modulesDir":"internal/modules","publicSubpackages":["contract"]}`
		if err := os.WriteFile(filepath.Join(dir, "goarch.json"), []byte(cfg), 0o644); err != nil {
			t.Fatal(err)
		}
		appDir := filepath.Join(dir, "internal", "modules", "provisioning", "app")
		if err := os.MkdirAll(appDir, 0o755); err != nil {
			t.Fatal(err)
		}
		bad := []byte(`package app
import "example.com/app/internal/modules/auth/domain"
`)
		if err := os.WriteFile(filepath.Join(appDir, "bad.go"), bad, 0o644); err != nil {
			t.Fatal(err)
		}

		err := RunCLICheck(dir)
		if !errors.Is(err, ErrArchitectureViolation) {
			t.Fatalf("expected ErrArchitectureViolation, got %v", err)
		}
	})

	t.Run("unreadable go file returns read error", func(t *testing.T) {
		dir := t.TempDir()
		cfg := `{"modulePath":"example.com/app"}`
		if err := os.WriteFile(filepath.Join(dir, "goarch.json"), []byte(cfg), 0o644); err != nil {
			t.Fatal(err)
		}
		filePath := filepath.Join(dir, "secret.go")
		if err := os.WriteFile(filePath, []byte("package main\n"), 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(filePath, 0o644) })

		if err := RunCLICheck(dir); err == nil {
			t.Fatal("expected error reading unreadable .go file")
		}
	})

	t.Run("unreadable directory returns walk error", func(t *testing.T) {
		dir := t.TempDir()
		cfg := `{"modulePath":"example.com/app"}`
		if err := os.WriteFile(filepath.Join(dir, "goarch.json"), []byte(cfg), 0o644); err != nil {
			t.Fatal(err)
		}
		lockedDir := filepath.Join(dir, "locked")
		if err := os.Mkdir(lockedDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o755) })

		if err := RunCLICheck(dir); err == nil {
			t.Fatal("expected error walking unreadable directory")
		}
	})
}
