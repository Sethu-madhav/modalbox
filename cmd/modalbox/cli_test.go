package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"modalbox/internal/core"
	"modalbox/internal/proxy"
	"modalbox/internal/ssh"
	"modalbox/internal/store"
	"modalbox/internal/types"
)

func TestRootCommandStructureAndFlags(t *testing.T) {
	root := newRootCmd()

	expectedSubcommands := map[string][]string{
		"init":      {"hub", "hub-token", "ssh-config"},
		"up":        {"profile", "gpu", "idle", "t3", "secret", "image", "runtime"},
		"ls":        {"json"},
		"status":    {"json"},
		"ssh":       nil,
		"ssh-proxy": {"verbose", "ws"},
		"wake":      nil,
		"pause":     nil,
		"rm":        {"force"},
		"serve":     {"addr", "tailscale", "install-launchd", "hub-token"},
		"pair":      nil,
		"mcp":       nil,
		"doctor":    nil,
	}

	found := make(map[string]bool)
	for _, sub := range root.Commands() {
		found[sub.Name()] = true
		wantFlags, ok := expectedSubcommands[sub.Name()]
		if !ok {
			continue
		}
		for _, flagName := range wantFlags {
			if sub.Flags().Lookup(flagName) == nil {
				t.Errorf("command %q missing expected flag --%s", sub.Name(), flagName)
			}
		}
	}

	for name := range expectedSubcommands {
		if !found[name] {
			t.Errorf("root command missing expected subcommand %q", name)
		}
	}

	// Protocol-pure stdio commands must silence Cobra usage and error output.
	for _, stdioCmd := range []string{"ssh-proxy", "mcp"} {
		sub, _, err := root.Find([]string{stdioCmd})
		if err != nil {
			t.Fatalf("find %q: %v", stdioCmd, err)
		}
		if !sub.SilenceUsage || !sub.SilenceErrors {
			t.Errorf("command %q must set SilenceUsage=true and SilenceErrors=true", stdioCmd)
		}
	}
}

func TestParseIdleDuration(t *testing.T) {
	tests := []struct {
		raw     string
		want    int
		wantErr bool
	}{
		{raw: "", want: 0},
		{raw: "   ", want: 0},
		{raw: "10m", want: 600},
		{raw: "30m", want: 1800},
		{raw: "1h", want: 3600},
		{raw: "5m30s", want: 330},
		{raw: "0s", wantErr: true},
		{raw: "-10m", wantErr: true},
		{raw: "500ms", wantErr: true},
		{raw: "not-a-duration", wantErr: true},
	}

	for _, tc := range tests {
		got, err := parseIdleDuration(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Errorf("parseIdleDuration(%q) expected error, got %d", tc.raw, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseIdleDuration(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if got != tc.want {
			t.Errorf("parseIdleDuration(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

func TestFormatRelativeTimeAndDuration(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	if got := formatRelativeTime(time.Time{}, now); got != "-" {
		t.Errorf("zero time = %q, want -", got)
	}
	if got := formatRelativeTime(now.Add(-20*time.Second), now); got != "just now" {
		t.Errorf("20s ago = %q, want just now", got)
	}
	if got := formatRelativeTime(now.Add(-5*time.Minute), now); got != "5m ago" {
		t.Errorf("5m ago = %q, want 5m ago", got)
	}
	if got := formatRelativeTime(now.Add(-3*time.Hour), now); got != "3h ago" {
		t.Errorf("3h ago = %q, want 3h ago", got)
	}
	if got := formatRelativeTime(now.Add(-48*time.Hour), now); got != "2d ago" {
		t.Errorf("48h ago = %q, want 2d ago", got)
	}
	if got := formatRelativeTime(now.Add(-60*24*time.Hour), now); got != "2026-04-16" {
		t.Errorf("60d ago = %q, want 2026-04-16", got)
	}

	if got := formatDurationShort(1800); got != "30m" {
		t.Errorf("formatDurationShort(1800) = %q, want 30m", got)
	}
	if got := formatDurationShort(3600); got != "1h" {
		t.Errorf("formatDurationShort(3600) = %q, want 1h", got)
	}
	if got := formatDurationShort(90); got != "1m30s" {
		t.Errorf("formatDurationShort(90) = %q, want 1m30s", got)
	}
}

func TestFormatPairOutputLocalAndTailscale(t *testing.T) {
	box := &types.Box{
		Name:      "api",
		SandboxID: "sx-12345",
		Profile:   types.ProfileDev,
		Runtime:   types.RuntimeVM,
		TunnelURL: "https://tunnel.modal.host",
		AuthToken: "secret-token-abc",
		Services:  []string{"t3"},
		Status:    types.StatusRunning,
	}

	localCfg := &types.Config{
		ProxyAddr: "127.0.0.1:4321",
	}
	localOut := formatPairOutput(box, localCfg)
	for _, want := range []string{
		"Claude Desktop (Code tab — SSH + SFTP)",
		"Host:      modalbox-api",
		"User:      dev",
		"/home/dev/workspace",
		"Codex Desktop",
		"ssh modalbox-api -- codex app-server",
		"T3 Code (HTTPS / WSS)",
		"http://api.localhost:4321",
		"ws://api.localhost:4321",
		"secret-token-abc",
		"https://tunnel.modal.host",
		"cursor --remote ssh-remote+modalbox-api /home/dev/workspace",
		"code --remote ssh-remote+modalbox-api /home/dev/workspace",
		"modalbox ssh api -- claude",
		"modalbox ssh api -- codex",
	} {
		if !strings.Contains(localOut, want) {
			t.Errorf("local pair output missing %q\nOutput:\n%s", want, localOut)
		}
	}
	if strings.Contains(localOut, "t3 service was not enabled") {
		t.Errorf("pair output should not warn about t3 when t3 service is enabled")
	}

	tsCfg := &types.Config{
		ProxyAddr:       "127.0.0.1:4321",
		TailscaleDomain: "mac-mini.tail1234.ts.net",
	}
	boxNoT3 := *box
	boxNoT3.Services = nil
	tsOut := formatPairOutput(&boxNoT3, tsCfg)
	for _, want := range []string{
		"https://api.mac-mini.tail1234.ts.net",
		"wss://api.mac-mini.tail1234.ts.net",
		"modalbox up api --t3",
	} {
		if !strings.Contains(tsOut, want) {
			t.Errorf("tailscale pair output missing %q\nOutput:\n%s", want, tsOut)
		}
	}
}

func TestRenderBoxListTableAndJSON(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	cfg := &types.Config{ProxyAddr: "127.0.0.1:4321"}

	// Empty JSON encodes [] instead of null.
	var emptyJSON bytes.Buffer
	if err := renderBoxList(&emptyJSON, nil, cfg, true, now); err != nil {
		t.Fatalf("renderBoxList empty json: %v", err)
	}
	if strings.TrimSpace(emptyJSON.String()) != "[]" {
		t.Errorf("empty JSON = %q, want []", strings.TrimSpace(emptyJSON.String()))
	}

	boxes := []*types.Box{
		{
			Name:         "api",
			SandboxID:    "sx-1",
			Profile:      types.ProfileDev,
			Runtime:      types.RuntimeVM,
			Status:       types.StatusRunning,
			LastActiveAt: now.Add(-10 * time.Minute),
		},
		{
			Name:         "train",
			SandboxID:    "sb-2",
			Profile:      types.ProfileGPU,
			Runtime:      types.RuntimeGVisor,
			GPU:          "A10G",
			Status:       types.StatusPaused,
			LastActiveAt: now.Add(-2 * time.Hour),
		},
	}

	var tableBuf bytes.Buffer
	if err := renderBoxList(&tableBuf, boxes, cfg, false, now); err != nil {
		t.Fatalf("renderBoxList table: %v", err)
	}
	tableOut := tableBuf.String()
	for _, want := range []string{
		"NAME", "PROFILE", "GPU", "STATUS", "SSH HOST", "PROXY URL", "LAST ACTIVE",
		"modalbox-api", "http://api.localhost:4321", "10m ago",
		"train", "A10G", "paused", "modalbox-train", "2h ago",
	} {
		if !strings.Contains(tableOut, want) {
			t.Errorf("table output missing %q\nOutput:\n%s", want, tableOut)
		}
	}

	var jsonBuf bytes.Buffer
	if err := renderBoxList(&jsonBuf, boxes, cfg, true, now); err != nil {
		t.Fatalf("renderBoxList json: %v", err)
	}
	var decoded []*types.Box
	if err := json.Unmarshal(jsonBuf.Bytes(), &decoded); err != nil {
		t.Fatalf("unmarshal json output: %v", err)
	}
	if len(decoded) != 2 || decoded[0].Name != "api" || decoded[1].GPU != "A10G" {
		t.Errorf("unexpected decoded JSON: %+v", decoded)
	}
}

func TestRenderBoxStatusAndDoctorTable(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	cfg := &types.Config{ProxyAddr: "127.0.0.1:4321"}
	box := &types.Box{
		Name:         "web",
		SandboxID:    "sx-web",
		Profile:      types.ProfileLite,
		Runtime:      types.RuntimeGVisor,
		IdleSecs:     1800,
		Status:       types.StatusRunning,
		CreatedAt:    now.Add(-24 * time.Hour),
		LastActiveAt: now.Add(-5 * time.Minute),
	}
	events := []*types.Event{
		{
			ID:        1,
			BoxName:   "web",
			Event:     types.EventCreated,
			Detail:    "profile=lite",
			CreatedAt: now.Add(-24 * time.Hour),
		},
	}

	var statusBuf bytes.Buffer
	if err := renderBoxStatus(&statusBuf, box, events, cfg, false, now); err != nil {
		t.Fatalf("renderBoxStatus text: %v", err)
	}
	for _, want := range []string{"Box:", "web", "sx-web", "modalbox-web", "Recent Events:", "created", "profile=lite"} {
		if !strings.Contains(statusBuf.String(), want) {
			t.Errorf("status output missing %q\nOutput:\n%s", want, statusBuf.String())
		}
	}

	var doctorBuf bytes.Buffer
	err := renderDoctorTable(&doctorBuf, []doctorCheck{
		{Name: "SSH / SFTP binaries", Status: severityPass, Detail: "ok"},
		{Name: "Tailscale (optional)", Status: severityWarn, Detail: "not installed"},
		{Name: "Modal credentials", Status: severityFail, Detail: "missing"},
	})
	if err != nil {
		t.Fatalf("renderDoctorTable: %v", err)
	}
	for _, want := range []string{"STATUS", "CHECK", "DETAIL", "PASS", "WARN", "FAIL"} {
		if !strings.Contains(doctorBuf.String(), want) {
			t.Errorf("doctor output missing %q\nOutput:\n%s", want, doctorBuf.String())
		}
	}
}

func TestInitAndLsCommandInIsolatedStateDir(t *testing.T) {
	tmpDir := t.TempDir()
	stateDir := filepath.Join(tmpDir, "modalbox-state")
	sshCfgPath := filepath.Join(tmpDir, "ssh_config")

	t.Setenv("MODALBOX_DIR", stateDir)
	t.Setenv("MODALBOX_HUB", "")
	t.Setenv("MODALBOX_HUB_TOKEN", "")

	// Run `modalbox init --ssh-config <tmp>`
	initCmd := newRootCmd()
	var initOut bytes.Buffer
	initCmd.SetOut(&initOut)
	initCmd.SetErr(&initOut)
	initCmd.SetArgs([]string{"init", "--ssh-config", sshCfgPath})
	if err := initCmd.Execute(); err != nil {
		t.Fatalf("modalbox init failed: %v\nOutput:\n%s", err, initOut.String())
	}

	if _, err := os.Stat(filepath.Join(stateDir, "state.db")); err != nil {
		t.Errorf("expected state.db to be created: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "config.toml")); err != nil {
		t.Errorf("expected config.toml to be created: %v", err)
	}
	sshCfgBytes, err := os.ReadFile(sshCfgPath)
	if err != nil {
		t.Fatalf("read generated ssh config: %v", err)
	}
	if !strings.Contains(string(sshCfgBytes), "# BEGIN modalbox") || !strings.Contains(string(sshCfgBytes), "ssh-proxy %h") {
		t.Errorf("generated ssh config missing modalbox block:\n%s", string(sshCfgBytes))
	}
	wantControlPath := filepath.Join(stateDir, "cm-%C")
	if !strings.Contains(string(sshCfgBytes), wantControlPath) {
		t.Errorf("generated ssh config missing custom MODALBOX_DIR ControlPath %q:\n%s", wantControlPath, string(sshCfgBytes))
	}

	// Run `modalbox ls --json` against the freshly initialized empty DB
	lsCmd := newRootCmd()
	var lsOut bytes.Buffer
	lsCmd.SetOut(&lsOut)
	lsCmd.SetErr(&lsOut)
	lsCmd.SetArgs([]string{"ls", "--json"})
	if err := lsCmd.Execute(); err != nil {
		t.Fatalf("modalbox ls --json failed: %v", err)
	}
	if strings.TrimSpace(lsOut.String()) != "[]" {
		t.Errorf("modalbox ls --json = %q, want []", strings.TrimSpace(lsOut.String()))
	}
}

func TestDoctorReadOnlyAndHubConnectivity(t *testing.T) {
	tmpDir := t.TempDir()
	stateDir := filepath.Join(tmpDir, "fresh-modalbox")
	t.Setenv("HOME", tmpDir)
	t.Setenv("MODALBOX_DIR", stateDir)
	t.Setenv("MODAL_TOKEN_ID", "")
	t.Setenv("MODAL_TOKEN_SECRET", "")

	var gotAuth string
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/health" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		if gotAuth != "Bearer test-hub-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer hubSrv.Close()

	// Healthy hub + uninitialized stateDir: doctor must NOT create state.db and Hub check must PASS.
	t.Setenv("MODALBOX_HUB", hubSrv.URL)
	t.Setenv("MODALBOX_HUB_TOKEN", "test-hub-token")

	cfg, err := types.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	checks := runDoctorChecks(context.Background(), cfg)

	dbPath := filepath.Join(stateDir, "state.db")
	if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
		t.Fatalf("doctor must be read-only and NOT create state.db, stat err = %v", err)
	}

	var foundHub, foundState bool
	for _, c := range checks {
		switch c.Name {
		case "Hub connectivity":
			foundHub = true
			if c.Status != severityPass {
				t.Errorf("Hub connectivity status = %s (%s), want PASS", c.Status, c.Detail)
			}
		case "Local state & SSH key":
			foundState = true
			if c.Status != severityWarn {
				t.Errorf("Local state & SSH key status = %s (%s), want WARN", c.Status, c.Detail)
			}
			if !strings.Contains(c.Detail, "state.db not initialized yet") {
				t.Errorf("Local state detail = %q, want mention of state.db not initialized yet", c.Detail)
			}
		}
	}
	if !foundHub {
		t.Errorf("expected Hub connectivity check when MODALBOX_HUB is set; checks=%+v", checks)
	}
	if !foundState {
		t.Errorf("expected Local state & SSH key check; checks=%+v", checks)
	}
	if gotAuth != "Bearer test-hub-token" {
		t.Errorf("hub health Authorization header = %q, want Bearer test-hub-token", gotAuth)
	}

	// Unauthorized hub token must report Hub connectivity FAIL.
	cfgBadToken := &types.Config{
		HubURL:   hubSrv.URL,
		HubToken: "wrong-token",
	}
	badChecks := runDoctorChecks(context.Background(), cfgBadToken)
	var badHubStatus checkSeverity
	for _, c := range badChecks {
		if c.Name == "Hub connectivity" {
			badHubStatus = c.Status
		}
	}
	if badHubStatus != severityFail {
		t.Errorf("unauthorized Hub connectivity status = %q, want FAIL", badHubStatus)
	}
}

func TestUpAndRmFailFastWhenHubConfigured(t *testing.T) {
	tmpDir := t.TempDir()
	stateDir := filepath.Join(tmpDir, "modalbox-state")
	t.Setenv("HOME", tmpDir)
	t.Setenv("MODALBOX_DIR", stateDir)
	t.Setenv("MODALBOX_HUB", "https://hub.example.ts.net")
	t.Setenv("MODALBOX_HUB_TOKEN", "tok")

	// modalbox up must fail fast when hub is configured.
	upCmd := newRootCmd()
	var upOut bytes.Buffer
	upCmd.SetOut(&upOut)
	upCmd.SetErr(&upOut)
	upCmd.SetArgs([]string{"up", "dev1"})
	upErr := upCmd.Execute()
	if upErr == nil {
		t.Fatalf("expected `modalbox up` to fail when MODALBOX_HUB is configured")
	}
	if !strings.Contains(strings.ToLower(upErr.Error()), "hub") {
		t.Errorf("unexpected up error message: %v", upErr)
	}

	// modalbox rm must fail fast when hub is configured.
	rmCmd := newRootCmd()
	var rmOut bytes.Buffer
	rmCmd.SetOut(&rmOut)
	rmCmd.SetErr(&rmOut)
	rmCmd.SetArgs([]string{"rm", "--force", "dev1"})
	rmErr := rmCmd.Execute()
	if rmErr == nil {
		t.Fatalf("expected `modalbox rm` to fail when MODALBOX_HUB is configured")
	}
	if !strings.Contains(strings.ToLower(rmErr.Error()), "hub") {
		t.Errorf("unexpected rm error message: %v", rmErr)
	}

	// Neither command should have created a local state.db.
	if _, err := os.Stat(filepath.Join(stateDir, "state.db")); !os.IsNotExist(err) {
		t.Errorf("expected no local state.db to be created when hub client fails fast, stat err = %v", err)
	}
}

func TestIsLoopbackAddrAndServeAddrResolution(t *testing.T) {
	loopbackTests := []struct {
		addr string
		want bool
	}{
		{addr: "127.0.0.1:4321", want: true},
		{addr: "127.0.0.2:4321", want: true},
		{addr: "localhost:4321", want: true},
		{addr: "LOCALHOST:8080", want: true},
		{addr: "[::1]:4321", want: true},
		{addr: "127.0.0.1", want: true},
		{addr: "::1", want: true},
		{addr: "0.0.0.0:4321", want: false},
		{addr: "[::]:4321", want: false},
		{addr: ":4321", want: false},
		{addr: "192.168.1.50:4321", want: false},
		{addr: "100.64.0.1:4321", want: false},
		{addr: "mac-mini.tail1234.ts.net:4321", want: false},
		{addr: "", want: false},
	}

	for _, tc := range loopbackTests {
		if got := isLoopbackAddr(tc.addr); got != tc.want {
			t.Errorf("isLoopbackAddr(%q) = %v, want %v", tc.addr, got, tc.want)
		}
	}

	// Verify `serve` honors MODALBOX_PROXY_ADDR when --addr is not passed,
	// and lets explicit --addr override MODALBOX_PROXY_ADDR.
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("MODALBOX_DIR", filepath.Join(tmpDir, "modalbox"))
	t.Setenv("MODALBOX_PROXY_ADDR", "127.0.0.1:9876")

	cfg, err := types.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.ProxyAddr != "127.0.0.1:9876" {
		t.Fatalf("cfg.ProxyAddr = %q, want 127.0.0.1:9876", cfg.ProxyAddr)
	}

	serveNoFlag := newServeCmd()
	if err := serveNoFlag.ParseFlags([]string{}); err != nil {
		t.Fatalf("ParseFlags empty: %v", err)
	}
	defaultFlagVal, _ := serveNoFlag.Flags().GetString("addr")
	if got := resolveServeAddr(serveNoFlag.Flags().Changed("addr"), defaultFlagVal, cfg); got != "127.0.0.1:9876" {
		t.Errorf("resolveServeAddr without --addr = %q, want 127.0.0.1:9876 (MODALBOX_PROXY_ADDR)", got)
	}

	serveWithFlag := newServeCmd()
	if err := serveWithFlag.ParseFlags([]string{"--addr", "0.0.0.0:5555"}); err != nil {
		t.Fatalf("ParseFlags --addr: %v", err)
	}
	explicitFlagVal, _ := serveWithFlag.Flags().GetString("addr")
	if got := resolveServeAddr(serveWithFlag.Flags().Changed("addr"), explicitFlagVal, cfg); got != "0.0.0.0:5555" {
		t.Errorf("resolveServeAddr with --addr = %q, want 0.0.0.0:5555", got)
	}
}

type e2eMockLifecycle struct {
	wakeCalls atomic.Int32
	execCmd   []string
	stdinBuf  bytes.Buffer
}

func (m *e2eMockLifecycle) Create(context.Context, types.CreateOpts) (*types.Box, error) {
	return nil, nil
}
func (m *e2eMockLifecycle) EnsureRunning(_ context.Context, box *types.Box) (*types.Box, error) {
	m.wakeCalls.Add(1)
	cp := *box
	cp.Status = types.StatusRunning
	cp.LastActiveAt = time.Now().UTC()
	return &cp, nil
}
func (m *e2eMockLifecycle) Pause(_ context.Context, box *types.Box) (*types.Box, error) {
	return box, nil
}
func (m *e2eMockLifecycle) Terminate(context.Context, *types.Box) error { return nil }
func (m *e2eMockLifecycle) RefreshStatus(context.Context, *types.Box) (types.BoxStatus, error) {
	return types.StatusRunning, nil
}
func (m *e2eMockLifecycle) TunnelURL(context.Context, *types.Box) (string, error) { return "", nil }
func (m *e2eMockLifecycle) CheckAuth(context.Context) error                       { return nil }
func (m *e2eMockLifecycle) ExecStream(_ context.Context, _ *types.Box, cmd []string, _ *types.ExecOpts) (*types.ExecPipes, error) {
	m.execCmd = append([]string(nil), cmd...)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer outW.Close()
		// Stream raw binary bytes back continuously like a real full-duplex SSH/SFTP server.
		_, _ = io.Copy(outW, io.TeeReader(inR, &m.stdinBuf))
	}()
	return &types.ExecPipes{
		Stdin:  inW,
		Stdout: outR,
		Stderr: io.NopCloser(strings.NewReader("sshd debug info\n")),
		WaitContextFunc: func(ctx context.Context) (int, error) {
			select {
			case <-done:
				return 0, nil
			case <-ctx.Done():
				return -1, ctx.Err()
			}
		},
	}, nil
}

func TestEndToEndHubSSHProxyOverWebSocket(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC()
	if err := st.CreateBox(context.Background(), &types.Box{
		Name:          "api",
		SandboxID:     "sx-e2e-1",
		Profile:       types.ProfileLite,
		Runtime:       types.RuntimeGVisor,
		IdleSecs:      1800,
		SessionSecs:   86400,
		EncryptedPort: 3773,
		AuthToken:     "box-token",
		Status:        types.StatusPaused, // paused box without --t3!
		CreatedAt:     now,
		LastActiveAt:  now,
	}); err != nil {
		t.Fatalf("CreateBox: %v", err)
	}

	lc := &e2eMockLifecycle{}
	hubProxy, err := proxy.NewServer(proxy.ServerConfig{
		Addr:      "127.0.0.1:0",
		HubToken:  "hub-secret-token",
		Store:     st,
		Lifecycle: lc,
	})
	if err != nil {
		t.Fatalf("proxy.NewServer: %v", err)
	}
	hubSrv := httptest.NewServer(hubProxy.Handler())
	defer hubSrv.Close()

	// Build a 96KiB binary payload containing NULs, 0xFF, and CRLFs.
	payload := make([]byte, 96*1024)
	for i := range payload {
		payload[i] = byte(i % 256)
	}

	// Secondary Mac has NO local store and NO local Modal lifecycle client — only hub URL + token.
	hubClient := core.NewHubClient(hubSrv.URL, "hub-secret-token")
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var stderr bytes.Buffer

	proxyErrCh := make(chan error, 1)
	go func() {
		proxyErrCh <- ssh.RunProxyWithOptions(
			context.Background(),
			"modalbox-api",
			nil,
			nil,
			hubClient,
			inR,
			outW,
			&stderr,
			ssh.ProxyOptions{
				HubURL:     hubSrv.URL,
				HubToken:   "hub-secret-token",
				FallbackWS: true,
			},
		)
		_ = outW.Close()
	}()

	go func() {
		_, _ = inW.Write(payload)
	}()

	got := make([]byte, len(payload))
	if _, err := io.ReadFull(outR, got); err != nil {
		t.Fatalf("read echoed binary payload over hub WS: %v (stderr=%q)", err, stderr.String())
	}
	_ = inW.Close()

	if err := <-proxyErrCh; err != nil {
		t.Fatalf("RunProxyWithOptions over hub WS failed: %v (stderr=%q)", err, stderr.String())
	}

	if lc.wakeCalls.Load() != 1 {
		t.Errorf("EnsureRunning calls = %d, want 1", lc.wakeCalls.Load())
	}
	if strings.Join(lc.execCmd, " ") != "/usr/sbin/sshd -i -e" {
		t.Errorf("ExecStream cmd = %v, want [/usr/sbin/sshd -i -e]", lc.execCmd)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("stdout binary payload mismatch: got %d bytes, want %d bytes", len(got), len(payload))
	}
	if !strings.Contains(stderr.String(), "connecting to api via hub") {
		t.Errorf("expected hub connection message on stderr, got %q", stderr.String())
	}

	// Wrong hub token must be rejected cleanly with 401 and zero stdout output.
	var badStdout, badStderr bytes.Buffer
	badHubClient := core.NewHubClient(hubSrv.URL, "wrong-token")
	err = ssh.RunProxyWithOptions(
		context.Background(),
		"modalbox-api",
		nil,
		nil,
		badHubClient,
		bytes.NewReader([]byte("SSH-2.0-test\r\n")),
		&badStdout,
		&badStderr,
		ssh.ProxyOptions{
			HubURL:   hubSrv.URL,
			HubToken: "wrong-token",
		},
	)
	if err == nil {
		t.Fatalf("expected error with wrong hub token, got nil")
	}
	if badStdout.Len() != 0 {
		t.Errorf("stdout must remain empty on auth failure, got %q", badStdout.String())
	}
}
