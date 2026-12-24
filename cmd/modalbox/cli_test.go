package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/proxy"
	"github.com/Sethu-madhav/modalbox/internal/setup"
	"github.com/Sethu-madhav/modalbox/internal/ssh"
	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestRootCommandStructureAndFlags(t *testing.T) {
	root := newRootCmd()

	expectedSubcommands := map[string][]string{
		"init":      {"hub", "hub-token", "ssh-config", "forward-agent"},
		"up":        {"profile", "gpu", "idle", "t3", "secret", "image", "runtime", "volume", "port", "from", "repo", "env-file"},
		"ls":        {"json", "refresh"},
		"status":    {"json"},
		"ssh":       {"forward-agent"},
		"ssh-proxy": {"verbose", "ws"},
		"wake":      nil,
		"pause":     {"all"},
		"rm":        {"yes", "force"},
		"snapshot":  {"name", "note"},
		"ports":     {"json"},
		"setup":     {"uninstall", "dry-run", "config", "ssh-config"},
		"serve":     {"addr", "tailscale", "install-launchd", "hub-token"},
		"pair":      nil,
		"mcp":       nil,
		"doctor":    nil,
		"bench":     {"profile", "gpu", "runtime", "image", "runs", "size", "idle", "warmup", "json"},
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

	// Verify shorthand flags for ssh -A and pause -a.
	if sshCmd, _, err := root.Find([]string{"ssh"}); err != nil || sshCmd.Flags().ShorthandLookup("A") == nil {
		t.Errorf("ssh command missing -A shorthand for --forward-agent (err=%v)", err)
	}
	if pauseCmd, _, err := root.Find([]string{"pause"}); err != nil || pauseCmd.Flags().ShorthandLookup("a") == nil {
		t.Errorf("pause command missing -a shorthand for --all (err=%v)", err)
	}
	if rmCmd, _, err := root.Find([]string{"rm"}); err != nil || rmCmd.Flags().ShorthandLookup("y") == nil || rmCmd.Flags().ShorthandLookup("f") == nil {
		t.Errorf("rm command missing -y or -f shorthand (err=%v)", err)
	}

	// Verify snapshot nested subcommands (ls --json, rm).
	if snapLs, _, err := root.Find([]string{"snapshot", "ls"}); err != nil || snapLs.Name() != "ls" || snapLs.Flags().Lookup("json") == nil {
		t.Errorf("snapshot ls subcommand missing or lacks --json (err=%v)", err)
	}
	if snapRm, _, err := root.Find([]string{"snapshot", "rm"}); err != nil || snapRm.Name() != "rm" {
		t.Errorf("snapshot rm subcommand missing (err=%v)", err)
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
		Name:       "api",
		SandboxID:  "sx-12345",
		Profile:    types.ProfileDev,
		Runtime:    types.RuntimeVM,
		ExtraPorts: []int{3000, 8000},
		TunnelURL:  "https://tunnel.modal.host",
		TunnelURLs: map[int]string{
			3773: "https://tunnel.modal.host",
			3000: "https://preview-3000.modal.host",
		},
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
		"Preview Ports:",
		":3000 -> http://api-3000.localhost:4321 (tunnel: https://preview-3000.modal.host)",
		":8000 -> http://api-8000.localhost:4321",
		"modalbox ports api",
		"cursor --remote ssh-remote+modalbox-api /home/dev/workspace",
		"code --remote ssh-remote+modalbox-api /home/dev/workspace",
		"modalbox ssh api -- claude",
		"modalbox ssh api -- codex",
		"modalbox setup claude-desktop",
		"modalbox setup claude-code",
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
		"NAME", "PROFILE", "GPU", "STATUS", "EST. RATE", "SSH HOST", "PROXY URL", "LAST ACTIVE",
		"modalbox-api", "http://api.localhost:4321", "10m ago", "~$0.08/hr (up 10m)",
		"train", "A10G", "paused", "$0/hr", "modalbox-train", "2h ago",
		"Active spend: 1 running box(es), est. ~$0.08/hr (run 'modalbox pause --all' for $0/hr idle)",
	} {
		if !strings.Contains(tableOut, want) {
			t.Errorf("table output missing %q\nOutput:\n%s", want, tableOut)
		}
	}

	// When all boxes are paused, no Active spend footer should be printed.
	var pausedBuf bytes.Buffer
	pausedOnly := []*types.Box{boxes[1]}
	if err := renderBoxList(&pausedBuf, pausedOnly, cfg, false, now); err != nil {
		t.Fatalf("renderBoxList paused only: %v", err)
	}
	if strings.Contains(pausedBuf.String(), "Active spend:") {
		t.Errorf("paused-only table should not show Active spend footer:\n%s", pausedBuf.String())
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
		ExtraPorts:   []int{3000, 8000},
		Volumes:      []types.VolumeMount{{Name: "hf-cache", MountPath: "/cache"}},
		RepoURL:      "https://github.com/example/repo.git",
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
	for _, want := range []string{
		"Box:", "web", "sx-web", "modalbox-web",
		"Volumes:      hf-cache:/cache",
		"Extra Ports:  3000, 8000",
		"Repo:         https://github.com/example/repo.git",
		"Recent Events:", "created", "profile=lite",
	} {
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
func (m *e2eMockLifecycle) Snapshot(_ context.Context, _ *types.Box) (string, error) {
	return "im-mock-snapshot", nil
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

func TestInitForwardAgentAndSSHArgs(t *testing.T) {
	tmpDir := t.TempDir()
	stateDir := filepath.Join(tmpDir, "modalbox-state")
	sshCfgPath := filepath.Join(tmpDir, "ssh_config")

	t.Setenv("MODALBOX_DIR", stateDir)
	t.Setenv("MODALBOX_HUB", "")
	t.Setenv("MODALBOX_HUB_TOKEN", "")

	// `modalbox init --forward-agent` persists ForwardAgent=true and writes `ForwardAgent yes`.
	initCmd := newRootCmd()
	var out bytes.Buffer
	initCmd.SetOut(&out)
	initCmd.SetErr(&out)
	initCmd.SetArgs([]string{"init", "--forward-agent", "--ssh-config", sshCfgPath})
	if err := initCmd.Execute(); err != nil {
		t.Fatalf("modalbox init --forward-agent failed: %v\nOutput:\n%s", err, out.String())
	}

	cfg, err := types.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !cfg.ForwardAgent {
		t.Fatalf("expected cfg.ForwardAgent=true after init --forward-agent")
	}

	sshCfgBytes, err := os.ReadFile(sshCfgPath)
	if err != nil {
		t.Fatalf("read ssh_config: %v", err)
	}
	if !strings.Contains(string(sshCfgBytes), "ForwardAgent yes") {
		t.Errorf("ssh_config missing ForwardAgent yes:\n%s", string(sshCfgBytes))
	}

	// Re-running init without --forward-agent preserves persisted cfg.ForwardAgent=true.
	initAgain := newRootCmd()
	initAgain.SetOut(&out)
	initAgain.SetErr(&out)
	initAgain.SetArgs([]string{"init", "--ssh-config", sshCfgPath})
	if err := initAgain.Execute(); err != nil {
		t.Fatalf("re-running modalbox init failed: %v", err)
	}
	sshCfgBytes, err = os.ReadFile(sshCfgPath)
	if err != nil {
		t.Fatalf("read ssh_config after second init: %v", err)
	}
	if !strings.Contains(string(sshCfgBytes), "ForwardAgent yes") {
		t.Errorf("second init dropped ForwardAgent yes:\n%s", string(sshCfgBytes))
	}

	// buildSSHArgs prepends -A before host when forwardAgent is true.
	if got := buildSSHArgs("dev1", []string{"ls", "-la"}, false); !reflect.DeepEqual(got, []string{"modalbox-dev1", "ls", "-la"}) {
		t.Errorf("buildSSHArgs(false) = %v", got)
	}
	if got := buildSSHArgs("dev1", []string{"ls", "-la"}, true); !reflect.DeepEqual(got, []string{"-A", "modalbox-dev1", "ls", "-la"}) {
		t.Errorf("buildSSHArgs(true) = %v", got)
	}

	// Verify Cobra flag parsing with SetInterspersed(false):
	// `modalbox ssh -A dev1 ls -la` enables forward-agent while keeping remote `-la` untouched.
	sshCmd1 := newSSHCmd()
	if err := sshCmd1.ParseFlags([]string{"-A", "dev1", "ls", "-la"}); err != nil {
		t.Fatalf("ParseFlags(-A dev1 ls -la): %v", err)
	}
	fwd1, _ := sshCmd1.Flags().GetBool("forward-agent")
	if !fwd1 {
		t.Errorf("expected forward-agent=true for `-A dev1 ls -la`")
	}
	if !reflect.DeepEqual(sshCmd1.Flags().Args(), []string{"dev1", "ls", "-la"}) {
		t.Errorf("args = %v, want [dev1 ls -la]", sshCmd1.Flags().Args())
	}

	// `modalbox ssh dev1 ls -A` must pass `-A` through to the remote command.
	sshCmd2 := newSSHCmd()
	if err := sshCmd2.ParseFlags([]string{"dev1", "ls", "-A"}); err != nil {
		t.Fatalf("ParseFlags(dev1 ls -A): %v", err)
	}
	fwd2, _ := sshCmd2.Flags().GetBool("forward-agent")
	if fwd2 {
		t.Errorf("expected forward-agent=false when -A appears after <name>")
	}
	if !reflect.DeepEqual(sshCmd2.Flags().Args(), []string{"dev1", "ls", "-A"}) {
		t.Errorf("args = %v, want [dev1 ls -A]", sshCmd2.Flags().Args())
	}
}

func TestParsePortSpecs(t *testing.T) {
	tests := []struct {
		name    string
		specs   []string
		want    []int
		wantErr bool
	}{
		{name: "empty", specs: nil, want: nil},
		{name: "single", specs: []string{"3000"}, want: []int{3000}},
		{name: "comma and repeatable deduped sorted", specs: []string{"8000,3000", "5173", "3000"}, want: []int{3000, 5173, 8000}},
		{name: "whitespace trimmed", specs: []string{" 3000 , 8080 "}, want: []int{3000, 8080}},
		{name: "boundary ports", specs: []string{"1,65535"}, want: []int{1, 65535}},
		{name: "zero port", specs: []string{"0"}, wantErr: true},
		{name: "negative port", specs: []string{"-80"}, wantErr: true},
		{name: "too large port", specs: []string{"65536"}, wantErr: true},
		{name: "non-numeric", specs: []string{"http"}, wantErr: true},
		{name: "trailing comma", specs: []string{"3000,"}, wantErr: true},
		{name: "empty string", specs: []string{""}, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parsePortSpecs(tc.specs)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parsePortSpecs(%v) expected error, got %v", tc.specs, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parsePortSpecs(%v) unexpected error: %v", tc.specs, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("parsePortSpecs(%v) = %v, want %v", tc.specs, got, tc.want)
			}
		})
	}
}

func TestResolveFromSourceAndUpFlags(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC()
	if err := st.CreateSnapshot(ctx, &types.Snapshot{
		ID:        "base-py",
		ImageID:   "im-snap-111",
		BoxName:   "dev1",
		Note:      "python deps",
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}
	if err := st.CreateBox(ctx, &types.Box{
		Name:            "gpu-paused",
		SandboxID:       "sb-gpu1",
		Profile:         types.ProfileGPU,
		Runtime:         types.RuntimeGVisor,
		GPU:             "L4",
		IdleSecs:        600,
		SessionSecs:     86400,
		EncryptedPort:   3773,
		Status:          types.StatusPaused,
		SnapshotImageID: "im-gpu-paused-222",
		CreatedAt:       now,
		LastActiveAt:    now,
	}); err != nil {
		t.Fatalf("CreateBox gpu-paused: %v", err)
	}
	if err := st.CreateBox(ctx, &types.Box{
		Name:            "dev-running",
		SandboxID:       "sx-dev1",
		Profile:         types.ProfileDev,
		Runtime:         types.RuntimeVM,
		IdleSecs:        1800,
		SessionSecs:     86400,
		EncryptedPort:   3773,
		Status:          types.StatusRunning,
		SnapshotImageID: "im-stale-ignored",
		CreatedAt:       now,
		LastActiveAt:    now,
	}); err != nil {
		t.Fatalf("CreateBox dev-running: %v", err)
	}
	if err := st.CreateBox(ctx, &types.Box{
		Name:          "dev-paused-nosnap",
		SandboxID:     "sx-dev2",
		Profile:       types.ProfileDev,
		Runtime:       types.RuntimeVM,
		IdleSecs:      1800,
		SessionSecs:   86400,
		EncryptedPort: 3773,
		Status:        types.StatusPaused,
		CreatedAt:     now,
		LastActiveAt:  now,
	}); err != nil {
		t.Fatalf("CreateBox dev-paused-nosnap: %v", err)
	}

	// Direct im-...
	img, boxToSnap, err := resolveFromSource(ctx, "im-direct-999", st)
	if err != nil || img != "im-direct-999" || boxToSnap != nil {
		t.Fatalf("direct im-... = (%q, %v, %v)", img, boxToSnap, err)
	}
	if _, _, err := resolveFromSource(ctx, "im-", st); err == nil {
		t.Errorf("expected error for bare 'im-'")
	}

	// Saved snapshot label
	img, boxToSnap, err = resolveFromSource(ctx, "base-py", st)
	if err != nil || img != "im-snap-111" || boxToSnap != nil {
		t.Fatalf("snapshot label = (%q, %v, %v)", img, boxToSnap, err)
	}

	// Paused box with SnapshotImageID reuses SnapshotImageID without live snapshot
	img, boxToSnap, err = resolveFromSource(ctx, "gpu-paused", st)
	if err != nil || img != "im-gpu-paused-222" || boxToSnap != nil {
		t.Fatalf("paused box with snap = (%q, %v, %v)", img, boxToSnap, err)
	}

	// Running box requires live snapshot
	img, boxToSnap, err = resolveFromSource(ctx, "modalbox-dev-running", st)
	if err != nil || img != "" || boxToSnap == nil || boxToSnap.Name != "dev-running" {
		t.Fatalf("running box = (%q, %v, %v)", img, boxToSnap, err)
	}

	// Paused box without SnapshotImageID requires live snapshot
	img, boxToSnap, err = resolveFromSource(ctx, "dev-paused-nosnap", st)
	if err != nil || img != "" || boxToSnap == nil || boxToSnap.Name != "dev-paused-nosnap" {
		t.Fatalf("paused box without snap = (%q, %v, %v)", img, boxToSnap, err)
	}

	// Unknown source returns error
	if _, _, err := resolveFromSource(ctx, "does-not-exist", st); err == nil {
		t.Errorf("expected error for missing source")
	}

	// Combining --from and --image on `modalbox up` fails fast.
	tmpDir := t.TempDir()
	t.Setenv("MODALBOX_DIR", filepath.Join(tmpDir, "state"))
	t.Setenv("MODALBOX_HUB", "")
	upCmd := newRootCmd()
	var upOut bytes.Buffer
	upCmd.SetOut(&upOut)
	upCmd.SetErr(&upOut)
	upCmd.SetArgs([]string{"up", "newbox", "--from", "im-123", "--image", "ubuntu:24.04"})
	if err := upCmd.Execute(); err == nil || !strings.Contains(err.Error(), "cannot combine --from and --image") {
		t.Errorf("expected --from + --image conflict error, got %v", err)
	}

	// renderUpSummary prints volumes, repo, and extra preview URLs.
	var sumBuf bytes.Buffer
	renderUpSummary(&sumBuf, &types.Box{
		Name:          "web",
		SandboxID:     "sx-web",
		Profile:       types.ProfileDev,
		Runtime:       types.RuntimeVM,
		IdleSecs:      1800,
		EncryptedPort: 3773,
		ExtraPorts:    []int{3000, 8000},
		Volumes:       []types.VolumeMount{{Name: "data", MountPath: "/data"}},
		RepoURL:       "https://github.com/org/app.git",
	}, &types.Config{ProxyAddr: "127.0.0.1:4321"})
	for _, want := range []string{
		"Volumes:     data:/data",
		"Repo:        https://github.com/org/app.git",
		"Previews:",
		":3000 -> http://web-3000.localhost:4321",
		":8000 -> http://web-8000.localhost:4321",
	} {
		if !strings.Contains(sumBuf.String(), want) {
			t.Errorf("up summary missing %q\nOutput:\n%s", want, sumBuf.String())
		}
	}
}

type refreshMockLifecycle struct {
	e2eMockLifecycle
	mu            sync.Mutex
	inFlight      int
	maxConcurrent int
	statusByBox   map[string]types.BoxStatus
	errByBox      map[string]error
	delay         time.Duration
}

func (m *refreshMockLifecycle) RefreshStatus(_ context.Context, box *types.Box) (types.BoxStatus, error) {
	m.mu.Lock()
	m.inFlight++
	if m.inFlight > m.maxConcurrent {
		m.maxConcurrent = m.inFlight
	}
	m.mu.Unlock()

	if m.delay > 0 {
		time.Sleep(m.delay)
	}

	m.mu.Lock()
	m.inFlight--
	err := m.errByBox[box.Name]
	st := m.statusByBox[box.Name]
	m.mu.Unlock()

	if err != nil {
		return "", err
	}
	return st, nil
}

func TestRefreshBoxesStatusBoundedConcurrencyAndLastActive(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	origActive := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	statusMap := make(map[string]types.BoxStatus)
	errMap := make(map[string]error)
	boxes := make([]*types.Box, 0, 8)
	for i := 0; i < 8; i++ {
		name := "box-" + string(rune('a'+i))
		initial := types.StatusRunning
		if i == 1 {
			initial = types.StatusPaused
		}
		b := &types.Box{
			Name:          name,
			SandboxID:     "sx-" + name,
			Profile:       types.ProfileDev,
			Runtime:       types.RuntimeVM,
			IdleSecs:      1800,
			SessionSecs:   86400,
			EncryptedPort: 3773,
			Status:        initial,
			CreatedAt:     origActive,
			LastActiveAt:  origActive,
		}
		if err := st.CreateBox(ctx, b); err != nil {
			t.Fatalf("CreateBox %s: %v", name, err)
		}
		boxes = append(boxes, b)

		switch i {
		case 0:
			// running -> paused must preserve LastActiveAt!
			statusMap[name] = types.StatusPaused
		case 1:
			// paused -> running updates LastActiveAt to now!
			statusMap[name] = types.StatusRunning
		case 2:
			// error leaves status unchanged
			errMap[name] = errors.New("transient modal error")
		default:
			statusMap[name] = types.StatusRunning
		}
	}

	lc := &refreshMockLifecycle{
		statusByBox: statusMap,
		errByBox:    errMap,
		delay:       15 * time.Millisecond,
	}

	refreshBoxesStatus(ctx, boxes, st, lc, now)

	if lc.maxConcurrent > lsRefreshConcurrency {
		t.Errorf("maxConcurrent = %d, exceeded limit %d", lc.maxConcurrent, lsRefreshConcurrency)
	}
	if lc.maxConcurrent < 2 {
		t.Errorf("expected concurrent refreshes, maxConcurrent = %d", lc.maxConcurrent)
	}

	// box-a transitioned running -> paused and preserved LastActiveAt
	b0, err := st.GetBox(ctx, "box-a")
	if err != nil {
		t.Fatalf("GetBox box-a: %v", err)
	}
	if b0.Status != types.StatusPaused || !b0.LastActiveAt.Equal(origActive) {
		t.Errorf("box-a after pause transition = (status=%s, lastActive=%v), want (paused, %v)", b0.Status, b0.LastActiveAt, origActive)
	}

	// box-b transitioned paused -> running and updated LastActiveAt to now
	b1, err := st.GetBox(ctx, "box-b")
	if err != nil {
		t.Fatalf("GetBox box-b: %v", err)
	}
	if b1.Status != types.StatusRunning || !b1.LastActiveAt.Equal(now) {
		t.Errorf("box-b after running transition = (status=%s, lastActive=%v), want (running, %v)", b1.Status, b1.LastActiveAt, now)
	}

	// box-c had an error and remained running
	b2, err := st.GetBox(ctx, "box-c")
	if err != nil {
		t.Fatalf("GetBox box-c: %v", err)
	}
	if b2.Status != types.StatusRunning {
		t.Errorf("box-c status = %s, want running", b2.Status)
	}
}

func TestPauseAllAndArgValidation(t *testing.T) {
	ctx := context.Background()

	// Neither box name nor --all -> error.
	cmdNone := newRootCmd()
	var buf bytes.Buffer
	cmdNone.SetOut(&buf)
	cmdNone.SetErr(&buf)
	cmdNone.SetArgs([]string{"pause"})
	if err := cmdNone.Execute(); err == nil {
		t.Fatalf("expected error for `modalbox pause` with no args and no --all")
	}

	// Both box name and --all -> error.
	cmdBoth := newRootCmd()
	cmdBoth.SetOut(&buf)
	cmdBoth.SetErr(&buf)
	cmdBoth.SetArgs([]string{"pause", "dev1", "--all"})
	if err := cmdBoth.Execute(); err == nil {
		t.Fatalf("expected error for `modalbox pause dev1 --all`")
	}

	// All paused -> prints message and never calls pauseFn.
	var out, errOut bytes.Buffer
	called := 0
	err := pauseAllBoxes(ctx, []*types.Box{
		{Name: "p1", Status: types.StatusPaused},
		{Name: "s1", Status: types.StatusStopped},
	}, func(context.Context, *types.Box) (*types.Box, error) {
		called++
		return nil, nil
	}, &out, &errOut)
	if err != nil {
		t.Fatalf("pauseAllBoxes all paused err: %v", err)
	}
	if called != 0 {
		t.Errorf("pauseFn called %d times, want 0", called)
	}
	if !strings.Contains(out.String(), "All boxes are already paused ($0/hr idle).") {
		t.Errorf("unexpected output: %q", out.String())
	}

	// Mix of running + paused with one failure pauses remaining running boxes and reports error.
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC()
	boxes := []*types.Box{
		{Name: "run1", SandboxID: "sx-1", Profile: types.ProfileDev, Runtime: types.RuntimeVM, IdleSecs: 1800, SessionSecs: 86400, EncryptedPort: 3773, Status: types.StatusRunning, CreatedAt: now, LastActiveAt: now},
		{Name: "run2", SandboxID: "sx-2", Profile: types.ProfileDev, Runtime: types.RuntimeVM, IdleSecs: 1800, SessionSecs: 86400, EncryptedPort: 3773, Status: types.StatusRunning, CreatedAt: now, LastActiveAt: now},
		{Name: "paused1", SandboxID: "sx-3", Profile: types.ProfileDev, Runtime: types.RuntimeVM, IdleSecs: 1800, SessionSecs: 86400, EncryptedPort: 3773, Status: types.StatusPaused, CreatedAt: now, LastActiveAt: now},
	}
	for _, b := range boxes {
		if err := st.CreateBox(ctx, b); err != nil {
			t.Fatalf("CreateBox %s: %v", b.Name, err)
		}
	}

	out.Reset()
	errOut.Reset()
	var pausedNames []string
	err = pauseAllBoxes(ctx, boxes, func(ctx context.Context, b *types.Box) (*types.Box, error) {
		if b.Name == "run1" {
			return nil, errors.New("modal 500")
		}
		pausedNames = append(pausedNames, b.Name)
		cp := *b
		cp.Status = types.StatusPaused
		if err := st.UpdateBox(ctx, &cp); err != nil {
			return nil, err
		}
		_ = st.LogEvent(ctx, cp.Name, types.EventPaused, "sandbox="+cp.SandboxID)
		return &cp, nil
	}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "run1") {
		t.Fatalf("expected error mentioning run1, got %v", err)
	}
	if !reflect.DeepEqual(pausedNames, []string{"run2"}) {
		t.Errorf("pausedNames = %v, want [run2]", pausedNames)
	}
	if !strings.Contains(out.String(), "Paused 1 box(es) ($0/hr idle).") {
		t.Errorf("expected summary in output, got %q", out.String())
	}
	if !strings.Contains(errOut.String(), "Error pausing box \"run1\"") {
		t.Errorf("expected error line on stderr, got %q", errOut.String())
	}

	b2, _ := st.GetBox(ctx, "run2")
	if b2.Status != types.StatusPaused {
		t.Errorf("run2 status = %s, want paused", b2.Status)
	}
	evs, _ := st.ListEvents(ctx, "run2", 5)
	if len(evs) == 0 || evs[0].Event != types.EventPaused {
		t.Errorf("expected EventPaused logged for run2, got %+v", evs)
	}
}

func TestSnapshotLifecycleAndCommands(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	stateDir := filepath.Join(tmpDir, "modalbox-state")
	t.Setenv("MODALBOX_DIR", stateDir)
	t.Setenv("MODALBOX_HUB", "")

	dbPath := filepath.Join(stateDir, "state.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	box := &types.Box{
		Name:          "dev1",
		SandboxID:     "sx-1",
		Profile:       types.ProfileDev,
		Runtime:       types.RuntimeVM,
		IdleSecs:      1800,
		SessionSecs:   86400,
		EncryptedPort: 3773,
		Status:        types.StatusRunning,
		CreatedAt:     now,
		LastActiveAt:  now,
	}
	if err := st.CreateBox(ctx, box); err != nil {
		t.Fatalf("CreateBox: %v", err)
	}

	// Test createBoxSnapshot with custom label & note.
	lc := &e2eMockLifecycle{}
	snap1, err := createBoxSnapshot(ctx, box, "clean-base", "installed rust", st, lc, now.Add(-15*time.Minute))
	if err != nil {
		t.Fatalf("createBoxSnapshot named: %v", err)
	}
	if snap1.ID != "clean-base" || snap1.ImageID != "im-mock-snapshot" {
		t.Fatalf("unexpected snap1: %+v", snap1)
	}

	// Test createBoxSnapshot without label -> defaults ID to im-...
	snap2, err := createBoxSnapshot(ctx, box, "", "", st, lc, now.Add(-5*time.Minute))
	if err != nil {
		t.Fatalf("createBoxSnapshot unnamed: %v", err)
	}
	if snap2.ID != "im-mock-snapshot" || snap2.ImageID != "im-mock-snapshot" {
		t.Fatalf("unexpected snap2: %+v", snap2)
	}

	evs, err := st.ListEvents(ctx, "dev1", 10)
	if err != nil || len(evs) != 2 || evs[0].Event != types.EventSnapshot {
		t.Fatalf("expected 2 EventSnapshot events, got %+v (err=%v)", evs, err)
	}
	_ = st.Close()

	// `modalbox snapshot ls` table output
	lsCmd := newRootCmd()
	var lsOut bytes.Buffer
	lsCmd.SetOut(&lsOut)
	lsCmd.SetErr(&lsOut)
	lsCmd.SetArgs([]string{"snapshot", "ls"})
	if err := lsCmd.Execute(); err != nil {
		t.Fatalf("modalbox snapshot ls failed: %v", err)
	}
	for _, want := range []string{"ID", "IMAGE ID", "BOX", "CREATED", "NOTE", "clean-base", "im-mock-snapshot", "dev1", "installed rust"} {
		if !strings.Contains(lsOut.String(), want) {
			t.Errorf("snapshot ls missing %q\nOutput:\n%s", want, lsOut.String())
		}
	}

	// `modalbox snapshot ls dev1 --json`
	lsJSON := newRootCmd()
	var jsonOut bytes.Buffer
	lsJSON.SetOut(&jsonOut)
	lsJSON.SetErr(&jsonOut)
	lsJSON.SetArgs([]string{"snapshot", "ls", "dev1", "--json"})
	if err := lsJSON.Execute(); err != nil {
		t.Fatalf("modalbox snapshot ls --json failed: %v", err)
	}
	var decoded []*types.Snapshot
	if err := json.Unmarshal(jsonOut.Bytes(), &decoded); err != nil {
		t.Fatalf("unmarshal snapshot ls json: %v", err)
	}
	if len(decoded) != 2 {
		t.Fatalf("decoded snapshots = %d, want 2", len(decoded))
	}

	// `modalbox snapshot rm clean-base`
	rmCmd := newRootCmd()
	var rmOut bytes.Buffer
	rmCmd.SetOut(&rmOut)
	rmCmd.SetErr(&rmOut)
	rmCmd.SetArgs([]string{"snapshot", "rm", "clean-base", "--keep-image"})
	if err := rmCmd.Execute(); err != nil {
		t.Fatalf("modalbox snapshot rm failed: %v", err)
	}
	if !strings.Contains(rmOut.String(), `Removed snapshot "clean-base".`) {
		t.Errorf("unexpected rm output: %q", rmOut.String())
	}

	// Fail fast when MODALBOX_HUB is set.
	t.Setenv("MODALBOX_HUB", "https://hub.example.ts.net")
	for _, argv := range [][]string{{"snapshot", "dev1"}, {"snapshot", "ls"}, {"snapshot", "rm", "id1"}} {
		c := newRootCmd()
		var b bytes.Buffer
		c.SetOut(&b)
		c.SetErr(&b)
		c.SetArgs(argv)
		if err := c.Execute(); err == nil || !strings.Contains(strings.ToLower(err.Error()), "hub") {
			t.Errorf("expected hub fail-fast error for %v, got %v", argv, err)
		}
	}
}

func TestRenderPortsTableAndPortsCmd(t *testing.T) {
	box := &types.Box{
		Name:          "api",
		SandboxID:     "sx-api",
		Profile:       types.ProfileDev,
		Runtime:       types.RuntimeVM,
		EncryptedPort: 3773,
		ExtraPorts:    []int{3000, 8000},
		TunnelURL:     "https://primary.modal.host",
		TunnelURLs: map[int]string{
			3773: "https://primary.modal.host",
			3000: "https://p3000.modal.host",
		},
		Status: types.StatusRunning,
	}

	localCfg := &types.Config{ProxyAddr: "127.0.0.1:4321"}
	var tableBuf bytes.Buffer
	if err := renderPortsTable(&tableBuf, box, localCfg, false); err != nil {
		t.Fatalf("renderPortsTable table: %v", err)
	}
	for _, want := range []string{
		"PORT", "ROLE", "PROXY URL", "TUNNEL URL",
		"3773", "primary (t3/ssh)", "http://api.localhost:4321", "https://primary.modal.host",
		"3000", "preview", "http://api-3000.localhost:4321", "https://p3000.modal.host",
		"8000", "http://api-8000.localhost:4321",
	} {
		if !strings.Contains(tableBuf.String(), want) {
			t.Errorf("ports table missing %q\nOutput:\n%s", want, tableBuf.String())
		}
	}

	tsCfg := &types.Config{
		ProxyAddr:       "127.0.0.1:4321",
		TailscaleDomain: "mac-mini.tail1234.ts.net",
	}
	var jsonBuf bytes.Buffer
	if err := renderPortsTable(&jsonBuf, box, tsCfg, true); err != nil {
		t.Fatalf("renderPortsTable json: %v", err)
	}
	var entries []portEntry
	if err := json.Unmarshal(jsonBuf.Bytes(), &entries); err != nil {
		t.Fatalf("unmarshal ports json: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("len(entries) = %d, want 3", len(entries))
	}
	if entries[0].Port != 3773 || entries[0].Role != "primary (t3/ssh)" || entries[0].ProxyURL != "https://api.mac-mini.tail1234.ts.net" {
		t.Errorf("unexpected primary entry: %+v", entries[0])
	}
	if entries[1].Port != 3000 || entries[1].Role != "preview" || entries[1].ProxyURL != "https://api-3000.mac-mini.tail1234.ts.net" || entries[1].TunnelURL != "https://p3000.modal.host" {
		t.Errorf("unexpected port 3000 entry: %+v", entries[1])
	}
	if entries[2].Port != 8000 || entries[2].TunnelURL != "" {
		t.Errorf("unexpected port 8000 entry: %+v", entries[2])
	}

	// End-to-end `modalbox ports api` against isolated SQLite store.
	tmpDir := t.TempDir()
	stateDir := filepath.Join(tmpDir, "modalbox-state")
	t.Setenv("MODALBOX_DIR", stateDir)
	t.Setenv("MODALBOX_HUB", "")
	st, err := store.Open(filepath.Join(stateDir, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	box.IdleSecs = 1800
	box.SessionSecs = 86400
	box.CreatedAt = time.Now().UTC()
	box.LastActiveAt = box.CreatedAt
	if err := st.CreateBox(context.Background(), box); err != nil {
		t.Fatalf("CreateBox: %v", err)
	}
	_ = st.Close()

	portsCmd := newRootCmd()
	var cmdOut bytes.Buffer
	portsCmd.SetOut(&cmdOut)
	portsCmd.SetErr(&cmdOut)
	portsCmd.SetArgs([]string{"ports", "api"})
	if err := portsCmd.Execute(); err != nil {
		t.Fatalf("modalbox ports api failed: %v", err)
	}
	if !strings.Contains(cmdOut.String(), "http://api-3000.localhost:4321") {
		t.Errorf("modalbox ports api output missing preview URL:\n%s", cmdOut.String())
	}
}

func TestSetupCommandDryRunInstallAndUninstall(t *testing.T) {
	tmpDir := t.TempDir()
	stateDir := filepath.Join(tmpDir, "modalbox-state")
	configPath := filepath.Join(tmpDir, "claude_desktop_config.json")
	sshConfigPath := filepath.Join(tmpDir, "ssh_config")

	t.Setenv("HOME", tmpDir)
	t.Setenv("MODALBOX_DIR", stateDir)
	t.Setenv("MODALBOX_HUB", "")

	// --dry-run must NOT create configPath or SSH keypair.
	dryCmd := newRootCmd()
	var dryOut bytes.Buffer
	dryCmd.SetOut(&dryOut)
	dryCmd.SetErr(&dryOut)
	dryCmd.SetArgs([]string{"setup", "claude-desktop", "--dry-run", "--config", configPath, "--ssh-config", sshConfigPath})
	if err := dryCmd.Execute(); err != nil {
		t.Fatalf("modalbox setup --dry-run failed: %v\nOutput:\n%s", err, dryOut.String())
	}
	for _, want := range []string{"CLIENT", "STATUS", "TARGET", "DETAIL", string(setup.ClientClaudeDesktop), "dry-run", configPath} {
		if !strings.Contains(dryOut.String(), want) {
			t.Errorf("setup dry-run output missing %q\nOutput:\n%s", want, dryOut.String())
		}
	}
	if _, err := os.Stat(configPath); !os.IsNotExist(err) {
		t.Errorf("setup --dry-run must not create %s", configPath)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "id_ed25519")); !os.IsNotExist(err) {
		t.Errorf("setup --dry-run must not generate SSH keypair")
	}

	// Real install writes configPath.
	instCmd := newRootCmd()
	var instOut bytes.Buffer
	instCmd.SetOut(&instOut)
	instCmd.SetErr(&instOut)
	instCmd.SetArgs([]string{"setup", "claude-desktop", "--config", configPath, "--ssh-config", sshConfigPath})
	if err := instCmd.Execute(); err != nil {
		t.Fatalf("modalbox setup claude-desktop failed: %v\nOutput:\n%s", err, instOut.String())
	}
	if !strings.Contains(instOut.String(), "configured") {
		t.Errorf("expected 'configured' in setup output:\n%s", instOut.String())
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read written claude config: %v", err)
	}
	if !strings.Contains(string(data), `"modalbox"`) {
		t.Errorf("written claude config missing modalbox entry:\n%s", string(data))
	}

	// --uninstall removes modalbox entry cleanly.
	uninstCmd := newRootCmd()
	var uninstOut bytes.Buffer
	uninstCmd.SetOut(&uninstOut)
	uninstCmd.SetErr(&uninstOut)
	uninstCmd.SetArgs([]string{"setup", "claude-desktop", "--uninstall", "--config", configPath, "--ssh-config", sshConfigPath})
	if err := uninstCmd.Execute(); err != nil {
		t.Fatalf("modalbox setup --uninstall failed: %v\nOutput:\n%s", err, uninstOut.String())
	}
	if !strings.Contains(uninstOut.String(), "removed") {
		t.Errorf("expected 'removed' in uninstall output:\n%s", uninstOut.String())
	}

	// Unsupported client returns error.
	badCmd := newRootCmd()
	badCmd.SetOut(&uninstOut)
	badCmd.SetErr(&uninstOut)
	badCmd.SetArgs([]string{"setup", "unknown-client"})
	if err := badCmd.Execute(); err == nil {
		t.Fatalf("expected error for unsupported setup client")
	}
}
