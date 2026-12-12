package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

type failWriter struct {
	failAfter int
	writes    int
}

func (w *failWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes > w.failAfter {
		return 0, errors.New("simulated write failure")
	}
	return len(p), nil
}

func frameLSP(t *testing.T, v any) []byte {
	t.Helper()
	body, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Appendf(nil, "Content-Length: %d\r\n\r\n%s", len(body), body)
}

func TestLSPFramingAndURIs(t *testing.T) {
	// readLSPMessage valid
	raw := frameLSP(t, map[string]any{"jsonrpc": "2.0", "method": "initialized"})
	got, err := readLSPMessage(bufio.NewReader(bytes.NewReader(raw)))
	if err != nil || !strings.Contains(string(got), "initialized") {
		t.Fatalf("unexpected readLSPMessage result: %s (%v)", got, err)
	}

	// readLSPMessage invalid Content-Length
	_, err = readLSPMessage(bufio.NewReader(strings.NewReader("Content-Length: abc\r\n\r\n")))
	if !errors.Is(err, ErrInvalidLSPHeader) {
		t.Fatalf("expected ErrInvalidLSPHeader, got %v", err)
	}

	// readLSPMessage missing Content-Length
	_, err = readLSPMessage(bufio.NewReader(strings.NewReader("X-Test: 1\r\n\r\n")))
	if !errors.Is(err, ErrMissingLength) {
		t.Fatalf("expected ErrMissingLength, got %v", err)
	}

	// readLSPMessage truncated body
	_, err = readLSPMessage(bufio.NewReader(strings.NewReader("Content-Length: 50\r\n\r\nshort")))
	if err == nil {
		t.Fatal("expected error on truncated LSP body")
	}

	_, err = readLSPMessage(bufio.NewReader(strings.NewReader(fmt.Sprintf("Content-Length: %d\r\n\r\n", maxLSPMessageSize+1))))
	if !errors.Is(err, ErrInvalidLSPHeader) {
		t.Fatalf("expected oversized Content-Length to be rejected, got %v", err)
	}

	_, err = readLSPMessage(bufio.NewReader(strings.NewReader(strings.Repeat("X", maxLSPHeaderSize+1))))
	if !errors.Is(err, ErrInvalidLSPHeader) {
		t.Fatalf("expected oversized header to be rejected, got %v", err)
	}

	// writeLSPMessage errors
	var mu sync.Mutex
	if err := writeLSPMessage(&failWriter{failAfter: 0}, &mu, []byte("{}")); err == nil {
		t.Fatal("expected header write error")
	}
	if err := writeLSPMessage(&failWriter{failAfter: 1}, &mu, []byte("{}")); err == nil {
		t.Fatal("expected body write error")
	}

	// uriToFilePathForOS
	if got := uriToFilePath("untitled:Untitled-1"); got != "untitled:Untitled-1" {
		t.Fatalf("expected non-file URI unchanged, got %q", got)
	}
	if got := uriToFilePathForOS("file:///home/jixy/main.go", "linux"); got != "/home/jixy/main.go" {
		t.Fatalf("unexpected linux path: %q", got)
	}
	winPath := uriToFilePathForOS("file:///C:/repo/main.go", "windows")
	if !strings.HasSuffix(filepath.ToSlash(winPath), "C:/repo/main.go") {
		t.Fatalf("unexpected windows drive path: %q", winPath)
	}
}

func TestFindRealGopls(t *testing.T) {
	// 1. Custom path
	got, err := findRealGoplsWith("linux", "/custom/gopls", "", "", "")
	if err != nil || got != "/custom/gopls" {
		t.Fatalf("expected /custom/gopls, got %q (%v)", got, err)
	}

	// 2. PATH lookup skipping self-executable
	tmp := t.TempDir()
	selfDir := filepath.Join(tmp, "self")
	realDir := filepath.Join(tmp, "real")
	_ = os.MkdirAll(selfDir, 0o755)
	_ = os.MkdirAll(realDir, 0o755)

	selfBin := filepath.Join(selfDir, "gopls")
	realBin := filepath.Join(realDir, "gopls")
	_ = os.WriteFile(selfBin, []byte("#!/bin/sh\n"), 0o755)
	_ = os.WriteFile(realBin, []byte("#!/bin/sh\n"), 0o755)

	pathEnv := selfDir + string(os.PathListSeparator) + realDir
	got, err = findRealGoplsWith("linux", "", selfBin, pathEnv, "")
	if err != nil || got != realBin {
		t.Fatalf("expected %q, got %q (%v)", realBin, got, err)
	}

	// 3. Fallback to HOME/go/bin (Windows .exe branch)
	homeDir := filepath.Join(tmp, "home")
	goBin := filepath.Join(homeDir, "go", "bin")
	_ = os.MkdirAll(goBin, 0o755)
	winGopls := filepath.Join(goBin, "gopls.exe")
	_ = os.WriteFile(winGopls, []byte("exe"), 0o755)

	got, err = findRealGoplsWith("windows", "", "", "", homeDir)
	if err != nil || got != winGopls {
		t.Fatalf("expected %q, got %q (%v)", winGopls, got, err)
	}

	// 4. Not found
	_, err = findRealGoplsWith("linux", "", "", "", filepath.Join(tmp, "empty-home"))
	if !errors.Is(err, ErrGoplsNotFound) {
		t.Fatalf("expected ErrGoplsNotFound, got %v", err)
	}
}

func TestProxyTransformAndFiltering(t *testing.T) {
	dir := t.TempDir()
	cfg := `{
		"modulePath": "github.com/cocoth/hma-backend",
		"modulesDir": "internal/modules",
		"publicSubpackages": ["contract"]
	}`
	if err := os.WriteFile(filepath.Join(dir, "goarch.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}

	var outBuf bytes.Buffer
	proxy := NewLSPProxy(NewRuleStore(""), nil, &outBuf, io.Discard)

	// Invalid JSON di client & server tidak boleh panic
	proxy.inspectClientMessage([]byte("{invalid"))
	if raw, skip := proxy.transformServerMessage([]byte("{invalid")); skip || string(raw) != "{invalid" {
		t.Fatalf("expected raw passthrough on invalid JSON")
	}

	// Initialize dengan RootURI
	proxy.inspectClientMessage([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"rootUri":"file://` + dir + `"}}`))
	if proxy.rules.Workspace() != dir {
		t.Fatalf("expected workspace %q, got %q", dir, proxy.rules.Workspace())
	}

	// Transform initialize response (map textDocumentSync & float64 textDocumentSync)
	initRespMap := []byte(`{"jsonrpc":"2.0","id":1,"result":{"capabilities":{"textDocumentSync":{"change":2}}}}`)
	patched, skip := proxy.transformServerMessage(initRespMap)
	if skip || !strings.Contains(string(patched), `"change":1`) {
		t.Fatalf("expected textDocumentSync.change=1, got %s", patched)
	}
	if got := forceFullDocumentSync([]byte(`{"capabilities":{"textDocumentSync":2}}`)); !strings.Contains(string(got), `"textDocumentSync":1`) {
		t.Fatalf("expected numeric textDocumentSync=1, got %s", got)
	}
	if got := forceFullDocumentSync([]byte(`{"no_caps":true}`)); string(got) != `{"no_caps":true}` {
		t.Fatalf("expected unchanged JSON without capabilities, got %s", got)
	}
	if got := forceFullDocumentSync([]byte(`{bad`)); string(got) != `{bad` {
		t.Fatalf("expected unchanged invalid JSON, got %s", got)
	}

	// Completion filtering: Format A (CompletionList object) & additionalTextEdits fallback
	activeFile := filepath.Join(dir, "internal", "modules", "provisioning", "app", "service.go")
	proxy.inspectClientMessage([]byte(`{"jsonrpc":"2.0","id":2,"method":"textDocument/completion","params":{"textDocument":{"uri":"file://` + activeFile + `"}}}`))

	compResp := []byte(`{
		"jsonrpc":"2.0",
		"id":2,
		"result":{
			"isIncomplete":false,
			"items":[
				{"label":"contract","detail":"github.com/cocoth/hma-backend/internal/modules/auth/contract"},
				{"label":"entity","detail":"github.com/cocoth/hma-backend/internal/modules/auth/domain/entity"},
				{"label":"userEntity","detail":"struct","additionalTextEdits":["not-a-map",{"newText":"import \"other/pkg\""},{"newText":"import \"github.com/cocoth/hma-backend/internal/modules/user/domain/entity"},{"newText":"import \"github.com/cocoth/hma-backend/internal/modules/user/domain/entity\""}]},
				{"label":"Println","detail":"func(a ...any)"}
			]
		}
	}`)
	filteredResp, _ := proxy.transformServerMessage(compResp)
	if strings.Contains(string(filteredResp), "auth/domain/entity") || strings.Contains(string(filteredResp), "user/domain/entity") {
		t.Fatalf("expected forbidden completions to be stripped, got %s", filteredResp)
	}
	if !strings.Contains(string(filteredResp), "auth/contract") || !strings.Contains(string(filteredResp), "Println") {
		t.Fatalf("expected allowed completions to remain, got %s", filteredResp)
	}

	// Completion filtering: Format B ([]CompletionItem array), map tanpa items, scalar result, dan rules nil
	proxy.inspectClientMessage([]byte(`{"jsonrpc":"2.0","id":3,"method":"textDocument/completion","params":{"textDocument":{"uri":"file://` + activeFile + `"}}}`))
	arrResp, _ := proxy.transformServerMessage([]byte(`{"jsonrpc":"2.0","id":3,"result":[{"label":"bad","detail":"github.com/cocoth/hma-backend/internal/modules/auth/infra"}]}`))
	if strings.Contains(string(arrResp), "auth/infra") {
		t.Fatalf("expected forbidden array completion stripped, got %s", arrResp)
	}

	if got := proxy.filterCompletionResult(activeFile, []byte(`{"other":1}`)); string(got) != `{"other":1}` {
		t.Fatalf("expected map without items unchanged, got %s", got)
	}
	if got := proxy.filterCompletionResult(activeFile, []byte(`123`)); string(got) != `123` {
		t.Fatalf("expected scalar result unchanged, got %s", got)
	}

	emptyProxy := NewLSPProxy(NewRuleStore(""), nil, &outBuf, io.Discard)
	if got := emptyProxy.filterCompletionResult(activeFile, []byte(`[]`)); string(got) != `[]` {
		t.Fatalf("expected passthrough when rules nil, got %s", got)
	}

	// Unrelated response & notification passthrough
	if raw, skip := proxy.transformServerMessage([]byte(`{"jsonrpc":"2.0","id":99,"result":{}}`)); skip || !strings.Contains(string(raw), `"id":99`) {
		t.Fatalf("expected unrelated response passthrough")
	}
	if raw, skip := proxy.transformServerMessage([]byte(`{"jsonrpc":"2.0","method":"window/logMessage","params":{}}`)); skip || !strings.Contains(string(raw), "window/logMessage") {
		t.Fatalf("expected unrelated notification passthrough")
	}
}

func TestGoarchConfigSaveRechecksOpenDocuments(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "goarch.json")
	initialConfig := `{"modulePath":"example.com/app","modulesDir":"internal/modules","layerRules":[{"name":"deny-fmt","files":["internal/modules/*/domain/**"],"denyPrefixes":["fmt"],"message":"fmt is forbidden"}]}`
	if err := os.WriteFile(configPath, []byte(initialConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	configInfo, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}

	filePath := filepath.Join(dir, "internal", "modules", "auth", "domain", "entity.go")
	uri := "file://" + filepath.ToSlash(filePath)
	var out bytes.Buffer
	proxy := NewLSPProxy(NewRuleStore(dir), nil, &out, io.Discard)
	proxy.setOpenDocument(uri, []byte("package domain\nimport \"fmt\"\n"))
	proxy.stateMu.Lock()
	initialDiagnostics := len(proxy.archDiags[uri])
	proxy.stateMu.Unlock()
	if initialDiagnostics != 1 {
		t.Fatalf("expected one initial architecture diagnostic, got %d", initialDiagnostics)
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	if err := watcher.Add(dir); err != nil {
		_ = watcher.Close()
		t.Fatal(err)
	}
	stop := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		proxy.watchGoarchConfig(watcher, stop, dir)
	}()
	t.Cleanup(func() {
		close(stop)
		<-watchDone
		_ = watcher.Close()
	})

	updatedConfig := `{"modulePath":"example.com/app","modulesDir":"internal/modules","layerRules":[]}`
	if err := os.WriteFile(configPath, []byte(updatedConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(configPath, configInfo.ModTime(), configInfo.ModTime()); err != nil {
		t.Fatal(err)
	}

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	timeout := time.NewTimer(2 * time.Second)
	defer timeout.Stop()
	for {
		proxy.stateMu.Lock()
		remaining := len(proxy.archDiags[uri])
		proxy.stateMu.Unlock()
		if remaining == 0 {
			break
		}
		select {
		case <-ticker.C:
		case <-timeout.C:
			t.Fatal("saving goarch.json did not re-evaluate the open Go document")
		}
	}
}

func TestLSPProxy_EndToEndWithFakeGopls(t *testing.T) {
	if os.Getenv("GOPLS_GUARD_FAKE_GOPLS") == "1" {
		runFakeGoplsProcess()
		return
	}

	dir := t.TempDir()
	cfg := `{
		"modulePath": "github.com/cocoth/hma-backend",
		"modulesDir": "internal/modules",
		"publicSubpackages": ["contract"]
	}`
	if err := os.WriteFile(filepath.Join(dir, "goarch.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}

	selfExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOPLS_REAL_PATH", selfExe)
	t.Setenv("GOPLS_GUARD_FAKE_GOPLS", "1")

	fileURI := "file://" + filepath.Join(dir, "internal", "modules", "provisioning", "app", "handler.go")

	var clientIn bytes.Buffer
	clientIn.Write(frameLSP(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"workspaceFolders": []map[string]any{{"uri": "file://" + dir}},
		},
	}))
	clientIn.Write(frameLSP(t, map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/didOpen",
		"params": map[string]any{
			"textDocument": map[string]any{
				"uri":  fileURI,
				"text": "package app\nimport \"github.com/cocoth/hma-backend/internal/modules/auth/domain\"\n",
			},
		},
	}))
	clientIn.Write(frameLSP(t, map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/didChange",
		"params": map[string]any{
			"textDocument":   map[string]any{"uri": fileURI},
			"contentChanges": []map[string]any{{"text": "package app\nimport \"github.com/cocoth/hma-backend/internal/modules/auth/infra\"\n"}},
		},
	}))
	clientIn.Write(frameLSP(t, map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/didClose",
		"params": map[string]any{
			"textDocument": map[string]any{"uri": fileURI},
		},
	}))

	var clientOut bytes.Buffer
	proxy := NewLSPProxy(NewRuleStore(""), &clientIn, &clientOut, io.Discard)
	if err := proxy.Run(nil); err != nil {
		t.Fatalf("proxy.Run failed: %v", err)
	}

	outStr := clientOut.String()
	if !strings.Contains(outStr, `"source":"gopls-guard"`) {
		t.Fatalf("expected merged gopls-guard diagnostic in output, got %s", outStr)
	}
	if !strings.Contains(outStr, `"source":"gopls"`) {
		t.Fatalf("expected merged gopls diagnostic in output, got %s", outStr)
	}

	// Uji error branches pada Run(): gopls not found, start error, dan write error
	t.Setenv("GOPLS_REAL_PATH", "")
	t.Setenv("PATH", "")
	t.Setenv("HOME", filepath.Join(dir, "no-home"))
	if err := NewLSPProxy(NewRuleStore(""), strings.NewReader(""), io.Discard, io.Discard).Run(nil); !errors.Is(err, ErrGoplsNotFound) {
		t.Fatalf("expected ErrGoplsNotFound, got %v", err)
	}

	// cmd.Start gagal saat GOPLS_REAL_PATH menunjuk ke direktori
	t.Setenv("GOPLS_REAL_PATH", dir)
	if err := NewLSPProxy(NewRuleStore(""), strings.NewReader(""), io.Discard, io.Discard).Run(nil); err == nil {
		t.Fatal("expected start error when GOPLS_REAL_PATH is a directory")
	}

	// Write error saat meneruskan dari server ke client & saat server menutup stdin lebih awal
	t.Setenv("GOPLS_REAL_PATH", selfExe)
	t.Setenv("GOPLS_GUARD_FAKE_GOPLS", "1")
	t.Setenv("GOPLS_GUARD_FAKE_EXIT_EARLY", "1")
	in1 := bytes.NewReader(frameLSP(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}}))
	_ = NewLSPProxy(NewRuleStore(""), in1, &failWriter{failAfter: 0}, io.Discard).Run(nil)
}

func runFakeGoplsProcess() {
	if os.Getenv("GOPLS_GUARD_FAKE_EXIT_EARLY") == "1" {
		_ = os.Stdin.Close()
		var mu sync.Mutex
		_ = writeLSPMessage(os.Stdout, &mu, []byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
		return
	}

	reader := bufio.NewReader(os.Stdin)
	var mu sync.Mutex
	for {
		body, err := readLSPMessage(reader)
		if err != nil {
			return
		}
		var msg lspEnvelope
		_ = json.Unmarshal(body, &msg)
		switch msg.Method {
		case "initialize":
			_ = writeLSPMessage(os.Stdout, &mu, []byte(`{"jsonrpc":"2.0","id":1,"result":{"capabilities":{"textDocumentSync":{"change":2}}}}`))
		case "textDocument/didOpen":
			var p struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			notif := fmt.Sprintf(`{"jsonrpc":"2.0","method":"textDocument/publishDiagnostics","params":{"uri":%q,"diagnostics":[{"source":"gopls","message":"unused import"}]}}`, p.TextDocument.URI)
			_ = writeLSPMessage(os.Stdout, &mu, []byte(notif))
		}
	}
}
