package mcpclient

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/openvibely/openvibely/internal/applog"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/openvibely/openvibely/internal/httpclient"
	"github.com/openvibely/openvibely/internal/httpretry"
	"github.com/openvibely/openvibely/internal/models"
	anthropicclient "github.com/openvibely/openvibely/pkg/anthropic_client"
	"github.com/openvibely/openvibely/pkg/gitidentity"
)

// MCPServer represents a running MCP server subprocess.
type MCPServer struct {
	name       string
	kind       string // stdio or http/sse/ws (request/response over HTTP POST)
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stdout     *bufio.Reader
	url        string
	headers    map[string]string
	httpClient *http.Client
	mu         sync.Mutex
	nextID     atomic.Int64
	tools      []MCPTool
}

// MCPTool is a tool exposed by an MCP server.
type MCPTool struct {
	ServerName string
	Name       string          // original name from the server
	PrefixName string          // server__name for disambiguation
	Schema     json.RawMessage // JSON Schema input_schema
	Desc       string
}

// jsonRPCRequest is a JSON-RPC 2.0 request.
type jsonRPCRequest struct {
	JSONRPC string      `json:"jsonrpc"`
	ID      int64       `json:"id"`
	Method  string      `json:"method"`
	Params  interface{} `json:"params,omitempty"`
}

// jsonRPCResponse is a JSON-RPC 2.0 response.
type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// toolsListResult is the result from tools/list.
type toolsListResult struct {
	NextCursor *string `json:"nextCursor"`
	Tools      []struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		InputSchema json.RawMessage `json:"inputSchema"`
	} `json:"tools"`
}

// toolsCallResult is the result from tools/call.
type toolsCallResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError"`
}

// MCPManager manages multiple MCP server connections.
type MCPManager struct {
	servers []managedServerRef
}

var startServerFn = startServer

type managedServerRef struct {
	key string
	cfg models.MCPServerConfig
	srv *MCPServer
}

type sharedServerEntry struct {
	cfg        models.MCPServerConfig
	srv        *MCPServer
	refs       int
	persistent bool
	lastErr    string
	updatedAt  time.Time
}

var (
	sharedMu      sync.Mutex
	sharedServers = map[string]*sharedServerEntry{}
)

// mcpStartupConcurrency bounds how many cold MCP servers NewMCPManager starts at once.
const mcpStartupConcurrency = 4

type serverAcquireResult struct {
	key string
	srv *MCPServer
	err error
}

// NewMCPManager creates a manager and starts all configured MCP servers.
func NewMCPManager(ctx context.Context, configs []models.MCPServerConfig, workDir string) (*MCPManager, error) {
	if gitidentity.Configured(ctx) && len(configs) > 0 {
		identity, err := gitidentity.Resolve(ctx)
		if err != nil {
			return nil, err
		}
		encoded, err := json.Marshal(identity)
		if err != nil {
			return nil, err
		}
		scope := fmt.Sprintf("%x", sha256.Sum256(encoded))
		configs = append([]models.MCPServerConfig(nil), configs...)
		for i, cfg := range configs {
			if cfg.Type != "stdio" && (cfg.Type != "" || cfg.URL != "") {
				continue
			}
			vars := make(map[string]string, len(cfg.Env)+1)
			for k, v := range cfg.Env {
				vars[k] = v
			}
			vars["OV_GIT_IDENTITY_SCOPE"] = scope
			configs[i].Env = vars
		}
	}

	// Avoid worker bookkeeping on the common single-server path.
	if len(configs) == 1 {
		cfg := configs[0]
		srv, err := acquireServer(ctx, cfg, workDir, false)
		if ctxErr := ctx.Err(); ctxErr != nil {
			if srv != nil {
				releaseServer(cfg)
			}
			return nil, fmt.Errorf("starting MCP servers: %w", ctxErr)
		}
		if err != nil {
			return nil, fmt.Errorf("starting MCP servers failed: %s: %v", cfg.Name, err)
		}
		return &MCPManager{servers: []managedServerRef{{key: serverConfigKey(cfg), cfg: cfg, srv: srv}}}, nil
	}
	results := make([]serverAcquireResult, len(configs))
	firstIdx := make(map[string]int, len(configs))
	var cold []int
	for i, cfg := range configs {
		key := serverConfigKey(cfg)
		results[i].key = key
		if _, dup := firstIdx[key]; dup {
			continue
		}
		firstIdx[key] = i
		if srv := acquireWarmServer(key, false); srv != nil {
			results[i].srv = srv
			continue
		}
		cold = append(cold, i)
	}

	acquireColdServers(ctx, configs, cold, workDir, false, results)

	// Duplicates reuse the first entry's outcome so they never launch another process,
	// while still holding their own reference to keep Close symmetric.
	for i := range configs {
		first := firstIdx[results[i].key]
		if first == i {
			continue
		}
		if results[first].err != nil {
			results[i].err = results[first].err
			continue
		}
		results[i].srv = acquireWarmServer(results[i].key, false)
	}

	if err := ctx.Err(); err != nil {
		for i, r := range results {
			if r.srv != nil {
				releaseServer(configs[i])
			}
		}
		return nil, fmt.Errorf("starting MCP servers: %w", err)
	}

	m := &MCPManager{}
	var errs []string
	for i, cfg := range configs {
		r := results[i]
		if r.err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", cfg.Name, r.err))
			applog.Infof("[mcp] skipping server %q: %v", cfg.Name, r.err)
			continue
		}
		m.servers = append(m.servers, managedServerRef{
			key: r.key,
			cfg: cfg,
			srv: r.srv,
		})
	}

	if len(m.servers) == 0 && len(errs) > 0 {
		return nil, fmt.Errorf("starting MCP servers failed: %s", strings.Join(errs, " | "))
	}
	if len(errs) > 0 {
		applog.Infof("[mcp] started %d/%d MCP servers (%d skipped)", len(m.servers), len(configs), len(errs))
	}
	return m, nil
}

// EnsurePersistentServers starts MCP servers in persistent mode so sessions can reuse them.
func EnsurePersistentServers(ctx context.Context, configs []models.MCPServerConfig, workDir string) error {
	var errs []string
	started := 0
	results := acquirePersistentServers(ctx, configs, workDir)
	for i, cfg := range configs {
		r := results[i]
		if r.err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", cfg.Name, r.err))
			applog.Infof("[mcp] persistent server %q failed: %v", cfg.Name, r.err)
			continue
		}
		started++
		if r.srv != nil {
			releaseServer(cfg)
		}
	}
	if started == 0 && len(errs) > 0 {
		return fmt.Errorf("starting persistent MCP servers failed: %s", strings.Join(errs, " | "))
	}
	if len(errs) > 0 {
		return fmt.Errorf("partial persistent MCP startup: %s", strings.Join(errs, " | "))
	}
	return nil
}

// ReconcilePersistentServers ensures exactly the provided persistent MCP servers are active.
// Servers not present in configs are removed from persistent mode and stopped when unreferenced.
func ReconcilePersistentServers(ctx context.Context, configs []models.MCPServerConfig, workDir string) error {
	desired := make(map[string]models.MCPServerConfig, len(configs))
	ordered := make([]models.MCPServerConfig, 0, len(configs))
	for _, cfg := range configs {
		key := serverConfigKey(cfg)
		if _, exists := desired[key]; exists {
			continue
		}
		desired[key] = cfg
		ordered = append(ordered, cfg)
	}

	var errs []string
	started := 0
	results := acquirePersistentServers(ctx, ordered, workDir)
	for i, cfg := range ordered {
		r := results[i]
		if r.err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", cfg.Name, r.err))
			applog.Infof("[mcp] reconcile persistent server %q failed: %v", cfg.Name, r.err)
			continue
		}
		started++
		if r.srv != nil {
			releaseServer(cfg)
		}
	}

	var toClose []*MCPServer
	now := time.Now().UTC()
	sharedMu.Lock()
	for key, entry := range sharedServers {
		if !entry.persistent {
			continue
		}
		if _, keep := desired[key]; keep {
			continue
		}
		entry.persistent = false
		entry.updatedAt = now
		if entry.refs == 0 && entry.srv != nil {
			toClose = append(toClose, entry.srv)
			entry.srv = nil
		}
		if entry.refs == 0 && entry.srv == nil {
			delete(sharedServers, key)
		}
	}
	sharedMu.Unlock()

	for _, srv := range toClose {
		srv.Close()
	}

	if len(ordered) > 0 && started == 0 && len(errs) > 0 {
		return fmt.Errorf("reconciling persistent MCP servers failed: %s", strings.Join(errs, " | "))
	}
	if len(errs) > 0 {
		return fmt.Errorf("partial persistent MCP reconcile: %s", strings.Join(errs, " | "))
	}
	return nil
}

// PersistentRuntimeState returns MCP server runtime status snapshots for UI display.
func PersistentRuntimeState() []models.PluginRuntimeMCP {
	sharedMu.Lock()
	defer sharedMu.Unlock()

	out := make([]models.PluginRuntimeMCP, 0, len(sharedServers))
	for _, entry := range sharedServers {
		if !entry.persistent {
			continue
		}
		status := "stopped"
		toolCount := 0
		if entry.srv != nil {
			status = "running"
			toolCount = len(entry.srv.tools)
		} else if strings.TrimSpace(entry.lastErr) != "" {
			status = "failed"
		}
		out = append(out, models.PluginRuntimeMCP{
			Name:      strings.TrimSpace(entry.cfg.Name),
			Status:    status,
			Error:     strings.TrimSpace(entry.lastErr),
			ToolCount: toolCount,
			UpdatedAt: entry.updatedAt.UTC().Format(time.RFC3339),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

// acquirePersistentServers takes one persistent reference per config, in config order.
// Distinct cold servers start concurrently (bounded by mcpStartupConcurrency); duplicate
// keys reuse the first entry's outcome and take their own warm reference.
func acquirePersistentServers(ctx context.Context, configs []models.MCPServerConfig, workDir string) []serverAcquireResult {
	results := make([]serverAcquireResult, len(configs))
	firstIdx := make(map[string]int, len(configs))
	var cold []int
	for i, cfg := range configs {
		key := serverConfigKey(cfg)
		results[i].key = key
		if _, dup := firstIdx[key]; dup {
			continue
		}
		firstIdx[key] = i
		cold = append(cold, i)
	}

	acquireColdServers(ctx, configs, cold, workDir, true, results)

	for i := range configs {
		first := firstIdx[results[i].key]
		if first == i {
			continue
		}
		if results[first].err != nil {
			results[i].err = results[first].err
			continue
		}
		results[i].srv = acquireWarmServer(results[i].key, true)
	}
	return results
}

func acquireColdServers(ctx context.Context, configs []models.MCPServerConfig, idxs []int, workDir string, persistent bool, results []serverAcquireResult) {
	acquire := func(i int) {
		if err := ctx.Err(); err != nil {
			results[i].err = err
			return
		}
		results[i].srv, results[i].err = acquireServer(ctx, configs[i], workDir, persistent)
	}

	workers := min(mcpStartupConcurrency, len(idxs))
	if workers <= 1 {
		for _, i := range idxs {
			acquire(i)
		}
		return
	}

	jobs := make(chan int)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := range jobs {
				acquire(i)
			}
		})
	}
	for _, i := range idxs {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
}

// acquireWarmServer takes a reference on an already running server, or returns nil.
func acquireWarmServer(key string, persistent bool) *MCPServer {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	existing := sharedServers[key]
	if existing == nil || existing.srv == nil {
		return nil
	}
	existing.refs++
	if persistent {
		existing.persistent = true
	}
	existing.updatedAt = time.Now().UTC()
	return existing.srv
}

func acquireServer(ctx context.Context, cfg models.MCPServerConfig, workDir string, persistent bool) (*MCPServer, error) {
	key := serverConfigKey(cfg)

	if srv := acquireWarmServer(key, persistent); srv != nil {
		return srv, nil
	}

	srv, startErr := startServerFn(ctx, cfg, workDir)
	now := time.Now().UTC()

	sharedMu.Lock()
	defer sharedMu.Unlock()

	entry := sharedServers[key]
	if entry == nil {
		entry = &sharedServerEntry{cfg: cfg}
		sharedServers[key] = entry
	}
	if persistent {
		entry.persistent = true
	}
	entry.updatedAt = now

	// Another goroutine may have started it while we were outside the lock.
	if entry.srv != nil {
		entry.refs++
		entry.lastErr = ""
		if startErr == nil && srv != nil && srv != entry.srv {
			go srv.Close()
		}
		return entry.srv, nil
	}

	if startErr != nil {
		entry.lastErr = startErr.Error()
		return nil, startErr
	}

	entry.srv = srv
	entry.lastErr = ""
	entry.refs++
	return srv, nil
}

func releaseServer(cfg models.MCPServerConfig) {
	key := serverConfigKey(cfg)
	var toClose *MCPServer

	sharedMu.Lock()
	entry := sharedServers[key]
	if entry == nil {
		sharedMu.Unlock()
		return
	}
	if entry.refs > 0 {
		entry.refs--
	}
	entry.updatedAt = time.Now().UTC()
	if entry.refs == 0 && !entry.persistent && entry.srv != nil {
		toClose = entry.srv
		entry.srv = nil
	}
	sharedMu.Unlock()

	if toClose != nil {
		toClose.Close()
	}
}

func serverConfigKey(cfg models.MCPServerConfig) string {
	name := strings.TrimSpace(strings.ToLower(cfg.Name))
	kind := strings.TrimSpace(strings.ToLower(cfg.Type))
	// Fold DNS hostnames, preserving case-sensitive paths, queries and IPv6 zone IDs.
	serverURL := strings.TrimSpace(cfg.URL)
	if u, err := url.Parse(serverURL); err == nil && u.Host != "" && !strings.Contains(u.Host, "%") {
		u.Host = strings.ToLower(u.Host)
		serverURL = u.String()
	}
	cmd := strings.Join(trimmedSlice(cfg.Command), "\x1f")
	env := canonicalMap(cfg.Env)
	headers := canonicalMap(cfg.Headers)
	return strings.Join([]string{name, kind, serverURL, cmd, env, headers}, "\x1e")
}

func trimmedSlice(parts []string) []string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func canonicalMap(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	pairs := make([]string, 0, len(m))
	for k, v := range m {
		key := strings.ToLower(strings.TrimSpace(k))
		if key == "" {
			continue
		}
		pairs = append(pairs, key+"="+strings.TrimSpace(v))
	}
	sort.Strings(pairs)
	return strings.Join(pairs, "\x1f")
}

func startServer(ctx context.Context, cfg models.MCPServerConfig, workDir string) (*MCPServer, error) {
	srv := &MCPServer{
		name: cfg.Name,
		kind: strings.ToLower(strings.TrimSpace(cfg.Type)),
	}
	if srv.kind == "" {
		if cfg.URL != "" {
			srv.kind = "http"
		} else {
			srv.kind = "stdio"
		}
	}

	switch srv.kind {
	case "stdio":
		if len(cfg.Command) == 0 {
			return nil, fmt.Errorf("MCP server %q has no command", cfg.Name)
		}
		cmd := exec.CommandContext(ctx, cfg.Command[0], cfg.Command[1:]...)
		cmd.Dir = workDir
		cmd.Stderr = os.Stderr
		cmd.Env = os.Environ()
		for k, v := range cfg.Env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		var envErr error
		cmd.Env, envErr = gitidentity.Environment(ctx, cmd.Env)
		if envErr != nil {
			return nil, envErr
		}
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("starting process: %w", err)
		}
		srv.cmd = cmd
		srv.stdin = stdin
		srv.stdout = bufio.NewReader(stdout)

	case "http", "sse", "ws":
		if strings.TrimSpace(cfg.URL) == "" {
			return nil, fmt.Errorf("MCP server %q requires URL for type %q", cfg.Name, srv.kind)
		}
		srv.url = strings.TrimSpace(cfg.URL)
		srv.headers = map[string]string{}
		for k, v := range cfg.Headers {
			srv.headers[k] = v
		}
		srv.httpClient = httpclient.New(httpclient.MCPTimeout)

	default:
		return nil, fmt.Errorf("unsupported MCP type %q for server %q", cfg.Type, cfg.Name)
	}

	// Initialize with JSON-RPC initialize handshake
	if err := srv.initialize(ctx); err != nil {
		srv.Close()
		return nil, fmt.Errorf("MCP initialize: %w", err)
	}

	// Fetch tool list
	if err := srv.fetchTools(ctx); err != nil {
		srv.Close()
		return nil, fmt.Errorf("fetching tools: %w", err)
	}

	return srv, nil
}

func (s *MCPServer) call(ctx context.Context, method string, params interface{}) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.kind == "stdio" {
		// Shared streams require each request and response to finish together.
		s.mu.Lock()
		defer s.mu.Unlock()
	}

	id := s.nextID.Add(1)
	req := jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}

	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if s.kind == "stdio" {
		data = append(data, '\n')
		if _, err := s.stdin.Write(data); err != nil {
			return nil, fmt.Errorf("writing to MCP server: %w", err)
		}

		// Read response lines until we find our ID
		for {
			line, err := s.stdout.ReadBytes('\n')
			if err != nil {
				return nil, fmt.Errorf("reading from MCP server: %w", err)
			}
			line = []byte(strings.TrimSpace(string(line)))
			if len(line) == 0 {
				continue
			}

			var resp jsonRPCResponse
			if err := json.Unmarshal(line, &resp); err != nil {
				// Could be a notification, skip
				continue
			}
			if resp.ID == id {
				if resp.Error != nil {
					return nil, fmt.Errorf("MCP error %d: %s", resp.Error.Code, resp.Error.Message)
				}
				return resp.Result, nil
			}
		}
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	for k, v := range s.headers {
		httpReq.Header.Set(k, v)
	}
	if method == "tools/call" {
		// A failed response does not mean the remote action did not happen.
		// Disable body replay for both the retry helper and net/http (including
		// 307/308 redirects and transport retries with idempotency headers).
		// A JSON-RPC ID alone is not a server-side deduplication contract.
		httpReq.GetBody = nil
	}
	httpResp, err := httpretry.DoRequest(s.httpClient, httpReq)
	if err != nil {
		return nil, fmt.Errorf("MCP HTTP request failed: %w", err)
	}
	defer httpResp.Body.Close()
	body, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading MCP HTTP response: %w", err)
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return nil, fmt.Errorf("MCP HTTP %d: %s", httpResp.StatusCode, strings.TrimSpace(string(body)))
	}

	var resp jsonRPCResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("parsing MCP HTTP response: %w", err)
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("MCP error %d: %s", resp.Error.Code, resp.Error.Message)
	}
	return resp.Result, nil
}

func (s *MCPServer) initialize(ctx context.Context) error {
	params := map[string]interface{}{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]interface{}{},
		"clientInfo": map[string]string{
			"name":    "openvibely",
			"version": "1.0.0",
		},
	}
	_, err := s.call(ctx, "initialize", params)
	if err != nil {
		return err
	}
	if s.kind != "stdio" {
		return nil
	}
	// Send initialized notification (no response expected)
	s.mu.Lock()
	defer s.mu.Unlock()
	notif := map[string]interface{}{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	}
	data, _ := json.Marshal(notif)
	data = append(data, '\n')
	_, err = s.stdin.Write(data)
	return err
}

func (s *MCPServer) fetchTools(ctx context.Context) error {
	params := map[string]interface{}{}
	seen := make(map[string]bool)
	var tools []MCPTool
	for {
		result, err := s.call(ctx, "tools/list", params)
		if err != nil {
			return err
		}
		var listing toolsListResult
		if err := json.Unmarshal(result, &listing); err != nil {
			return fmt.Errorf("parsing tools list: %w", err)
		}

		for _, t := range listing.Tools {
			tools = append(tools, MCPTool{
				ServerName: s.name,
				Name:       t.Name,
				PrefixName: s.name + "__" + t.Name,
				Schema:     t.InputSchema,
				Desc:       t.Description,
			})
		}

		if listing.NextCursor == nil {
			break
		}
		cursor := *listing.NextCursor
		if seen[cursor] {
			return fmt.Errorf("tools/list returned a repeated cursor")
		}
		seen[cursor] = true
		params["cursor"] = cursor
	}
	s.tools = tools
	applog.Infof("[mcp] server %q: %d tools available", s.name, len(s.tools))
	return nil
}

// Execute calls a tool on this server and returns the result text.
func (s *MCPServer) Execute(ctx context.Context, toolName string, args map[string]interface{}) (string, bool, error) {
	params := map[string]interface{}{
		"name":      toolName,
		"arguments": args,
	}
	result, err := s.call(ctx, "tools/call", params)
	if err != nil {
		return "", true, err
	}
	var callResult toolsCallResult
	if err := json.Unmarshal(result, &callResult); err != nil {
		return "", true, fmt.Errorf("parsing tool result: %w", err)
	}
	var texts []string
	for _, c := range callResult.Content {
		if c.Text != "" {
			texts = append(texts, c.Text)
		}
	}
	return strings.Join(texts, "\n"), callResult.IsError, nil
}

// Close kills the server subprocess.
func (s *MCPServer) Close() {
	if s.kind == "stdio" {
		if s.stdin != nil {
			s.stdin.Close()
		}
		if s.cmd != nil && s.cmd.Process != nil {
			s.cmd.Process.Kill()
			s.cmd.Wait()
		}
	}
}

// ToolDefinitions returns all MCP tools as Anthropic API ToolDefinitions.
func (m *MCPManager) ToolDefinitions() []anthropicclient.ToolDefinition {
	var defs []anthropicclient.ToolDefinition
	for _, ref := range m.servers {
		for _, t := range ref.srv.tools {
			defs = append(defs, anthropicclient.ToolDefinition{
				Name:        t.PrefixName,
				Description: fmt.Sprintf("[MCP:%s] %s", t.ServerName, t.Desc),
				InputSchema: t.Schema,
			})
		}
	}
	return defs
}

// ExecuteTool routes a tool call to the correct MCP server.
// Returns output text, isError, and any error.
func (m *MCPManager) ExecuteTool(ctx context.Context, prefixedName string, args map[string]interface{}) (string, bool, error) {
	for _, ref := range m.servers {
		for _, t := range ref.srv.tools {
			if t.PrefixName == prefixedName {
				return ref.srv.Execute(ctx, t.Name, args)
			}
		}
	}
	return "", true, fmt.Errorf("unknown MCP tool: %s", prefixedName)
}

// IsMCPTool checks if a tool name belongs to an MCP server.
func (m *MCPManager) IsMCPTool(name string) bool {
	for _, ref := range m.servers {
		for _, t := range ref.srv.tools {
			if t.PrefixName == name {
				return true
			}
		}
	}
	return false
}

// Close shuts down all MCP servers.
func (m *MCPManager) Close() {
	for _, ref := range m.servers {
		releaseServer(ref.cfg)
	}
}
