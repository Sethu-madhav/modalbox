package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/boxops"
	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/ssh"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	protocolVersion    = "2024-11-05"
	serverName         = "modalbox"
	serverVersion      = "0.1.0"
	maxMessageBytes    = 16 << 20 // 16 MiB
	maxExecOutputBytes = 4 << 20  // 4 MiB per stream
	defaultEventLimit  = 20

	stdioQueueLen = 64
	// maxConcurrentRequests limits the boxes that commands run in at the same
	// time and, separately, the requests about runs that are answered at once.
	maxConcurrentRequests = 16
	// defaultAnswerWait is how long a stopping server lets answers in progress
	// finish. One that is written to a client that no longer reads never does.
	defaultAnswerWait = 5 * time.Second
)

// Standard JSON-RPC 2.0 error codes.
const (
	errCodeParseError     = -32700
	errCodeInvalidRequest = -32600
	errCodeMethodNotFound = -32601
	errCodeInvalidParams  = -32602
	errCodeInternalError  = -32603
)

// PublicKeyProvider resolves or generates the SSH public key to inject into newly created boxes.
type PublicKeyProvider func(cfg *types.Config) (string, error)

// ServerOption configures optional behavior on an MCP Server.
type ServerOption func(*Server)

// WithPublicKeyProvider overrides the SSH public key provider used by modalbox_create.
func WithPublicKeyProvider(fn PublicKeyProvider) ServerOption {
	return func(s *Server) {
		s.pubKeyProvider = fn
	}
}

func defaultPublicKeyProvider(cfg *types.Config) (string, error) {
	_, pubKey, _, err := ssh.EnsureSSHKeypair(cfg)
	if err != nil {
		return "", err
	}
	return pubKey, nil
}

// Server implements a Model Context Protocol (MCP) JSON-RPC 2.0 server over stdio and HTTP.
type Server struct {
	store          types.Store
	lifecycle      types.LifecycleClient
	cfg            *types.Config
	version        string
	pubKeyProvider PublicKeyProvider
	runs           *runManager // nil unless WithRuns
	writeMu        sync.Mutex
	answerWait     time.Duration
}

// NewServer constructs an MCP server backed by store, lifecycle, and cfg.
func NewServer(store types.Store, lifecycle types.LifecycleClient, cfg *types.Config) *Server {
	return NewServerWithOptions(store, lifecycle, cfg)
}

// NewServerWithOptions constructs an MCP server backed by store, lifecycle, cfg, and optional overrides.
func NewServerWithOptions(store types.Store, lifecycle types.LifecycleClient, cfg *types.Config, opts ...ServerOption) *Server {
	if cfg == nil {
		cfg = &types.Config{
			ProxyAddr: types.DefaultProxyAddr,
			AppName:   types.DefaultAppName,
		}
	}
	s := &Server{
		store:          store,
		lifecycle:      lifecycle,
		cfg:            cfg,
		version:        serverVersion,
		pubKeyProvider: defaultPublicKeyProvider,
		answerWait:     defaultAnswerWait,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// --- JSON-RPC 2.0 & MCP wire types ---

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type initializeResult struct {
	ProtocolVersion string             `json:"protocolVersion"`
	Capabilities    serverCapabilities `json:"capabilities"`
	ServerInfo      serverInfo         `json:"serverInfo"`
}

type serverCapabilities struct {
	Tools map[string]any `json:"tools"`
}

type serverInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type toolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type toolsListResult struct {
	Tools []toolDefinition `json:"tools"`
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolCallResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

// ServeStdio serves JSON-RPC 2.0 MCP requests from in and writes responses to
// out, one JSON message per line in both directions.
//
// Commands in different boxes run at the same time, up to maxConcurrentRequests,
// and calls that only read local state overlap them. Calls for the same box keep
// their order. Everything else runs alone and in order (see callLane). Requests
// that look at or cancel runs, and ping, are answered at once, whatever else is
// going on. So answers can be in another order than their requests.
//
// When in ends, a write fails, or ctx is done, active runs are stopped at once,
// and ServeStdio returns after their sandboxes are removed (see StopRuns) and
// the calls in progress have ended: one that is waking a box must not be left
// halfway. When in ends, the requests before that are answered first. When ctx is
// done it returns without waiting for a blocked read of in.
//
// A message over maxMessageBytes is skipped and answered with an error. It does
// not end the server, because that would end the runs as well.
func (s *Server) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	// concurrent counts the requests that are not completely answered yet. Once
	// closing is set nothing is added to it, as Add must not race with Wait.
	var (
		concurrentMu sync.Mutex
		concurrent   sync.WaitGroup
		closing      bool
	)
	// Deferred first, so it runs after StopRuns, which ends the status calls that
	// wait for a run and must not be held up by a client that stopped reading.
	defer func() {
		concurrentMu.Lock()
		closing = true
		concurrentMu.Unlock()
		waitAtMost(&concurrent, s.answerWait)
	}()
	// working counts the calls from the queue that are still being carried out,
	// without the writing of their answers. Only the loop below adds to it.
	var working sync.WaitGroup
	defer working.Wait()
	stopRuns := sync.OnceFunc(s.StopRuns)
	defer stopRuns()
	// Not only on return: a request in progress can hold that up.
	defer context.AfterFunc(ctx, s.runs.beginStop)()

	arrived := make(chan stdioCall)
	finished := make(chan string) // the lane of a call whose answer is written
	writeFailed := make(chan error, 1)
	quit := make(chan struct{})
	defer close(quit)
	write := func(respBytes []byte) {
		// One Write under a lock per response, so responses never mix.
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		if _, err := out.Write(append(respBytes, '\n')); err != nil {
			s.runs.beginStop()
			select {
			case writeFailed <- fmt.Errorf("write mcp response: %w", err):
			default:
			}
		}
	}

	slots := make(chan struct{}, maxConcurrentRequests)
	// answerNow starts answering payload unless too much is going on already. The
	// calls from the queue don't use these slots.
	answerNow := func(payload []byte) bool {
		select {
		case slots <- struct{}{}:
		default:
			return false
		}
		concurrentMu.Lock()
		defer concurrentMu.Unlock()
		if closing {
			return false
		}
		concurrent.Go(func() {
			defer func() { <-slots }()
			if respBytes, shouldReply := s.HandleRequest(ctx, payload); shouldReply {
				write(respBytes)
			}
		})
		return true
	}
	go func() {
		br := bufio.NewReaderSize(in, 64*1024)
		for {
			payload, err := readMessage(br, maxMessageBytes)
			fatal := err != nil && !errors.Is(err, errMessageTooLarge)
			call := stdioCall{payload: payload, err: err}
			if fatal {
				// The client is gone, so nobody can follow or cancel its runs. The
				// calls in progress can take long, and the client may kill this
				// process before they end, so report what is left of the runs now.
				s.runs.beginStop()
				go stopRuns()
			} else if err == nil {
				if s.answersConcurrently(payload) && answerNow(payload) {
					continue
				}
				call.lane = callLane(payload)
			}
			select {
			case arrived <- call:
			case <-quit:
				return
			}
			if fatal {
				return
			}
		}
	}()

	// start carries out a call from the queue. Its lane stays in use until the
	// answer is written, so a client that reads slowly can't make answers pile up.
	start := func(call stdioCall) {
		working.Add(1)
		concurrent.Go(func() {
			respBytes, shouldReply := []byte(nil), true
			if call.err != nil {
				// Its id is unknown, because the message was not kept.
				respBytes = marshalError(nil, errCodeInvalidRequest, call.err.Error())
			} else {
				respBytes, shouldReply = s.HandleRequest(ctx, call.payload)
			}
			working.Done()
			if shouldReply {
				write(respBytes)
			}
			select {
			case finished <- call.lane:
			case <-quit:
			}
		})
	}

	var queue callQueue
	for {
		// Checked before anything is started, which could be a new sandbox.
		if err := ctx.Err(); err != nil {
			return err
		}
		select {
		case err := <-writeFailed:
			return err
		default:
		}
		if call, ok := queue.next(); ok {
			if call.err != nil && !errors.Is(call.err, errMessageTooLarge) {
				// Everything that came before the end is answered.
				if errors.Is(call.err, io.EOF) {
					return nil
				}
				return call.err
			}
			start(call)
			continue
		}
		more := arrived
		if len(queue.waiting) >= stdioQueueLen {
			more = nil
		}
		select {
		case <-ctx.Done():
		case err := <-writeFailed:
			return err
		case lane := <-finished:
			queue.finished(lane)
		case call := <-more:
			queue.add(call)
		}
	}
}

// waitAtMost waits for wg, but no longer than d.
func waitAtMost(wg *sync.WaitGroup, d time.Duration) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

// answersConcurrently reports whether a request may be answered while another
// one is in progress: those that must get through during a long modalbox_exec
// and that no other request's outcome depends on.
func (s *Server) answersConcurrently(payload []byte) bool {
	var req struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if s.runs == nil || json.Unmarshal(payload, &req) != nil {
		return false
	}
	switch req.Method {
	case "ping":
		return true
	case "tools/call":
		return req.Params.Name == toolNameRunStatus || req.Params.Name == toolNameRunCancel
	}
	return false
}

// errMessageTooLarge is returned by readMessage for a message that it skipped.
// The next one can still be read.
var errMessageTooLarge = errors.New("message too large")

// readMessage returns the next line that is not blank, of at most limit bytes.
// It keeps no more than that in memory.
func readMessage(br *bufio.Reader, limit int) ([]byte, error) {
	for {
		line, err := readLine(br, limit+len("\r\n"))
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			if err != nil {
				return nil, err
			}
			continue
		}
		if len(line) > limit {
			return nil, tooLarge(limit)
		}
		return line, nil
	}
}

func tooLarge(limit int) error {
	return fmt.Errorf("%w: the limit is %d bytes", errMessageTooLarge, limit)
}

// readLine reads through the next newline. At the end of the input it returns
// what is left along with io.EOF. It skips a line of more than limit bytes and
// returns errMessageTooLarge.
func readLine(br *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	skip := false
	for {
		frag, err := br.ReadSlice('\n')
		if skip = skip || len(line)+len(frag) > limit; skip {
			line = nil
		} else {
			line = append(line, frag...)
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
		case err != nil && !errors.Is(err, io.EOF):
			return nil, err
		case skip:
			return nil, tooLarge(limit) // after an EOF, the next read reports that
		default:
			return line, err
		}
	}
}

// HandleRequest processes a single JSON-RPC 2.0 payload and returns the serialized JSON response
// along with whether a response should be sent (false for JSON-RPC notifications).
func (s *Server) HandleRequest(ctx context.Context, reqBytes []byte) ([]byte, bool) {
	var req rpcRequest
	if err := json.Unmarshal(reqBytes, &req); err != nil {
		return marshalError(json.RawMessage("null"), errCodeParseError, fmt.Sprintf("parse error: %v", err)), true
	}

	id := bytes.TrimSpace(req.ID)
	isNotification := len(id) == 0

	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		if isNotification {
			return nil, false
		}
		return marshalError(id, errCodeInvalidRequest, "invalid JSON-RPC 2.0 request"), true
	}

	switch req.Method {
	case "notifications/initialized":
		return nil, false

	case "initialize":
		if isNotification {
			return nil, false
		}
		return marshalResult(id, initializeResult{
			ProtocolVersion: protocolVersion,
			Capabilities: serverCapabilities{
				Tools: map[string]any{},
			},
			ServerInfo: serverInfo{
				Name:    serverName,
				Version: s.version,
			},
		}), true

	case "ping":
		if isNotification {
			return nil, false
		}
		return marshalResult(id, map[string]any{}), true

	case "tools/list":
		if isNotification {
			return nil, false
		}
		return marshalResult(id, toolsListResult{
			Tools: s.allToolDefinitions(),
		}), true

	case "tools/call":
		if isNotification {
			return nil, false
		}
		var params toolCallParams
		if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.Name) == "" {
			return marshalError(id, errCodeInvalidParams, "invalid tools/call params: tool name is required"), true
		}
		res := s.callTool(ctx, params.Name, params.Arguments)
		return marshalResult(id, res), true

	default:
		if isNotification || strings.HasPrefix(req.Method, "notifications/") {
			return nil, false
		}
		return marshalError(id, errCodeMethodNotFound, fmt.Sprintf("method %q not found", req.Method)), true
	}
}

func marshalResult(id json.RawMessage, result any) []byte {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	b, err := json.Marshal(rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
	if err != nil {
		return marshalError(id, errCodeInternalError, fmt.Sprintf("marshal result: %v", err))
	}
	return b
}

func marshalError(id json.RawMessage, code int, message string) []byte {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	b, _ := json.Marshal(rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &rpcError{
			Code:    code,
			Message: message,
		},
	})
	return b
}

func toolJSONResult(v any) toolCallResult {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return toolErrorResult(fmt.Sprintf("marshal tool result: %v", err))
	}
	return toolCallResult{
		Content: []toolContent{{Type: "text", Text: string(b)}},
	}
}

func toolErrorResult(msg string) toolCallResult {
	return toolCallResult{
		Content: []toolContent{{Type: "text", Text: msg}},
		IsError: true,
	}
}

// withWarnings adds warnings to an error, which has no field for them.
func withWarnings(res toolCallResult, warnings []string) toolCallResult {
	for _, w := range warnings {
		res.Content[0].Text += "\nWarning: " + w
	}
	return res
}

// --- Tool Definitions ---

func (s *Server) allToolDefinitions() []toolDefinition {
	defs := toolDefinitions()
	if s.runs != nil {
		defs = append(defs, runToolDefinitions(s.runs.cfg.AllowedDirs)...)
	}
	return defs
}

func toolDefinitions() []toolDefinition {
	return []toolDefinition{
		{
			Name:        "modalbox_list",
			Description: "List all modalbox devboxes including profile, GPU, status, SSH host, exposed port tunnel URLs, and last active timestamp.",
			InputSchema: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
		},
		{
			Name:        "modalbox_create",
			Description: "Create a new modalbox devbox sandbox on Modal.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "Unique box name (lowercase letters, digits, hyphens).",
					},
					"profile": map[string]any{
						"type":        "string",
						"enum":        []string{"dev", "lite", "gpu"},
						"description": "Machine profile: dev (VM persistent), lite (gVisor persistent), or gpu (gVisor + GPU). Default: gpu if gpu is given, otherwise dev.",
					},
					"gpu": map[string]any{
						"type":        "string",
						"description": "GPU to attach; implies the gpu profile. " + types.GPUHelp + ".",
					},
					"idle_secs": map[string]any{
						"type":        "integer",
						"description": "Idle timeout in seconds before auto-pausing.",
					},
					"services": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Optional services to enable inside the box (e.g. [\"comfyui\"]).",
					},
					"secrets": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Named Modal secrets to attach to the sandbox.",
					},
					"volumes": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Optional Modal Volumes to mount as \"<name>:</abs/mount/path>\" specs.",
					},
					"ports": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "integer", "minimum": 1, "maximum": 65535},
						"description": "Optional ports to expose (1-65535, e.g. [3000, 8000]). Each gets a public Modal tunnel URL that anyone who has it can use without logging in, so expose only what may be public. SSH and modalbox_exec need no port.",
					},
					"from": map[string]any{
						"type":        "string",
						"description": "Optional base image source to clone from: an existing box name, a saved snapshot ID, or a Modal image ID (im-...).",
					},
					"repo": map[string]any{
						"type":        "string",
						"description": "Optional git repository URL to clone into /home/dev/workspace.",
					},
				},
				"required":             []string{"name"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "modalbox_wake",
			Description: "Wake a paused or stopped modalbox devbox so it is running and ready for SSH/HTTP.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "Name of the box to wake.",
					},
				},
				"required":             []string{"name"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "modalbox_pause",
			Description: "Pause a running modalbox devbox to stop compute billing while preserving filesystem state.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "Name of the box to pause.",
					},
				},
				"required":             []string{"name"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "modalbox_exec",
			Description: "Execute a command inside a modalbox devbox (auto-wakes if paused) and return stdout, stderr, and exit_code. Runs like an SSH login: as user dev, with /home/dev/.modalbox_env loaded and the login PATH, in /home/dev/workspace unless workdir is given. Calls for different boxes can run at the same time; those for one box run one after another.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "Name of the target box.",
					},
					"command": map[string]any{
						"description": "Command to run as user dev: an argv string array (exec'd as is) or a shell command string (run with sh -c).",
						"oneOf": []map[string]any{
							{
								"type":  "array",
								"items": map[string]any{"type": "string"},
							},
							{
								"type": "string",
							},
						},
					},
					"workdir": map[string]any{
						"type":        "string",
						"description": "Optional absolute working directory inside the box (default /home/dev/workspace). Exit code 127 if it cannot be entered.",
					},
					"timeout_secs": map[string]any{
						"type":        "integer",
						"description": "Optional command timeout in seconds.",
					},
				},
				"required":             []string{"name", "command"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "modalbox_status",
			Description: "Refresh live status from Modal for a box and return box details along with recent lifecycle events.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "Name of the box to inspect.",
					},
					"event_limit": map[string]any{
						"type":        "integer",
						"description": "Maximum number of recent lifecycle events to return (default 20).",
					},
				},
				"required":             []string{"name"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "modalbox_snapshot",
			Description: "Take a reusable filesystem snapshot of a modalbox devbox so it can be cloned into new boxes.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "Name of the box to snapshot.",
					},
					"label": map[string]any{
						"type":        "string",
						"description": "Optional snapshot ID label (defaults to the Modal image ID im-...).",
					},
					"note": map[string]any{
						"type":        "string",
						"description": "Optional description for the snapshot.",
					},
				},
				"required":             []string{"name"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "modalbox_rm",
			Description: "Permanently terminate and remove a modalbox devbox. Requires explicit confirm: true.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "Name of the box to terminate and remove.",
					},
					"confirm": map[string]any{
						"type":        "boolean",
						"description": "Must be set to true to confirm destructive removal.",
					},
					"force": map[string]any{
						"type":        "boolean",
						"description": "If true, drop the local record even if the sandbox could not be terminated. The sandbox may then keep running and billing with nothing on record to find it by; the result has a warning with its ID, which the user must be told. Try without force first.",
					},
				},
				"required":             []string{"name", "confirm"},
				"additionalProperties": false,
			},
		},
	}
}

// --- Tool Dispatch & Implementations ---

func (s *Server) callTool(ctx context.Context, name string, rawArgs json.RawMessage) toolCallResult {
	if s.runs != nil {
		switch name {
		case toolNameRecipes:
			return s.toolRecipes(rawArgs)
		case toolNameRun:
			return s.toolRun(ctx, rawArgs)
		case toolNameRunStatus:
			return s.toolRunStatus(ctx, rawArgs)
		case toolNameRunCancel:
			return s.toolRunCancel(rawArgs)
		}
	}
	switch name {
	case "modalbox_list":
		return s.toolList(ctx, rawArgs)
	case "modalbox_create":
		return s.toolCreate(ctx, rawArgs)
	case "modalbox_wake":
		return s.toolWake(ctx, rawArgs)
	case "modalbox_pause":
		return s.toolPause(ctx, rawArgs)
	case "modalbox_exec":
		return s.toolExec(ctx, rawArgs)
	case "modalbox_status":
		return s.toolStatus(ctx, rawArgs)
	case "modalbox_snapshot":
		return s.toolSnapshot(ctx, rawArgs)
	case "modalbox_rm":
		return s.toolRm(ctx, rawArgs)
	default:
		return toolErrorResult(fmt.Sprintf("unknown tool %q", name))
	}
}

type boxSummary struct {
	Name               string              `json:"name"`
	SandboxID          string              `json:"sandbox_id,omitempty"`
	Profile            types.ProfileName   `json:"profile"`
	Runtime            types.Runtime       `json:"runtime,omitempty"`
	GPU                string              `json:"gpu"`
	Status             types.BoxStatus     `json:"status"`
	SSHHost            string              `json:"ssh_host"`
	ExtraPorts         []int               `json:"extra_ports,omitempty"`
	TunnelURLs         map[int]string      `json:"tunnel_urls,omitempty"`
	Services           []string            `json:"services,omitempty"`
	Volumes            []types.VolumeMount `json:"volumes,omitempty"`
	RepoURL            string              `json:"repo_url,omitempty"`
	EstimatedHourlyUSD float64             `json:"estimated_hourly_usd"`
	EstimateUpperBound bool                `json:"estimated_hourly_usd_is_upper_bound,omitempty"` // granted GPU of a preference list unknown
	LastActiveAt       time.Time           `json:"last_active_at"`
	// Warnings are what the CLI prints as "Warning: ...", such as lost work.
	Warnings []string `json:"warnings,omitempty"`
}

// boxWarnings returns what the user should know about the wake or pause that
// returned b, and about its sandbox.
func boxWarnings(b *types.Box) []string {
	var warnings []string
	if b.Warning != "" {
		warnings = append(warnings, b.Warning)
	}
	return append(warnings, types.SandboxWarnings(b)...)
}

func (s *Server) summarizeBox(b *types.Box) boxSummary {
	var tunnelURLs map[int]string
	for _, p := range b.AllPorts() {
		if u := b.TunnelURLForPort(p); u != "" {
			if tunnelURLs == nil {
				tunnelURLs = make(map[int]string)
			}
			tunnelURLs[p] = u
		}
	}

	return boxSummary{
		Name:               b.Name,
		SandboxID:          b.SandboxID,
		Profile:            b.Profile,
		Runtime:            b.Runtime,
		GPU:                b.GPU,
		Status:             b.Status,
		SSHHost:            b.SSHHost(),
		ExtraPorts:         b.ExtraPorts,
		TunnelURLs:         tunnelURLs,
		Services:           b.Services,
		Volumes:            b.Volumes,
		RepoURL:            b.RepoURL,
		EstimatedHourlyUSD: types.EstimateHourlyRate(b),
		EstimateUpperBound: b.Status == types.StatusRunning && types.EstimateIsUpperBound(b),
		LastActiveAt:       b.LastActiveAt,
		Warnings:           boxWarnings(b),
	}
}

func (s *Server) toolList(ctx context.Context, rawArgs json.RawMessage) toolCallResult {
	var args struct{}
	if err := unmarshalArgs(rawArgs, &args); err != nil {
		return toolErrorResult(fmt.Sprintf("invalid arguments: %v", err))
	}
	if s.store == nil {
		return toolErrorResult("store is not configured")
	}
	boxes, err := s.store.ListBoxes(ctx)
	if err != nil {
		return toolErrorResult(fmt.Sprintf("list boxes: %v", err))
	}
	snaps, err := s.store.ListSnapshots(ctx, "")
	if err != nil {
		return toolErrorResult(fmt.Sprintf("list snapshots: %v", err))
	}
	ofBox := map[string][]*types.Snapshot{}
	for _, snap := range snaps {
		ofBox[snap.BoxName] = append(ofBox[snap.BoxName], snap)
	}
	now := time.Now()
	summaries := make([]boxSummary, 0, len(boxes))
	for _, b := range boxes {
		summary := s.summarizeBox(b)
		summary.Warnings = append(summary.Warnings, types.SnapshotWarnings([]*types.Box{b}, ofBox[b.Name], now)...)
		summaries = append(summaries, summary)
	}
	return toolJSONResult(summaries)
}

type createArgs struct {
	Name     string   `json:"name"`
	Profile  string   `json:"profile,omitempty"`
	GPU      string   `json:"gpu,omitempty"`
	IdleSecs int      `json:"idle_secs,omitempty"`
	Services []string `json:"services,omitempty"`
	Secrets  []string `json:"secrets,omitempty"`
	Volumes  []string `json:"volumes,omitempty"`
	Ports    []int    `json:"ports,omitempty"`
	From     string   `json:"from,omitempty"`
	Repo     string   `json:"repo,omitempty"`
}

func (s *Server) toolCreate(ctx context.Context, rawArgs json.RawMessage) toolCallResult {
	if s.store == nil {
		return toolErrorResult("store is not configured")
	}
	if s.lifecycle == nil {
		return toolErrorResult("lifecycle client is not configured")
	}

	var args createArgs
	if err := unmarshalArgs(rawArgs, &args); err != nil {
		return toolErrorResult(fmt.Sprintf("invalid arguments: %v", err))
	}

	name := types.NormalizeBoxName(args.Name)
	if err := types.ValidateBoxName(name); err != nil {
		return toolErrorResult(err.Error())
	}

	profile := types.ProfileName(strings.ToLower(strings.TrimSpace(args.Profile)))
	if profile == "" {
		if strings.TrimSpace(args.GPU) != "" {
			profile = types.ProfileGPU
		} else {
			profile = types.ProfileDev
		}
	}
	switch profile {
	case types.ProfileDev, types.ProfileLite, types.ProfileGPU:
	default:
		return toolErrorResult(fmt.Sprintf("%v: %q (must be dev, lite, or gpu)", types.ErrInvalidProfile, profile))
	}

	if profile == types.ProfileGPU && strings.TrimSpace(args.GPU) == "" {
		return toolErrorResult("gpu profile requires a non-empty gpu parameter (e.g. T4, L4, A100)")
	}

	var volumes []types.VolumeMount
	if len(args.Volumes) > 0 {
		seenMounts := make(map[string]struct{}, len(args.Volumes))
		volumes = make([]types.VolumeMount, 0, len(args.Volumes))
		for _, spec := range args.Volumes {
			vm, err := types.ParseVolumeMount(spec)
			if err != nil {
				return toolErrorResult(err.Error())
			}
			if _, dup := seenMounts[vm.MountPath]; dup {
				return toolErrorResult(fmt.Sprintf("%v: duplicate volume mount path %q", types.ErrInvalidConfig, vm.MountPath))
			}
			seenMounts[vm.MountPath] = struct{}{}
			volumes = append(volumes, vm)
		}
	}

	var extraPorts []int
	if len(args.Ports) > 0 {
		seenPorts := make(map[int]struct{}, len(args.Ports))
		extraPorts = make([]int, 0, len(args.Ports))
		for _, p := range args.Ports {
			if p < 1 || p > 65535 {
				return toolErrorResult(fmt.Sprintf("%v: port %d must be between 1 and 65535", types.ErrInvalidConfig, p))
			}
			if _, dup := seenPorts[p]; dup {
				continue
			}
			seenPorts[p] = struct{}{}
			extraPorts = append(extraPorts, p)
		}
	}

	if existing, err := s.store.GetBox(ctx, name); err == nil && existing != nil {
		return toolErrorResult(fmt.Sprintf("%v: %q", types.ErrBoxExists, name))
	} else if err != nil && !errors.Is(err, types.ErrBoxNotFound) {
		return toolErrorResult(fmt.Sprintf("check existing box: %v", err))
	}

	opts := types.CreateOpts{
		Name:       name,
		Profile:    profile,
		GPU:        strings.TrimSpace(args.GPU),
		IdleSecs:   args.IdleSecs,
		ExtraPorts: extraPorts,
		Services:   args.Services,
		Secrets:    args.Secrets,
		Volumes:    volumes,
		RepoURL:    strings.TrimSpace(args.Repo),
		AppName:    s.cfg.AppName,
		Image:      s.cfg.DefaultImage,
	}
	if opts.SSHPubKey == "" && s.pubKeyProvider != nil {
		pubKey, err := s.pubKeyProvider(s.cfg)
		if err != nil {
			return toolErrorResult(fmt.Sprintf("resolve ssh public key: %v", err))
		}
		opts.SSHPubKey = strings.TrimSpace(pubKey)
	}

	var sourceWarning string
	if from := strings.TrimSpace(args.From); from != "" {
		var err error
		if opts.Image, sourceWarning, err = s.resolveFromImage(ctx, from); err != nil {
			return toolErrorResult(err.Error())
		}
	}

	box, err := s.lifecycle.Create(ctx, opts)
	if err != nil {
		return toolErrorResult(fmt.Sprintf("create box %q: %v", name, err))
	}
	if box == nil {
		return toolErrorResult(fmt.Sprintf("create box %q returned nil box", name))
	}
	// The client may be gone before it reads the answer, so a sandbox that is
	// left running is also named in the log.
	log := io.Discard
	if s.runs != nil {
		log = s.runs.cfg.Log
	}
	if err := boxops.PersistCreated(ctx, s.store, s.lifecycle, box, fmt.Sprintf("created via mcp (profile=%s)", box.Profile), log); err != nil {
		return toolErrorResult(fmt.Sprintf("create box %q: %v", name, err))
	}

	summary := s.summarizeBox(box)
	if sourceWarning != "" {
		summary.Warnings = append(summary.Warnings, sourceWarning)
	}
	return toolJSONResult(summary)
}

// resolveFromImage resolves from by the same rules as `modalbox up --from`: the
// image on record is used unless it may be older than the box's last state, in
// which case the box is snapshotted. warning says when Modal has no snapshot of
// that state. The lifecycle client's Create protects the image from
// `modalbox snapshot prune`.
func (s *Server) resolveFromImage(ctx context.Context, from string) (imageID, warning string, err error) {
	imageID, src, err := boxops.ResolveSource(ctx, from, s.store)
	if err != nil || src == nil {
		return imageID, "", err
	}
	if imageID, err = boxops.SnapshotSource(ctx, s.lifecycle, src); err != nil {
		return "", "", err
	}
	return imageID, boxops.SourceWarning(ctx, s.store, src.Name, imageID), nil
}

type nameArgs struct {
	Name string `json:"name"`
}

func (s *Server) toolWake(ctx context.Context, rawArgs json.RawMessage) toolCallResult {
	if s.store == nil {
		return toolErrorResult("store is not configured")
	}
	if s.lifecycle == nil {
		return toolErrorResult("lifecycle client is not configured")
	}

	var args nameArgs
	if err := unmarshalArgs(rawArgs, &args); err != nil {
		return toolErrorResult(fmt.Sprintf("invalid arguments: %v", err))
	}
	name := types.NormalizeBoxName(args.Name)
	if name == "" {
		return toolErrorResult("name is required")
	}

	box, err := s.store.GetBox(ctx, name)
	if err != nil {
		return toolErrorResult(fmt.Sprintf("get box %q: %v", name, err))
	}

	before := *box
	updated, err := s.lifecycle.EnsureRunning(ctx, box)
	if err != nil {
		_ = s.store.LogEvent(ctx, box.Name, types.EventError, fmt.Sprintf("mcp wake failed: %v", err))
		return toolErrorResult(fmt.Sprintf("wake box %q: %v", name, err))
	}
	if updated == nil {
		updated = box
	}
	if updated.Status == "" {
		updated.Status = types.StatusRunning
	}
	updated.LastActiveAt = time.Now().UTC()
	if err := boxops.SaveWoken(ctx, s.store, s.lifecycle, before, updated); err != nil {
		return withWarnings(toolErrorResult(fmt.Sprintf("update box %q: %v", updated.Name, err)), boxWarnings(updated))
	}
	_ = s.store.LogEvent(ctx, updated.Name, types.EventWoken, "woken via mcp")

	return toolJSONResult(s.summarizeBox(updated))
}

func (s *Server) toolPause(ctx context.Context, rawArgs json.RawMessage) toolCallResult {
	if s.store == nil {
		return toolErrorResult("store is not configured")
	}
	if s.lifecycle == nil {
		return toolErrorResult("lifecycle client is not configured")
	}

	var args nameArgs
	if err := unmarshalArgs(rawArgs, &args); err != nil {
		return toolErrorResult(fmt.Sprintf("invalid arguments: %v", err))
	}
	name := types.NormalizeBoxName(args.Name)
	if name == "" {
		return toolErrorResult("name is required")
	}

	box, err := s.store.GetBox(ctx, name)
	if err != nil {
		return toolErrorResult(fmt.Sprintf("get box %q: %v", name, err))
	}

	updated, err := s.lifecycle.Pause(ctx, box)
	if err != nil {
		_ = s.store.LogEvent(ctx, box.Name, types.EventError, fmt.Sprintf("mcp pause failed: %v", err))
		return toolErrorResult(fmt.Sprintf("pause box %q: %v", name, err))
	}
	paused := updated
	if updated, err = boxops.SavePaused(ctx, s.store, s.lifecycle, box, updated); err != nil {
		return withWarnings(toolErrorResult(fmt.Sprintf("update box %q: %v", name, err)), boxWarnings(paused))
	}
	_ = s.store.LogEvent(ctx, updated.Name, types.EventPaused, "paused via mcp")

	return toolJSONResult(s.summarizeBox(updated))
}

type execArgs struct {
	Name        string          `json:"name"`
	Command     json.RawMessage `json:"command"`
	Workdir     string          `json:"workdir,omitempty"`
	TimeoutSecs int             `json:"timeout_secs,omitempty"`
}

type execOutput struct {
	Box      string `json:"box"`
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	// Warnings are those of the wake, if the box had to be woken.
	Warnings []string `json:"warnings,omitempty"`
}

func parseCommandArg(raw json.RawMessage) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, errors.New("command is required")
	}
	switch trimmed[0] {
	case '[':
		var argv []string
		if err := json.Unmarshal(trimmed, &argv); err != nil {
			return nil, fmt.Errorf("invalid command array: %w", err)
		}
		if len(argv) == 0 {
			return nil, errors.New("command array must not be empty")
		}
		return argv, nil
	case '"':
		var cmdStr string
		if err := json.Unmarshal(trimmed, &cmdStr); err != nil {
			return nil, fmt.Errorf("invalid command string: %w", err)
		}
		if strings.TrimSpace(cmdStr) == "" {
			return nil, errors.New("command string must not be empty")
		}
		return []string{"sh", "-c", cmdStr}, nil
	default:
		return nil, errors.New("command must be a string or an array of strings")
	}
}

func (s *Server) toolExec(ctx context.Context, rawArgs json.RawMessage) toolCallResult {
	if s.store == nil {
		return toolErrorResult("store is not configured")
	}
	if s.lifecycle == nil {
		return toolErrorResult("lifecycle client is not configured")
	}

	var args execArgs
	if err := unmarshalArgs(rawArgs, &args); err != nil {
		return toolErrorResult(fmt.Sprintf("invalid arguments: %v", err))
	}
	name := types.NormalizeBoxName(args.Name)
	if name == "" {
		return toolErrorResult("name is required")
	}

	innerCmd, err := parseCommandArg(args.Command)
	if err != nil {
		return toolErrorResult(err.Error())
	}
	// Run the command the way an SSH login would: as dev, with the box env
	// and login PATH, in the workspace (or the requested workdir). The wrapper
	// does the cd, so ExecOpts.Workdir stays empty: a missing directory then
	// fails with exit 127 and a clear message instead of an opaque Modal error.
	workdir := args.Workdir
	if strings.TrimSpace(workdir) == "" {
		workdir = core.WorkspaceDir
	}
	// Boxes are Linux, so check for a leading "/" rather than filepath.IsAbs
	// (which follows the client's OS). A relative path would depend on the
	// exec's starting directory, and "-" would make the wrapper's cd go to
	// $OLDPWD.
	if !strings.HasPrefix(workdir, "/") {
		return toolErrorResult("workdir must be an absolute path")
	}
	cmd := core.DevArgv(workdir, innerCmd)

	box, err := s.store.GetBox(ctx, name)
	if err != nil {
		return toolErrorResult(fmt.Sprintf("get box %q: %v", name, err))
	}

	var warnings []string
	wakeForExec := func(detail string) (*types.Box, *toolCallResult) {
		before := *box
		updated, wakeErr := s.lifecycle.EnsureRunning(ctx, box)
		if wakeErr != nil {
			_ = s.store.LogEvent(ctx, box.Name, types.EventError, fmt.Sprintf("mcp exec auto-wake failed: %v", wakeErr))
			res := toolErrorResult(fmt.Sprintf("auto-wake box %q: %v", name, wakeErr))
			return nil, &res
		}
		if updated == nil {
			updated = box
		}
		if updated.Status == "" {
			updated.Status = types.StatusRunning
		}
		updated.LastActiveAt = time.Now().UTC()
		warnings = boxWarnings(updated)
		if err := boxops.SaveWoken(ctx, s.store, s.lifecycle, before, updated); err != nil {
			res := withWarnings(toolErrorResult(fmt.Sprintf("update woken box %q: %v", updated.Name, err)), warnings)
			return nil, &res
		}
		_ = s.store.LogEvent(ctx, updated.Name, types.EventWoken, detail)
		return updated, nil
	}

	// Auto-wake paused/stopped boxes before executing.
	woke := false
	if box.Status != types.StatusRunning {
		updated, errRes := wakeForExec("auto-woken for mcp exec")
		if errRes != nil {
			return *errRes
		}
		box = updated
		woke = true
	}

	execOpts := &types.ExecOpts{}
	if args.TimeoutSecs > 0 {
		execOpts.Timeout = time.Duration(args.TimeoutSecs) * time.Second
	}

	newExecCtx := func() (context.Context, context.CancelFunc) {
		if execOpts.Timeout > 0 {
			return context.WithTimeout(ctx, execOpts.Timeout)
		}
		return ctx, func() {}
	}

	execCtx, cancel := newExecCtx()
	pipes, err := s.lifecycle.ExecStream(execCtx, box, cmd, execOpts)
	if err != nil && !woke && isRecoverableExecStateError(err) {
		cancel()
		updated, errRes := wakeForExec("auto-woken for mcp exec after stale status")
		if errRes != nil {
			return *errRes
		}
		box = updated
		execCtx, cancel = newExecCtx()
		pipes, err = s.lifecycle.ExecStream(execCtx, box, cmd, execOpts)
	}
	defer cancel()
	if err != nil {
		return withWarnings(toolErrorResult(fmt.Sprintf("exec in box %q: %v", name, err)), warnings)
	}
	if pipes == nil {
		return withWarnings(toolErrorResult(fmt.Sprintf("exec in box %q returned nil pipes", name)), warnings)
	}
	// The EOF, the output and the exit code take a round trip each, so ask for all
	// of them at once.
	if pipes.Stdin != nil {
		eofCtx, stopEOF := context.WithCancel(execCtx)
		defer stopEOF()
		go fanout.CloseStdin(eofCtx, pipes.Stdin)
	}

	var stdoutBuf, stderrBuf bytes.Buffer
	var stdoutErr, stderrErr error
	var wg sync.WaitGroup
	wg.Go(func() { stdoutErr = readExecOutput(&stdoutBuf, pipes.Stdout) })
	wg.Go(func() { stderrErr = readExecOutput(&stderrBuf, pipes.Stderr) })
	var exitCode int
	var waitErr error
	wg.Go(func() { exitCode, waitErr = pipes.WaitContext(execCtx) })
	wg.Wait()

	if waitErr != nil {
		var exitErr *types.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.Code
		} else {
			return withWarnings(toolErrorResult(fmt.Sprintf("wait exec in box %q: %v", name, waitErr)), warnings)
		}
	}

	_ = s.store.UpdateBoxStatus(ctx, box, box.Status, time.Now().UTC())

	out := execOutput{
		Box:      box.Name,
		ExitCode: exitCode,
		Stdout:   stdoutBuf.String(),
		Stderr:   stderrBuf.String(),
	}
	var lost []string
	if stdoutErr != nil {
		lost = append(lost, fmt.Sprintf("read stdout: %v", stdoutErr))
	}
	if stderrErr != nil {
		lost = append(lost, fmt.Sprintf("read stderr: %v", stderrErr))
	}
	if len(lost) > 0 {
		// The SDK stops reading output after a few failed tries but waits for the
		// exit code without limit, so after an outage the code can be 0 here.
		res := withWarnings(toolErrorResult(fmt.Sprintf("exec in box %q: part of the output was lost: %s. The command itself has ended, with exit code %d, so running it again repeats its effects. What did arrive follows.",
			name, strings.Join(lost, "; "), exitCode)), warnings)
		res.Content = append(res.Content, toolJSONResult(out).Content...)
		return res
	}
	out.Warnings = warnings
	return toolJSONResult(out)
}

// readExecOutput reads r to its end, keeps the first maxExecOutputBytes in buf,
// and closes r. It returns an error if r broke off, also after the part that is
// kept. A nil r is an empty one.
func readExecOutput(buf *bytes.Buffer, r io.ReadCloser) error {
	if r == nil {
		return nil
	}
	defer r.Close() // only now: closing a stream of the SDK earlier makes it look finished
	if _, err := io.Copy(buf, io.LimitReader(r, maxExecOutputBytes)); err != nil {
		return err
	}
	_, err := io.Copy(io.Discard, r)
	return err
}

type statusArgs struct {
	Name       string `json:"name"`
	EventLimit int    `json:"event_limit,omitempty"`
}

type statusOutput struct {
	Box     boxSummary     `json:"box"`
	Events  []*types.Event `json:"events"`
	SSHHost string         `json:"ssh_host"`
}

func (s *Server) toolStatus(ctx context.Context, rawArgs json.RawMessage) toolCallResult {
	if s.store == nil {
		return toolErrorResult("store is not configured")
	}
	if s.lifecycle == nil {
		return toolErrorResult("lifecycle client is not configured")
	}

	var args statusArgs
	if err := unmarshalArgs(rawArgs, &args); err != nil {
		return toolErrorResult(fmt.Sprintf("invalid arguments: %v", err))
	}
	name := types.NormalizeBoxName(args.Name)
	if name == "" {
		return toolErrorResult("name is required")
	}

	box, err := s.store.GetBox(ctx, name)
	if err != nil {
		return toolErrorResult(fmt.Sprintf("get box %q: %v", name, err))
	}

	liveStatus, err := s.lifecycle.RefreshStatus(ctx, box)
	if err != nil {
		return toolErrorResult(fmt.Sprintf("refresh status for box %q: %v (the local record, which can be out of date, says %s)", name, err, box.Status))
	}
	if liveStatus != "" && liveStatus != box.Status {
		// After a conflict, the record is newer than liveStatus, and is read below.
		if err := s.store.UpdateBoxStatus(ctx, box, liveStatus, box.LastActiveAt); err != nil && !errors.Is(err, types.ErrBoxConflict) {
			return toolErrorResult(fmt.Sprintf("persist status for box %q: %v", name, err))
		}
		box.Status = liveStatus
	}
	// A refresh can also record a new snapshot for the box.
	if latest, err := s.store.GetBox(ctx, name); err == nil {
		box = latest
	}

	limit := args.EventLimit
	if limit <= 0 {
		limit = defaultEventLimit
	}
	events, err := s.store.ListEvents(ctx, box.Name, limit)
	if err != nil {
		return toolErrorResult(fmt.Sprintf("list events for box %q: %v", name, err))
	}
	if events == nil {
		events = []*types.Event{}
	}

	snaps, err := s.store.ListSnapshots(ctx, box.Name)
	if err != nil {
		return toolErrorResult(fmt.Sprintf("list snapshots of box %q: %v", name, err))
	}

	summary := s.summarizeBox(box)
	summary.Warnings = append(summary.Warnings, types.SnapshotWarnings([]*types.Box{box}, snaps, time.Now())...)
	return toolJSONResult(statusOutput{
		Box:     summary,
		Events:  events,
		SSHHost: summary.SSHHost,
	})
}

type snapshotArgs struct {
	Name  string `json:"name"`
	Label string `json:"label,omitempty"`
	Note  string `json:"note,omitempty"`
}

type snapshotOutput struct {
	ID           string `json:"id"`
	ImageID      string `json:"image_id"`
	BoxName      string `json:"box_name"`
	Note         string `json:"note"`
	CloneCommand string `json:"clone_command"`
	// Warnings say when the snapshot is not of the box's last state.
	Warnings []string `json:"warnings,omitempty"`
}

func (s *Server) toolSnapshot(ctx context.Context, rawArgs json.RawMessage) toolCallResult {
	if s.store == nil {
		return toolErrorResult("store is not configured")
	}
	if s.lifecycle == nil {
		return toolErrorResult("lifecycle client is not configured")
	}

	var args snapshotArgs
	if err := unmarshalArgs(rawArgs, &args); err != nil {
		return toolErrorResult(fmt.Sprintf("invalid arguments: %v", err))
	}

	name := types.NormalizeBoxName(args.Name)
	if name == "" {
		return toolErrorResult("name is required")
	}
	label := strings.TrimSpace(args.Label)
	note := strings.TrimSpace(args.Note)

	box, err := s.store.GetBox(ctx, name)
	if err != nil {
		return toolErrorResult(fmt.Sprintf("get box %q: %v", name, err))
	}

	if label != "" {
		if existing, getErr := s.store.GetSnapshot(ctx, label); getErr == nil && existing != nil && existing.ID == label {
			return toolErrorResult(fmt.Sprintf("%v: %q", types.ErrSnapshotExists, label))
		} else if getErr != nil && !errors.Is(getErr, types.ErrSnapshotNotFound) {
			return toolErrorResult(fmt.Sprintf("check existing snapshot %q: %v", label, getErr))
		}
	}

	imageID, err := s.lifecycle.Snapshot(ctx, box)
	if err != nil {
		_ = s.store.LogEvent(ctx, box.Name, types.EventError, fmt.Sprintf("mcp snapshot failed: %v", err))
		return toolErrorResult(fmt.Sprintf("snapshot box %q: %v", name, err))
	}
	imageID = strings.TrimSpace(imageID)
	if imageID == "" {
		return toolErrorResult(fmt.Sprintf("snapshot box %q returned empty image ID", name))
	}

	snapID := label
	if snapID == "" {
		snapID = imageID
	}

	snap := &types.Snapshot{
		ID:        snapID,
		ImageID:   imageID,
		BoxName:   box.Name,
		Note:      note,
		CreatedAt: time.Now().UTC(),
	}
	if err := s.store.CreateSnapshot(ctx, snap); err != nil {
		return toolErrorResult(fmt.Sprintf("persist snapshot %q: %v", snapID, err))
	}

	detail := fmt.Sprintf("snapshot=%s image=%s", snap.ID, snap.ImageID)
	if snap.Note != "" {
		detail += " note=" + snap.Note
	}
	_ = s.store.LogEvent(ctx, box.Name, types.EventSnapshot, detail)

	var warnings []string
	if w := boxops.SourceWarning(ctx, s.store, box.Name, imageID); w != "" {
		warnings = append(warnings, w)
	}
	return toolJSONResult(snapshotOutput{
		ID:           snap.ID,
		ImageID:      snap.ImageID,
		BoxName:      snap.BoxName,
		Note:         snap.Note,
		CloneCommand: fmt.Sprintf("modalbox up <new-name> --from %s", snap.ID),
		Warnings:     warnings,
	})
}

type rmArgs struct {
	Name    string `json:"name"`
	Confirm bool   `json:"confirm"`
	Force   bool   `json:"force,omitempty"`
}

type rmOutput struct {
	Removed   string `json:"removed"`
	SandboxID string `json:"sandbox_id"`
	// Warnings name the sandbox if it may still be running.
	Warnings []string `json:"warnings,omitempty"`
}

func (s *Server) toolRm(ctx context.Context, rawArgs json.RawMessage) toolCallResult {
	if s.store == nil {
		return toolErrorResult("store is not configured")
	}
	if s.lifecycle == nil {
		return toolErrorResult("lifecycle client is not configured")
	}

	var args rmArgs
	if err := unmarshalArgs(rawArgs, &args); err != nil {
		return toolErrorResult(fmt.Sprintf("invalid arguments: %v", err))
	}

	name := types.NormalizeBoxName(args.Name)
	if name == "" {
		return toolErrorResult("name is required")
	}
	if !args.Confirm {
		return toolErrorResult(fmt.Sprintf("removing box %q is destructive and requires explicit confirm: true", name))
	}

	box, err := s.store.GetBox(ctx, name)
	if err != nil {
		return toolErrorResult(fmt.Sprintf("get box %q: %v", name, err))
	}

	var termErr error
	lifecycle := terminateObserver{LifecycleClient: s.lifecycle, seen: func(latest *types.Box, err error) {
		box = latest // possibly woken since it was read
		if !boxops.IsGone(err) {
			termErr = err
		}
	}}
	var left error
	if args.Force {
		left, err = boxops.ForceRemove(ctx, box, s.store, lifecycle)
	} else {
		err = boxops.Remove(ctx, box, s.store, lifecycle)
	}
	switch {
	case termErr != nil && !args.Force:
		_ = s.store.LogEvent(ctx, box.Name, types.EventError, fmt.Sprintf("mcp rm terminate failed: %v", termErr))
		return toolErrorResult(fmt.Sprintf("box %q was not removed: its sandbox %s could not be terminated (%v) and may still be running and billing. The box stays on record, so call modalbox_rm again to retry. "+
			"force: true would only drop the record; it does not stop the sandbox", name, box.SandboxID, termErr))
	case err != nil && termErr != nil:
		return toolErrorResult(fmt.Sprintf("delete the record of box %q: %v. Its sandbox %s could not be terminated (%v) and may still be running and billing", name, err, box.SandboxID, termErr))
	case err != nil:
		return toolErrorResult(fmt.Sprintf("delete the record of box %q: %v (its sandbox %s was terminated)", name, err, box.SandboxID))
	}

	out := rmOutput{Removed: box.Name, SandboxID: box.SandboxID}
	if left != nil {
		out.Warnings = []string{left.Error()}
	}
	return toolJSONResult(out)
}

func isRecoverableExecStateError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, types.ErrSandboxPaused) || errors.Is(err, types.ErrSandboxStopped) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"paused",
		"stopped",
		"not running",
		"not found",
		"session closed",
		"terminated",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// unmarshalArgs decodes the arguments of a tool call. It rejects unknown names:
// a misspelled dry_run must not start a run, nor a misspelled gpu a box without
// one. Only the arguments are this strict; a client may add its own fields, such
// as _meta, to the request around them.
func unmarshalArgs(raw json.RawMessage, dst any) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("unexpected data after the arguments")
	}
	return nil
}
