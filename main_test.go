package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
)

func TestResolveVersion(t *testing.T) {
	tests := []struct {
		name          string
		linkerVersion string
		mainPath      string
		mainVersion   string
		want          string
	}{
		{
			name:          "linker version takes precedence",
			linkerVersion: "v2.0.0",
			mainPath:      modulePath,
			mainVersion:   "v1.0.0",
			want:          "v2.0.0",
		},
		{
			name:          "uses installed module version",
			linkerVersion: "dev",
			mainPath:      modulePath,
			mainVersion:   "v1.2.3",
			want:          "v1.2.3",
		},
		{
			name:          "ignores unrelated main module",
			linkerVersion: "dev",
			mainPath:      "example.com/another-app",
			mainVersion:   "v9.9.9",
			want:          "dev",
		},
		{
			name:          "local development build",
			linkerVersion: "dev",
			mainPath:      modulePath,
			mainVersion:   "(devel)",
			want:          "dev",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info := &debug.BuildInfo{
				Main: debug.Module{Path: tt.mainPath, Version: tt.mainVersion},
			}
			if got := resolveVersion(tt.linkerVersion, info); got != tt.want {
				t.Fatalf("resolveVersion() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRunCLI(t *testing.T) {
	// 1. -version
	var out, errOut bytes.Buffer
	if code := run([]string{"-version"}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("expected exit code 0 for -version, got %d", code)
	}
	if got, want := out.String(), "gopls-guard "+version+"\n"; got != want {
		t.Fatalf("unexpected version output: got %q, want %q", got, want)
	}

	// 2. -check sukses
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "goarch.json"), []byte(`{"modulePath":"example.com/app"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	out.Reset()
	errOut.Reset()
	if code := run([]string{"-check"}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("expected exit code 0 for clean -check, got %d (%s)", code, errOut.String())
	}

	// 3. -check gagal (tanpa goarch.json)
	emptyDir := t.TempDir()
	t.Chdir(emptyDir)

	errOut.Reset()
	if code := run([]string{"--check"}, strings.NewReader(""), &out, &errOut); code != 1 {
		t.Fatalf("expected exit code 1 for failing --check, got %d", code)
	}

	// 4. Mode LSP proxy gagal saat gopls tidak ditemukan
	t.Setenv("GOPLS_REAL_PATH", "")
	t.Setenv("PATH", "")
	t.Setenv("HOME", filepath.Join(emptyDir, "no-home"))

	errOut.Reset()
	if code := run(nil, strings.NewReader(""), &out, &errOut); code != 1 {
		t.Fatalf("expected exit code 1 when gopls missing, got %d", code)
	}

	// 5. Mode LSP proxy sukses dengan fake gopls
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOPLS_REAL_PATH", selfExe)
	t.Setenv("GOPLS_GUARD_FAKE_GOPLS", "1")

	if code := run(nil, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("expected exit code 0 on clean EOF proxy run, got %d (%s)", code, errOut.String())
	}
}

func TestMain(m *testing.M) {
	if os.Getenv("GOPLS_GUARD_FAKE_GOPLS") == "1" {
		runFakeGoplsProcess()
		os.Exit(0)
	}
	os.Exit(m.Run())
}
