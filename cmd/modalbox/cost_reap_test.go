package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestCostAndReapCommandsRegistered(t *testing.T) {
	root := newRootCmd()
	want := map[string][]string{
		"cost": {"since", "by", "filter", "json"},
		"reap": {"older-than", "yes", "all-hosts", "json"},
	}
	for name, flags := range want {
		cmd, _, err := root.Find([]string{name})
		if err != nil || cmd.Name() != name {
			t.Fatalf("root missing %q command (err=%v)", name, err)
		}
		for _, f := range flags {
			if cmd.Flags().Lookup(f) == nil {
				t.Errorf("%s missing --%s", name, f)
			}
		}
	}
	reap, _, _ := root.Find([]string{"reap"})
	if f := reap.Flags().Lookup("yes"); f.DefValue != "false" {
		t.Fatalf("reap --yes must default to false, got %q", f.DefValue)
	}
	if d, err := time.ParseDuration(reap.Flags().Lookup("older-than").DefValue); err != nil || d != core.DefaultReapMinAge {
		t.Fatalf("reap --older-than default = %v (%v), want %s", d, err, core.DefaultReapMinAge)
	}
}

func TestParseCostFlags(t *testing.T) {
	opts, err := parseCostFlags("24h", "box", nil, nil)
	if err != nil || opts.GroupBy != core.TagBox || !opts.ByBox || opts.Window != 24*time.Hour {
		t.Fatalf("default = %+v, %v", opts, err)
	}
	opts, err = parseCostFlags("6h", "tag", []string{"team"}, []string{"run=r1"})
	if err != nil || opts.GroupBy != "team" || opts.ByBox || opts.Filter["run"] != "r1" {
		t.Fatalf("--by tag team = %+v, %v", opts, err)
	}
	opts, err = parseCostFlags("6h", "tag:modalbox_box", nil, nil)
	if err != nil || opts.GroupBy != core.TagBox || !opts.ByBox {
		t.Fatalf("--by tag:modalbox_box = %+v, %v", opts, err)
	}
	for _, bad := range []struct {
		since, by string
		args      []string
		filters   []string
	}{
		{"0s", "box", nil, nil},
		{"169h", "box", nil, nil},
		{"soon", "box", nil, nil},
		{"24h", "tag", nil, nil},
		{"24h", "box", []string{"extra"}, nil},
		{"24h", "tag:", nil, nil},
		{"24h", "gpu", nil, nil},
		{"24h", "box", nil, []string{"novalue"}},
	} {
		if _, err := parseCostFlags(bad.since, bad.by, bad.args, bad.filters); err == nil {
			t.Errorf("parseCostFlags(%+v) expected error", bad)
		}
	}
}

type fakeCostReporter struct {
	got    core.CostQuery
	report *core.CostReport
	err    error
}

func (f *fakeCostReporter) SandboxCost(_ context.Context, q core.CostQuery) (*core.CostReport, error) {
	f.got = q
	if f.err != nil {
		return nil, f.err
	}
	r := *f.report
	r.Since = q.Since
	r.GroupBy = q.GroupBy
	r.Filter = q.Filter
	return &r, nil
}

func sp(s string) *string { return &s }

func TestRunCostTextAndJSON(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 30, 0, 0, time.UTC)
	rep := &fakeCostReporter{report: &core.CostReport{
		App:      "modalbox",
		AppFound: true,
		Groups: []core.CostGroup{
			{Tags: map[string]*string{core.TagBox: sp("render")}, Cost: "3.2", CostByResource: map[string]string{"A10G": "3.0", "CPU": "0.2"}},
			{Tags: map[string]*string{core.TagBox: sp("gone")}, Cost: "0.5"},
			{Tags: map[string]*string{core.TagBox: nil}, Cost: "0.001"},
		},
		Total: "3.701000",
	}}
	boxes := []*types.Box{
		{Name: "render", Profile: types.ProfileGPU, GPU: "L4,A10G", Status: types.StatusRunning, LastActiveAt: now.Add(-time.Hour)},
		{Name: "dev1", Profile: types.ProfileDev, Status: types.StatusPaused},
	}
	opts, _ := parseCostFlags("24h", "box", nil, nil)

	var out bytes.Buffer
	if err := runCost(context.Background(), rep, boxes, opts, now, false, &out); err != nil {
		t.Fatalf("runCost error = %v", err)
	}
	if !rep.got.Since.Equal(time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)) || len(rep.got.GroupBy) != 1 || rep.got.GroupBy[0] != core.TagBox {
		t.Fatalf("query = %+v", rep.got)
	}
	text := out.String()
	for _, want := range []string{
		`Billed by Modal for app "modalbox" since 2026-12-12 10:00 UTC (per box)`,
		"BOX", "BILLED", "render", "$3.20", "A10G $3.00, CPU $0.20",
		"gone (not in local state)", "(untagged)", "<$0.01", "TOTAL", "$3.70",
		"Running now (estimate from list prices, not billed)",
		"<=$0.99/hr", "Est. total: up to ~$0.99/hr",
		"persistent (sx-) boxes",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("cost output missing %q\n%s", want, text)
		}
	}
	if strings.Contains(text, "dev1") {
		t.Errorf("paused box must not appear in running estimates\n%s", text)
	}

	out.Reset()
	if err := runCost(context.Background(), rep, boxes, opts, now, true, &out); err != nil {
		t.Fatalf("runCost json error = %v", err)
	}
	var decoded struct {
		Billed struct {
			Total  string `json:"total_usd"`
			Groups []struct {
				Tags map[string]*string `json:"tags"`
				Cost string             `json:"cost_usd"`
			} `json:"groups"`
		} `json:"billed"`
		Estimates struct {
			Note  string `json:"note"`
			Boxes []struct {
				Name       string  `json:"name"`
				Rate       float64 `json:"rate_usd_per_hour"`
				UpperBound bool    `json:"upper_bound"`
			} `json:"boxes"`
		} `json:"estimates"`
		Notes []string `json:"notes"`
	}
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("decode json: %v\n%s", err, out.String())
	}
	if decoded.Billed.Total != "3.701000" || len(decoded.Billed.Groups) != 3 || decoded.Billed.Groups[2].Tags[core.TagBox] != nil {
		t.Fatalf("json billed = %+v", decoded.Billed)
	}
	if len(decoded.Estimates.Boxes) != 1 || !decoded.Estimates.Boxes[0].UpperBound || decoded.Estimates.Boxes[0].Rate != 0.99 || !strings.Contains(decoded.Estimates.Note, "not amounts billed") {
		t.Fatalf("json estimates = %+v", decoded.Estimates)
	}

	rep.err = errors.New("boom")
	if err := runCost(context.Background(), rep, boxes, opts, now, false, &out); err == nil {
		t.Fatalf("expected reporter error")
	}
}

func TestRunCostByTagAndMissingApp(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 30, 0, 0, time.UTC)
	rep := &fakeCostReporter{report: &core.CostReport{App: "modalbox", AppFound: false, Groups: []core.CostGroup{}, Total: "0.000000"}}
	opts, _ := parseCostFlags("2h", "tag", []string{"team"}, []string{"run=r9"})
	var out bytes.Buffer
	if err := runCost(context.Background(), rep, nil, opts, now, false, &out); err != nil {
		t.Fatalf("runCost error = %v", err)
	}
	if rep.got.GroupBy[0] != "team" || rep.got.Filter["run"] != "r9" {
		t.Fatalf("query = %+v", rep.got)
	}
	text := out.String()
	for _, want := range []string{"(grouped by team)", "Only sandboxes tagged run=r9", "Nothing billed in this window.", "does not exist in this environment yet", "No boxes are running now"} {
		if !strings.Contains(text, want) {
			t.Errorf("output missing %q\n%s", want, text)
		}
	}
}

type fakeInventory struct {
	sandboxes []core.ManagedSandbox
	warnings  []string
	failIDs   map[string]bool

	mu         sync.Mutex
	terminated []string
}

func (f *fakeInventory) ListManagedSandboxes(context.Context) (*core.SandboxListing, error) {
	return &core.SandboxListing{Sandboxes: f.sandboxes, Warnings: f.warnings}, nil
}

func (f *fakeInventory) TerminateSandbox(_ context.Context, id string) error {
	if f.failIDs[id] {
		return errors.New("modal said no")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.terminated = append(f.terminated, id)
	return nil
}

func tagged(id, box, host string, created time.Time) core.ManagedSandbox {
	return core.ManagedSandbox{SandboxID: id, Tags: map[string]string{
		core.TagMarker:  core.TagMarkerValue,
		core.TagBox:     box,
		core.TagHost:    host,
		core.TagCreated: strconv.FormatInt(created.Unix(), 10),
		core.TagGPU:     "L4,A10G",
	}}
}

func newReapStore(t *testing.T, boxes ...*types.Box) *store.SQLiteStore {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for _, b := range boxes {
		if err := st.CreateBox(context.Background(), b); err != nil {
			t.Fatalf("CreateBox: %v", err)
		}
	}
	return st
}

func TestRunReapListsWithoutTerminating(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	st := newReapStore(t, &types.Box{Name: "web", SandboxID: "sb-web", Profile: types.ProfileLite, Runtime: types.RuntimeGVisor, Status: types.StatusRunning})
	inv := &fakeInventory{sandboxes: []core.ManagedSandbox{
		tagged("sb-web", "web", "mac", now.Add(-time.Hour)),
		tagged("sb-orphan", "render", "mac", now.Add(-2*time.Hour)),
		tagged("sb-laptop", "other", "laptop", now.Add(-2*time.Hour)),
		tagged("sb-new", "creating", "mac", now.Add(-time.Minute)),
	}, warnings: []string{"V1 listing failed"}}
	opts := reapOptions{OlderThan: core.DefaultReapMinAge, LocalHost: "mac"}
	var out, errOut bytes.Buffer
	if err := runReap(context.Background(), inv, st, "modalbox", opts, now, false, &out, &errOut); err != nil {
		t.Fatalf("runReap error = %v", err)
	}
	if len(inv.terminated) != 0 {
		t.Fatalf("dry run terminated %v", inv.terminated)
	}
	text := out.String()
	for _, want := range []string{
		`Live modalbox sandboxes in app "modalbox": 4 (1 used by local boxes, 1 younger than 5m0s not shown)`,
		"SANDBOX", "WITH --yes", "sb-orphan", "render", "2h", "L4,A10G", "mac (this host)", "terminate",
		"sb-laptop", "keep: created on another host",
		`no box named "render"`, `created on host "laptop"`,
		"Nothing was terminated. Run `modalbox reap --yes` to terminate the 1 marked \"terminate\".",
		"Warning: V1 listing failed",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("reap output missing %q\n%s", want, text)
		}
	}
	if strings.Contains(text, "sb-web") || strings.Contains(text, "sb-new") {
		t.Errorf("referenced or young sandboxes must not be listed\n%s", text)
	}
}

func TestRunReapYesTerminatesOnlyTerminable(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	st := newReapStore(t)
	inv := &fakeInventory{
		sandboxes: []core.ManagedSandbox{
			tagged("sb-a", "a", "mac", now.Add(-2*time.Hour)),
			tagged("sb-b", "b", "mac", now.Add(-3*time.Hour)),
			tagged("sb-laptop", "c", "laptop", now.Add(-2*time.Hour)),
		},
		failIDs: map[string]bool{"sb-b": true},
	}
	opts := reapOptions{OlderThan: core.DefaultReapMinAge, LocalHost: "mac", Yes: true}
	var out, errOut bytes.Buffer
	err := runReap(context.Background(), inv, st, "modalbox", opts, now, true, &out, &errOut)
	if err == nil {
		t.Fatalf("expected error for the failed terminate")
	}
	if len(inv.terminated) != 1 || inv.terminated[0] != "sb-a" {
		t.Fatalf("terminated = %v, want [sb-a]", inv.terminated)
	}
	var decoded struct {
		DryRun     bool `json:"dry_run"`
		Terminated []struct {
			SandboxID string `json:"sandbox_id"`
		} `json:"terminated"`
		Failed []struct {
			SandboxID string `json:"sandbox_id"`
			Error     string `json:"error"`
		} `json:"failed"`
		Plan struct {
			Orphans []struct {
				SandboxID  string `json:"sandbox_id"`
				Terminable bool   `json:"terminable"`
				Reason     string `json:"reason"`
			} `json:"orphans"`
		} `json:"plan"`
	}
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("decode: %v\n%s", err, out.String())
	}
	if decoded.DryRun || len(decoded.Terminated) != 1 || len(decoded.Failed) != 1 || decoded.Failed[0].SandboxID != "sb-b" || len(decoded.Plan.Orphans) != 3 {
		t.Fatalf("json = %+v", decoded)
	}

	// --all-hosts includes the other host's sandbox.
	inv.terminated = nil
	inv.failIDs = nil
	opts.AllHosts = true
	out.Reset()
	if err := runReap(context.Background(), inv, st, "modalbox", opts, now, false, &out, &errOut); err != nil {
		t.Fatalf("runReap --all-hosts error = %v", err)
	}
	if len(inv.terminated) != 3 {
		t.Fatalf("--all-hosts terminated = %v", inv.terminated)
	}
	if !strings.Contains(out.String(), "Terminated 3 sandbox(es).") {
		t.Fatalf("output:\n%s", out.String())
	}
}

// raceStore returns stale boxes on the first ListBoxes call, as if a box
// started referring to a sandbox between listing and terminating.
type raceStore struct {
	types.Store
	calls atomic.Int32
}

func (r *raceStore) ListBoxes(ctx context.Context) ([]*types.Box, error) {
	if r.calls.Add(1) == 1 {
		return nil, nil
	}
	return r.Store.ListBoxes(ctx)
}

func TestRunReapSkipsSandboxThatBecameReferenced(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	st := newReapStore(t, &types.Box{Name: "late", SandboxID: "sb-late", Profile: types.ProfileGPU, Runtime: types.RuntimeGVisor, GPU: "L4", Status: types.StatusRunning})
	inv := &fakeInventory{sandboxes: []core.ManagedSandbox{tagged("sb-late", "late", "mac", now.Add(-time.Hour))}}
	opts := reapOptions{OlderThan: core.DefaultReapMinAge, LocalHost: "mac", Yes: true}
	var out, errOut bytes.Buffer
	if err := runReap(context.Background(), inv, &raceStore{Store: st}, "modalbox", opts, now, false, &out, &errOut); err != nil {
		t.Fatalf("runReap error = %v", err)
	}
	if len(inv.terminated) != 0 {
		t.Fatalf("terminated %v, want none", inv.terminated)
	}
	if !strings.Contains(out.String(), `skipped sb-late: box "late" now refers to it`) {
		t.Fatalf("output:\n%s", out.String())
	}
}

func TestRenderBoxListGPUListAndTags(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	cfg := &types.Config{ProxyAddr: types.DefaultProxyAddr}
	boxes := []*types.Box{
		{Name: "render", SandboxID: "sb-1", Profile: types.ProfileGPU, GPU: "L4,A10G,A100", AuthToken: "secret-render-token", Status: types.StatusRunning, LastActiveAt: now.Add(-5 * time.Minute), Tags: map[string]string{"team": "vfx", "run": "r1"}},
		{Name: "bake", SandboxID: "sb-2", Profile: types.ProfileGPU, GPU: "L4,A10G", GPUGranted: "A10G", Status: types.StatusRunning, LastActiveAt: now.Add(-5 * time.Minute)},
		{Name: "solo", SandboxID: "sb-3", Profile: types.ProfileGPU, GPU: "T4", Status: types.StatusPaused},
	}
	var buf bytes.Buffer
	if err := renderBoxList(&buf, boxes, cfg, false, now); err != nil {
		t.Fatal(err)
	}
	text := buf.String()
	for _, want := range []string{
		"TAGS", "run=r1,team=vfx", "L4,A10G,A100", "<=$2.19/hr (up 5m)", "A10G (of L4,A10G)", "~$0.99/hr (up 5m)", "T4",
		"est. up to ~$3.18/hr (1 with a GPU preference list where the billed type is not certain",
		"see 'modalbox cost' for what Modal billed",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("ls output missing %q\n%s", want, text)
		}
	}

	// No tags anywhere: no TAGS column, table unchanged.
	buf.Reset()
	if err := renderBoxList(&buf, boxes[1:], cfg, false, now); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "TAGS") {
		t.Errorf("TAGS column shown without tags\n%s", buf.String())
	}

	buf.Reset()
	if err := renderBoxList(&buf, boxes, cfg, true, now); err != nil {
		t.Fatal(err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded[0]["gpu"] != "L4,A10G,A100" || decoded[1]["gpu_granted"] != "A10G" || decoded[0]["tags"].(map[string]any)["team"] != "vfx" {
		t.Fatalf("ls json = %v", decoded)
	}
	for _, key := range []string{"name", "sandbox_id", "profile", "runtime", "gpu", "status", "tunnel_url", "services", "created_at", "last_active_at"} {
		if _, ok := decoded[0][key]; !ok {
			t.Errorf("ls json lost field %q", key)
		}
	}
	if _, leaked := decoded[0]["auth_token"]; leaked {
		t.Errorf("ls json must not expose auth_token: %v", decoded[0])
	}
	if strings.Contains(buf.String(), "secret-render-token") {
		t.Errorf("ls json leaked plaintext auth token:\n%s", buf.String())
	}
}

func TestRenderBoxStatusGPUListAndTags(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	cfg := &types.Config{ProxyAddr: types.DefaultProxyAddr}
	box := &types.Box{Name: "render", SandboxID: "sb-1", Profile: types.ProfileGPU, Runtime: types.RuntimeGVisor, GPU: "L4,A10G", Status: types.StatusRunning, LastActiveAt: now, Tags: map[string]string{"team": "vfx"}}
	var buf bytes.Buffer
	if err := renderBoxStatus(&buf, box, nil, cfg, false, now); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"preference L4 > A10G (granted type unknown; estimates are an upper bound)", "Est. Rate:    <=$0.99/hr", "list-price estimate, not billed", "Tags:         team=vfx"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("status output missing %q\n%s", want, buf.String())
		}
	}
	box.GPUGranted = "L4"
	buf.Reset()
	_ = renderBoxStatus(&buf, box, nil, cfg, false, now)
	if !strings.Contains(buf.String(), "L4 (granted; preference L4 > A10G)") {
		t.Errorf("status output:\n%s", buf.String())
	}
}
