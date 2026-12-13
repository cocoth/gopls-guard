package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

var (
	// ErrGoplsNotFound indicates that no underlying gopls executable was found.
	ErrGoplsNotFound = errors.New("gopls-guard: underlying gopls binary not found")
	// ErrInvalidLSPHeader indicates that an LSP message header is malformed or too large.
	ErrInvalidLSPHeader = errors.New("gopls-guard: invalid LSP message header")
	// ErrMissingLength indicates that an LSP message has no Content-Length header.
	ErrMissingLength = errors.New("gopls-guard: missing Content-Length header")
)

const (
	maxLSPHeaderSize  = 64 * 1024
	maxLSPMessageSize = 64 * 1024 * 1024
)

// lspEnvelope contains the JSON-RPC fields inspected by the proxy.
type lspEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

// LSPProxy forwards LSP messages between an editor and gopls while applying
// workspace architecture rules.
type LSPProxy struct {
	rules       *RuleStore
	in          io.Reader
	out         io.Writer
	errOut      io.Writer
	toServerMu  sync.Mutex
	toClientMu  sync.Mutex
	stateMu     sync.Mutex
	initReqID   string
	pendingComp map[string]string
	goplsDiags  map[string][]json.RawMessage
	archDiags   map[string][]Diagnostic
	openDocs    map[string][]byte
	docVersions map[string]uint64
	nextVersion uint64
	workspaceCh chan struct{}
}

// NewLSPProxy creates an LSP proxy using rules and the supplied message streams.
//
// A nil input, output, or error writer defaults to the corresponding standard
// stream. rules should be a non-nil RuleStore.
func NewLSPProxy(rules *RuleStore, in io.Reader, out, errOut io.Writer) *LSPProxy {
	if in == nil {
		in = os.Stdin
	}
	if out == nil {
		out = os.Stdout
	}
	if errOut == nil {
		errOut = os.Stderr
	}
	return &LSPProxy{
		rules:       rules,
		in:          in,
		out:         out,
		errOut:      errOut,
		pendingComp: make(map[string]string),
		goplsDiags:  make(map[string][]json.RawMessage),
		archDiags:   make(map[string][]Diagnostic),
		openDocs:    make(map[string][]byte),
		docVersions: make(map[string]uint64),
		workspaceCh: make(chan struct{}, 1),
	}
}

// Run starts the underlying gopls process and forwards LSP traffic until either
// side closes its stream. args are passed to the gopls executable.
//
// The workspace's goarch.json is watched while the proxy is running so saved
// rule changes can be applied without restarting gopls.
func (p *LSPProxy) Run(args []string) error {
	realGopls, err := findRealGopls()
	if err != nil {
		return err
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("create goarch.json watcher: %w", err)
	}
	defer watcher.Close()
	watchedRoot := p.rules.Workspace()
	if watchedRoot != "" {
		if err := watcher.Add(watchedRoot); err != nil {
			return fmt.Errorf("watch workspace %q: %w", watchedRoot, err)
		}
	}

	cmd := exec.Command(realGopls, args...)
	cmd.Stderr = p.errOut

	serverIn, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("create gopls stdin pipe: %w", err)
	}
	serverOut, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("create gopls stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start gopls (%s): %w", realGopls, err)
	}

	watchStop := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		p.watchGoarchConfig(watcher, watchStop, watchedRoot)
	}()
	defer func() {
		close(watchStop)
		<-watchDone
	}()

	errCh := make(chan error, 2)

	// Client -> Server (gopls)
	go func() {
		reader := bufio.NewReaderSize(p.in, 64*1024)
		for {
			body, readErr := readLSPMessage(reader)
			if readErr != nil {
				_ = serverIn.Close()
				errCh <- readErr
				return
			}
			p.inspectClientMessage(body)
			if writeErr := writeLSPMessage(serverIn, &p.toServerMu, body); writeErr != nil {
				errCh <- writeErr
				return
			}
		}
	}()

	serverDone := make(chan struct{})

	// Server (gopls) -> Client
	go func() {
		defer close(serverDone)
		reader := bufio.NewReaderSize(serverOut, 64*1024)
		for {
			body, readErr := readLSPMessage(reader)
			if readErr != nil {
				errCh <- readErr
				return
			}
			outBody, skip := p.transformServerMessage(body)
			if skip {
				continue
			}
			if writeErr := writeLSPMessage(p.out, &p.toClientMu, outBody); writeErr != nil {
				_ = serverIn.Close()
				errCh <- writeErr
				return
			}
		}
	}()

	<-errCh
	<-serverDone
	return cmd.Wait()
}

// inspectClientMessage records workspace and document state from client messages.
func (p *LSPProxy) inspectClientMessage(body []byte) {
	var msg lspEnvelope
	if err := json.Unmarshal(body, &msg); err != nil {
		return
	}

	switch msg.Method {
	case "initialize":
		if len(msg.ID) > 0 {
			p.stateMu.Lock()
			p.initReqID = string(msg.ID)
			p.stateMu.Unlock()
		}
		var params struct {
			RootURI          string `json:"rootUri"`
			WorkspaceFolders []struct {
				URI string `json:"uri"`
			} `json:"workspaceFolders"`
		}
		if json.Unmarshal(msg.Params, &params) == nil {
			if len(params.WorkspaceFolders) > 0 && params.WorkspaceFolders[0].URI != "" {
				p.setWorkspace(uriToFilePath(params.WorkspaceFolders[0].URI))
			} else if params.RootURI != "" {
				p.setWorkspace(uriToFilePath(params.RootURI))
			}
		}

	case "textDocument/didOpen":
		var params struct {
			TextDocument struct {
				URI  string `json:"uri"`
				Text string `json:"text"`
			} `json:"textDocument"`
		}
		if json.Unmarshal(msg.Params, &params) == nil && strings.HasSuffix(params.TextDocument.URI, ".go") {
			p.setOpenDocument(params.TextDocument.URI, []byte(params.TextDocument.Text))
		}

	case "textDocument/didChange":
		var params struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
			ContentChanges []struct {
				Text string `json:"text"`
			} `json:"contentChanges"`
		}
		if json.Unmarshal(msg.Params, &params) == nil &&
			strings.HasSuffix(params.TextDocument.URI, ".go") &&
			len(params.ContentChanges) > 0 {
			latestText := params.ContentChanges[len(params.ContentChanges)-1].Text
			p.setOpenDocument(params.TextDocument.URI, []byte(latestText))
		}

	case "textDocument/didClose":
		var params struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
		}
		if json.Unmarshal(msg.Params, &params) == nil {
			p.stateMu.Lock()
			delete(p.openDocs, params.TextDocument.URI)
			delete(p.docVersions, params.TextDocument.URI)
			delete(p.goplsDiags, params.TextDocument.URI)
			delete(p.archDiags, params.TextDocument.URI)
			p.stateMu.Unlock()
		}

	case "textDocument/completion":
		if len(msg.ID) > 0 {
			var params struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
			}
			if json.Unmarshal(msg.Params, &params) == nil {
				p.stateMu.Lock()
				p.pendingComp[string(msg.ID)] = uriToFilePath(params.TextDocument.URI)
				p.stateMu.Unlock()
			}
		}
	}
}

// transformServerMessage adjusts gopls responses and merges its diagnostics
// with architecture diagnostics. The second result is true when the proxy has
// handled or suppressed the message and it should not be forwarded.
func (p *LSPProxy) transformServerMessage(body []byte) ([]byte, bool) {
	var msg lspEnvelope
	if err := json.Unmarshal(body, &msg); err != nil {
		return body, false
	}

	if msg.Method == "" && len(msg.ID) > 0 {
		idKey := string(msg.ID)

		p.stateMu.Lock()
		isInit := idKey == p.initReqID
		if isInit {
			p.initReqID = ""
		}
		compFile, isComp := p.pendingComp[idKey]
		if isComp {
			delete(p.pendingComp, idKey)
		}
		p.stateMu.Unlock()

		if isInit && len(msg.Result) > 0 {
			msg.Result = forceFullDocumentSync(msg.Result)
			if patched, err := json.Marshal(msg); err == nil {
				return patched, false
			}
		}

		if isComp && len(msg.Result) > 0 {
			msg.Result = p.filterCompletionResult(compFile, msg.Result)
			if patched, err := json.Marshal(msg); err == nil {
				return patched, false
			}
		}

		return body, false
	}

	if msg.Method == "textDocument/publishDiagnostics" {
		var params struct {
			URI         string            `json:"uri"`
			Diagnostics []json.RawMessage `json:"diagnostics"`
		}
		if json.Unmarshal(msg.Params, &params) == nil {
			p.stateMu.Lock()
			p.goplsDiags[params.URI] = slices.Clone(params.Diagnostics)
			p.stateMu.Unlock()
			p.publishMergedDiagnostics(params.URI)
			return nil, true
		}
	}

	return body, false
}

// evaluateAndPublish records an open document, evaluates its imports, and
// publishes the merged diagnostics for its URI.
func (p *LSPProxy) evaluateAndPublish(uri string, content []byte) {
	p.stateMu.Lock()
	p.nextVersion++
	version := p.nextVersion
	p.openDocs[uri] = slices.Clone(content)
	p.docVersions[uri] = version
	p.stateMu.Unlock()

	p.evaluateAndPublishVersion(uri, content, version)
}

// evaluateAndPublishVersion publishes diagnostics only if version is still the
// current version of the open document.
func (p *LSPProxy) evaluateAndPublishVersion(uri string, content []byte, version uint64) {
	filePath := uriToFilePath(uri)
	diags := CheckContent(p.rules.Workspace(), filePath, content, p.rules.Get())

	p.stateMu.Lock()
	if p.docVersions[uri] != version {
		p.stateMu.Unlock()
		return
	}
	p.archDiags[uri] = diags
	p.stateMu.Unlock()

	p.publishMergedDiagnostics(uri)
}

// setOpenDocument stores the latest text for an open Go document and checks it.
func (p *LSPProxy) setOpenDocument(uri string, content []byte) {
	p.evaluateAndPublish(uri, content)
}

// setWorkspace changes the rule store's root and notifies the config watcher.
func (p *LSPProxy) setWorkspace(root string) {
	if p.rules == nil {
		return
	}
	if root == "" || root == p.rules.Workspace() {
		return
	}
	p.rules.SetWorkspace(root)
	select {
	case p.workspaceCh <- struct{}{}:
	default:
	}
}

// reevaluateOpenDocuments checks every open document using the active rules.
func (p *LSPProxy) reevaluateOpenDocuments() {
	type document struct {
		uri     string
		content []byte
		version uint64
	}

	p.stateMu.Lock()
	documents := make([]document, 0, len(p.openDocs))
	for uri, content := range p.openDocs {
		documents = append(documents, document{
			uri:     uri,
			content: slices.Clone(content),
			version: p.docVersions[uri],
		})
	}
	p.stateMu.Unlock()

	for _, doc := range documents {
		p.evaluateAndPublishVersion(doc.uri, doc.content, doc.version)
	}
}

// applyConfigChange reloads goarch.json and rechecks open documents when the
// configuration is valid or has been removed.
func (p *LSPProxy) applyConfigChange() {
	_, err := p.rules.Reload()
	if err != nil && !errors.Is(err, ErrConfigNotFound) {
		fmt.Fprintf(p.errOut, "[gopls-guard] reload goarch.json: %v\n", err)
	}
	if err == nil || errors.Is(err, ErrConfigNotFound) {
		p.reevaluateOpenDocuments()
	}
}

// watchGoarchConfig watches the workspace directory and debounces config-file
// events before reloading rules.
func (p *LSPProxy) watchGoarchConfig(watcher *fsnotify.Watcher, stop <-chan struct{}, watchedRoot string) {
	updateWatchedRoot := func() {
		root := p.rules.Workspace()
		if root == "" || root == watchedRoot {
			return
		}
		if watchedRoot != "" {
			_ = watcher.Remove(watchedRoot)
			watchedRoot = ""
		}
		if err := watcher.Add(root); err != nil {
			fmt.Fprintf(p.errOut, "[gopls-guard] watch workspace %q: %v\n", root, err)
			return
		}
		watchedRoot = root
	}
	updateWatchedRoot()

	var timer *time.Timer
	var timerC <-chan time.Time
	resetTimer := func() {
		if timer == nil {
			timer = time.NewTimer(50 * time.Millisecond)
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(50 * time.Millisecond)
		}
		timerC = timer.C
	}
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		select {
		case <-stop:
			return
		case <-p.workspaceCh:
			updateWatchedRoot()
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			configPath := filepath.Join(p.rules.Workspace(), "goarch.json")
			if filepath.Clean(event.Name) != filepath.Clean(configPath) ||
				event.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename|fsnotify.Remove|fsnotify.Chmod) == 0 {
				continue
			}
			resetTimer()
		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			fmt.Fprintf(p.errOut, "[gopls-guard] workspace watcher: %v\n", err)
		case <-timerC:
			timerC = nil
			timer.Stop()
			timer = nil
			p.applyConfigChange()
		}
	}
}

// publishMergedDiagnostics sends the stored gopls and architecture diagnostics
// for uri to the LSP client.
func (p *LSPProxy) publishMergedDiagnostics(uri string) {
	p.stateMu.Lock()
	base := slices.Clone(p.goplsDiags[uri])
	custom := slices.Clone(p.archDiags[uri])
	p.stateMu.Unlock()

	merged := make([]json.RawMessage, 0, len(base)+len(custom))
	merged = append(merged, base...)
	for _, d := range custom {
		raw, _ := json.Marshal(d)
		merged = append(merged, raw)
	}

	notif := map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/publishDiagnostics",
		"params": map[string]any{
			"uri":         uri,
			"diagnostics": merged,
		},
	}
	out, _ := json.Marshal(notif)
	_ = writeLSPMessage(p.out, &p.toClientMu, out)
}

// filterCompletionResult removes completion items that would import packages
// forbidden by the active architecture rules.
func (p *LSPProxy) filterCompletionResult(activeFile string, rawResult json.RawMessage) json.RawMessage {
	rules := p.rules.Get()
	if rules == nil || rules.ModulePath == "" {
		return rawResult
	}
	wsRoot := p.rules.Workspace()

	filterItems := func(items []map[string]any) []map[string]any {
		kept := make([]map[string]any, 0, len(items))
		for _, item := range items {
			if candidatePkg := extractCandidateImportPath(item, rules.ModulePath); candidatePkg != "" {
				if ok, _ := rules.EvaluateImport(wsRoot, activeFile, candidatePkg); !ok {
					continue
				}
			}
			kept = append(kept, item)
		}
		return kept
	}

	var listObj map[string]any
	if err := json.Unmarshal(rawResult, &listObj); err == nil {
		if rawItems, hasItems := listObj["items"]; hasItems {
			itemsBytes, _ := json.Marshal(rawItems)
			var items []map[string]any
			if json.Unmarshal(itemsBytes, &items) == nil {
				listObj["items"] = filterItems(items)
				out, _ := json.Marshal(listObj)
				return out
			}
		}
		return rawResult
	}

	var items []map[string]any
	if err := json.Unmarshal(rawResult, &items); err == nil {
		out, _ := json.Marshal(filterItems(items))
		return out
	}

	return rawResult
}

// forceFullDocumentSync changes the server capability to full document sync.
func forceFullDocumentSync(rawResult json.RawMessage) json.RawMessage {
	var res map[string]any
	if err := json.Unmarshal(rawResult, &res); err != nil {
		return rawResult
	}
	caps, ok := res["capabilities"].(map[string]any)
	if !ok {
		return rawResult
	}
	switch syncVal := caps["textDocumentSync"].(type) {
	case map[string]any:
		syncVal["change"] = 1
	case float64:
		caps["textDocumentSync"] = 1
	}
	out, _ := json.Marshal(res)
	return out
}

// uriToFilePath converts a file URI to a path for the current operating system.
// Non-file URIs are returned unchanged.
func uriToFilePath(rawURI string) string {
	return uriToFilePathForOS(rawURI, runtime.GOOS)
}

// uriToFilePathForOS converts a file URI using the path conventions of goos.
func uriToFilePathForOS(rawURI, goos string) string {
	u, err := url.Parse(rawURI)
	if err != nil || u.Scheme != "file" {
		return rawURI
	}
	p := u.Path
	if goos == "windows" && len(p) > 2 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	return filepath.FromSlash(p)
}

// findRealGopls locates the gopls executable that the proxy should launch.
func findRealGopls() (string, error) {
	selfExe, _ := os.Executable()
	home, _ := os.UserHomeDir()
	return findRealGoplsWith(runtime.GOOS, os.Getenv("GOPLS_REAL_PATH"), selfExe, os.Getenv("PATH"), home)
}

// findRealGoplsWith searches customPath, pathEnv, and the Go bin directory for
// gopls, skipping selfExe to prevent the proxy from launching itself.
func findRealGoplsWith(goos, customPath, selfExe, pathEnv, homeDir string) (string, error) {
	if customPath != "" {
		return customPath, nil
	}

	selfReal, _ := filepath.EvalSymlinks(selfExe)

	binName := "gopls"
	if goos == "windows" {
		binName = "gopls.exe"
	}

	for _, dir := range filepath.SplitList(pathEnv) {
		candidate := filepath.Join(dir, binName)
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() {
			continue
		}
		candReal, _ := filepath.EvalSymlinks(candidate)
		if selfReal != "" && candReal == selfReal {
			continue
		}
		return candidate, nil
	}

	if homeDir != "" {
		fallback := filepath.Join(homeDir, "go", "bin", binName)
		if _, statErr := os.Stat(fallback); statErr == nil {
			return fallback, nil
		}
	}

	return "", fmt.Errorf("%w in PATH or GOPATH/bin", ErrGoplsNotFound)
}

// extractCandidateImportPath finds a module import path exposed by a completion
// item's detail or additional text edits.
func extractCandidateImportPath(item map[string]any, modulePath string) string {
	if detail, ok := item["detail"].(string); ok {
		clean := strings.Trim(strings.TrimSpace(detail), `"`)
		if strings.HasPrefix(clean, modulePath) {
			return clean
		}
	}

	edits, ok := item["additionalTextEdits"].([]any)
	if !ok {
		return ""
	}
	for _, rawEdit := range edits {
		editMap, ok := rawEdit.(map[string]any)
		if !ok {
			continue
		}
		newText, _ := editMap["newText"].(string)
		if _, afterOpenQuote, found := strings.Cut(newText, `"`+modulePath); found {
			if suffix, _, closed := strings.Cut(afterOpenQuote, `"`); closed {
				return modulePath + suffix
			}
		}
	}
	return ""
}

// readLSPMessage reads one Content-Length-framed LSP message from r.
//
// It rejects oversized headers and bodies and returns framing or I/O errors.
func readLSPMessage(r *bufio.Reader) ([]byte, error) {
	contentLength := -1
	headerSize := 0
	for {
		lineBytes, err := readLSPHeaderLine(r, maxLSPHeaderSize-headerSize)
		if err != nil {
			return nil, err
		}
		headerSize += len(lineBytes)
		line := strings.TrimRight(string(lineBytes), "\r\n")
		if line == "" {
			break
		}
		key, val, ok := strings.Cut(line, ":")
		if ok && strings.EqualFold(strings.TrimSpace(key), "Content-Length") {
			rawLen := strings.TrimSpace(val)
			n, convErr := strconv.Atoi(rawLen)
			if convErr != nil {
				return nil, fmt.Errorf("%w: invalid Content-Length %q: %w", ErrInvalidLSPHeader, rawLen, convErr)
			}
			if n < 0 || n > maxLSPMessageSize {
				return nil, fmt.Errorf("%w: Content-Length %d exceeds supported range", ErrInvalidLSPHeader, n)
			}
			contentLength = n
		}
	}
	if contentLength < 0 {
		return nil, ErrMissingLength
	}
	body := make([]byte, contentLength)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, fmt.Errorf("read LSP message body: %w", err)
	}
	return body, nil
}

// readLSPHeaderLine reads one newline-terminated header line without exceeding
// maxSize bytes.
func readLSPHeaderLine(r *bufio.Reader, maxSize int) ([]byte, error) {
	var line []byte
	for {
		fragment, err := r.ReadSlice('\n')
		if len(line)+len(fragment) > maxSize {
			return nil, fmt.Errorf("%w: header exceeds %d bytes", ErrInvalidLSPHeader, maxLSPHeaderSize)
		}
		line = append(line, fragment...)
		if err == nil {
			return line, nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
	}
}

// writeLSPMessage writes a Content-Length-framed LSP message while holding mu.
func writeLSPMessage(w io.Writer, mu *sync.Mutex, body []byte) error {
	mu.Lock()
	defer mu.Unlock()

	header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(body))
	if _, err := io.WriteString(w, header); err != nil {
		return fmt.Errorf("write LSP header: %w", err)
	}
	if _, err := w.Write(body); err != nil {
		return fmt.Errorf("write LSP body: %w", err)
	}
	return nil
}
