package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	modal "github.com/modal-labs/modal-client/go"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// fakeInventoryBackend adds the optional list/stats capabilities to fakeBackend.
type fakeInventoryBackend struct {
	*fakeBackend
	listed     []ManagedSandbox
	listTags   map[string]string
	listApp    string
	listErr    error
	groups     []CostGroup
	appMissing bool
	statsQuery CostQuery
	statsApp   string
	statsErr   error
}

func (b *fakeInventoryBackend) ListSandboxes(_ context.Context, appName string, tags map[string]string) (*SandboxListing, error) {
	b.listApp = appName
	b.listTags = tags
	if b.listErr != nil {
		return nil, b.listErr
	}
	return &SandboxListing{Sandboxes: b.listed}, nil
}

func (b *fakeInventoryBackend) SandboxStats(_ context.Context, appName string, q CostQuery) ([]CostGroup, bool, error) {
	b.statsApp = appName
	b.statsQuery = q
	if b.appMissing {
		return nil, false, nil
	}
	return b.groups, true, b.statsErr
}

// taggedFakeSandbox lets TerminateSandbox verify tags.
type taggedFakeSandbox struct {
	*fakeSandbox
	tags map[string]string
}

func (s *taggedFakeSandbox) GetTags(context.Context) (map[string]string, error) { return s.tags, nil }

type taggedBackend struct {
	*fakeBackend
	tags map[string]map[string]string
}

func (b *taggedBackend) GetSandbox(ctx context.Context, id string) (sandboxHandle, error) {
	h, err := b.fakeBackend.GetSandbox(ctx, id)
	if err != nil {
		return nil, err
	}
	return &taggedFakeSandbox{fakeSandbox: h.(*fakeSandbox), tags: b.tags[id]}, nil
}

func strPtr(s string) *string { return &s }

func TestCostWindowStart(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 30, 0, 0, time.UTC)
	cases := []struct {
		d    time.Duration
		want time.Time
	}{
		{24 * time.Hour, time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)},
		{30 * time.Minute, time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)},
		{10 * time.Minute, time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)},
		{MaxCostWindow, time.Date(2026, 12, 6, 11, 0, 0, 0, time.UTC)},
	}
	for _, c := range cases {
		got, err := CostWindowStart(c.d, now)
		if err != nil || !got.Equal(c.want) {
			t.Errorf("CostWindowStart(%s) = %v, %v; want %v", c.d, got, err, c.want)
		}
		if now.Sub(got) > MaxCostWindow {
			t.Errorf("CostWindowStart(%s) exceeds max window", c.d)
		}
	}
	onHour := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	if got, _ := CostWindowStart(MaxCostWindow, onHour); !got.Equal(onHour.Add(-MaxCostWindow)) {
		t.Errorf("CostWindowStart(7d on the hour) = %v", got)
	}
	for _, d := range []time.Duration{0, -time.Hour, MaxCostWindow + time.Second} {
		if _, err := CostWindowStart(d, now); !errors.Is(err, types.ErrInvalidConfig) {
			t.Errorf("CostWindowStart(%s) error = %v", d, err)
		}
	}
}

func TestSandboxCostSortsTotalsAndPassesQuery(t *testing.T) {
	ctx := context.Background()
	fb := &fakeInventoryBackend{fakeBackend: newFakeBackend()}
	fb.groups = []CostGroup{
		{Tags: map[string]*string{TagBox: nil}, Cost: "0.004"},
		{Tags: map[string]*string{TagBox: strPtr("train")}, Cost: "3.215", CostByResource: map[string]string{"A10G": "3.0", "CPU": "0.2", "Memory": "0.015"}},
		{Tags: map[string]*string{TagBox: strPtr("web")}, Cost: "0.1"},
	}
	client, err := NewModalClient(&types.Config{AppName: "boxes"}, WithDisableFileLock(), withBackend(fb))
	if err != nil {
		t.Fatal(err)
	}
	since := time.Now().UTC().Add(-90 * time.Minute)
	rep, err := client.SandboxCost(ctx, CostQuery{Since: since, GroupBy: []string{TagBox}, Filter: map[string]string{"team": "vfx"}})
	if err != nil {
		t.Fatalf("SandboxCost error = %v", err)
	}
	if fb.statsApp != "boxes" || !fb.statsQuery.Since.Equal(since.Truncate(time.Hour)) ||
		!reflect.DeepEqual(fb.statsQuery.GroupBy, []string{TagBox}) || fb.statsQuery.Filter["team"] != "vfx" {
		t.Fatalf("stats query = app %q %+v", fb.statsApp, fb.statsQuery)
	}
	if rep.Total != "3.319000" || !rep.AppFound {
		t.Fatalf("total = %q found=%v", rep.Total, rep.AppFound)
	}
	if *rep.Groups[0].Tags[TagBox] != "train" || *rep.Groups[1].Tags[TagBox] != "web" || rep.Groups[2].Tags[TagBox] != nil {
		t.Fatalf("groups not sorted by cost: %+v", rep.Groups)
	}

	fb.appMissing = true
	rep, err = client.SandboxCost(ctx, CostQuery{Since: since})
	if err != nil || rep.AppFound || rep.Total != "0.000000" || rep.Groups == nil || len(rep.Groups) != 0 {
		t.Fatalf("missing app report = %+v err=%v", rep, err)
	}

	if _, err := client.SandboxCost(ctx, CostQuery{}); !errors.Is(err, types.ErrInvalidConfig) {
		t.Fatalf("zero Since error = %v", err)
	}
	if _, err := client.SandboxCost(ctx, CostQuery{Since: time.Now().Add(time.Hour)}); !errors.Is(err, types.ErrInvalidConfig) {
		t.Fatalf("future Since error = %v", err)
	}
	if _, err := client.SandboxCost(ctx, CostQuery{Since: time.Now().Add(-9 * 24 * time.Hour)}); !errors.Is(err, types.ErrInvalidConfig) {
		t.Fatalf("9-day Since error = %v", err)
	}

	fb.appMissing = false
	fb.groups = []CostGroup{{Cost: "abc"}}
	if _, err := client.SandboxCost(ctx, CostQuery{Since: since}); err == nil {
		t.Fatalf("expected error for unparsable cost")
	}
}

func TestSandboxCostWithoutStatsBackend(t *testing.T) {
	client, _ := NewModalClient(nil, WithDisableFileLock(), withBackend(newFakeBackend()))
	if _, err := client.SandboxCost(context.Background(), CostQuery{Since: time.Now().Add(-time.Hour)}); err == nil {
		t.Fatalf("expected error when backend has no stats support")
	}
	if _, err := client.ListManagedSandboxes(context.Background()); err == nil {
		t.Fatalf("expected error when backend has no list support")
	}
}

func TestFormatUSD(t *testing.T) {
	cases := map[string]string{"": "$0.00", "0": "$0.00", "0.004": "<$0.01", "0.005": "$0.01", "1.234": "$1.23", "12.5": "$12.50", "bogus": "bogus"}
	for in, want := range cases {
		if got := FormatUSD(in); got != want {
			t.Errorf("FormatUSD(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestListManagedSandboxesFiltersByMarker(t *testing.T) {
	fb := &fakeInventoryBackend{fakeBackend: newFakeBackend(), listed: []ManagedSandbox{{SandboxID: "sb-1"}}}
	client, _ := NewModalClient(nil, WithDisableFileLock(), withBackend(fb))
	got, err := client.ListManagedSandboxes(context.Background())
	if err != nil || len(got.Sandboxes) != 1 {
		t.Fatalf("ListManagedSandboxes = %v, %v", got, err)
	}
	if fb.listApp != types.DefaultAppName || !reflect.DeepEqual(fb.listTags, map[string]string{TagMarker: TagMarkerValue}) {
		t.Fatalf("list called with app %q tags %v", fb.listApp, fb.listTags)
	}
}

func TestTerminateSandboxChecksMarkerAndToleratesMissing(t *testing.T) {
	ctx := context.Background()
	base := newFakeBackend()
	base.sandboxes["sb-ours"] = &fakeSandbox{id: "sb-ours"}
	base.sandboxes["sb-other"] = &fakeSandbox{id: "sb-other"}
	tb := &taggedBackend{fakeBackend: base, tags: map[string]map[string]string{
		"sb-ours":  {TagMarker: TagMarkerValue, TagBox: "x"},
		"sb-other": {"team": "someone-else"},
	}}
	client, _ := NewModalClient(nil, WithDisableFileLock(), withBackend(tb))

	if err := client.TerminateSandbox(ctx, "sb-ours"); err != nil {
		t.Fatalf("TerminateSandbox(ours) error = %v", err)
	}
	if base.sandboxes["sb-ours"].termCalls.Load() != 1 {
		t.Fatalf("expected sb-ours terminated")
	}
	err := client.TerminateSandbox(ctx, "sb-other")
	if err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("TerminateSandbox(other) error = %v, want refusal", err)
	}
	if base.sandboxes["sb-other"].termCalls.Load() != 0 {
		t.Fatalf("sb-other must not be terminated")
	}
	if err := client.TerminateSandbox(ctx, "sb-gone"); err != nil {
		t.Fatalf("TerminateSandbox(missing) error = %v, want nil", err)
	}
	if err := client.TerminateSandbox(ctx, " "); !errors.Is(err, types.ErrInvalidConfig) {
		t.Fatalf("TerminateSandbox(empty) error = %v", err)
	}
}

func managed(id, box, host string, created time.Time, extra ...string) ManagedSandbox {
	tags := map[string]string{TagMarker: TagMarkerValue}
	if box != "" {
		tags[TagBox] = box
	}
	if host != "" {
		tags[TagHost] = host
	}
	if !created.IsZero() {
		tags[TagCreated] = strconv.FormatInt(created.Unix(), 10)
	}
	for i := 0; i+1 < len(extra); i += 2 {
		tags[extra[i]] = extra[i+1]
	}
	return ManagedSandbox{SandboxID: id, Tags: tags}
}

func TestPlanReap(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	old := now.Add(-3 * time.Hour)
	boxes := []*types.Box{
		{Name: "train", SandboxID: "sb-train-new", Status: types.StatusRunning},
		{Name: "paused-gpu", SandboxID: "sb-paused", Status: types.StatusPaused},
		{Name: "web", SandboxID: "sb-web", Status: types.StatusRunning},
	}
	sandboxes := []ManagedSandbox{
		managed("sb-web", "web", "here", old),                            // referenced, fine
		managed("sb-paused", "paused-gpu", "here", old, TagGPU, "L4"),    // referenced but local says paused
		managed("sb-train-old", "train", "here", old, TagGPU, "L4,A10G"), // stale for existing box
		managed("sb-gone", "deleted", "here", now.Add(-2*time.Hour)),     // no local box
		managed("sb-elsewhere", "laptop-box", "laptop", old),             // other host
		managed("sb-young", "creating", "here", now.Add(-time.Minute)),   // too young
		managed("sb-nobox", "", "here", old),                             // no box tag
		managed("sb-noage", "mystery", "here", time.Time{}),              // unknown age
		{SandboxID: "sb-tagerr", TagsError: "rpc unavailable"},           // unreadable tags
	}
	plan := PlanReap(sandboxes, boxes, ReapOptions{Now: now, OlderThan: 5 * time.Minute, LocalHost: "here"})

	if plan.Listed != 9 || plan.Referenced != 2 || plan.TooYoung != 1 {
		t.Fatalf("counts = listed %d referenced %d young %d", plan.Listed, plan.Referenced, plan.TooYoung)
	}
	if len(plan.Mismatches) != 1 || plan.Mismatches[0].SandboxID != "sb-paused" || plan.Mismatches[0].Kind != ReapStateMismatch || plan.Mismatches[0].Terminable {
		t.Fatalf("mismatches = %+v", plan.Mismatches)
	}
	byID := map[string]ReapCandidate{}
	for _, c := range plan.Orphans {
		byID[c.SandboxID] = c
	}
	if len(byID) != 6 {
		t.Fatalf("orphans = %+v", plan.Orphans)
	}
	expect := []struct {
		id         string
		kind       string
		terminable bool
		reason     string
	}{
		{"sb-train-old", ReapStaleSandbox, true, `local box "train" uses sandbox sb-train-new`},
		{"sb-gone", ReapNoLocalBox, true, `no box named "deleted"`},
		{"sb-elsewhere", ReapNoLocalBox, false, `created on host "laptop"`},
		{"sb-nobox", ReapNoBoxTag, true, "no box name tag"},
		{"sb-noage", ReapNoLocalBox, false, ""},
		{"sb-tagerr", ReapNoBoxTag, false, "could not be read"},
	}
	for _, e := range expect {
		c, ok := byID[e.id]
		if !ok {
			t.Errorf("%s missing from orphans", e.id)
			continue
		}
		if c.Kind != e.kind || c.Terminable != e.terminable || !strings.Contains(c.Reason, e.reason) {
			t.Errorf("%s = kind %s terminable %v reason %q not-term %q", e.id, c.Kind, c.Terminable, c.Reason, c.NotTerminableReason)
		}
		if !c.Terminable && c.NotTerminableReason == "" {
			t.Errorf("%s: missing NotTerminableReason", e.id)
		}
	}
	if c := byID["sb-train-old"]; c.GPU != "L4,A10G" || c.AgeSecs == nil || *c.AgeSecs != int64(3*time.Hour/time.Second) {
		t.Errorf("sb-train-old details = %+v", c)
	}
	// Oldest first; unknown age last.
	if plan.Orphans[len(plan.Orphans)-1].AgeSecs != nil {
		t.Errorf("unknown-age candidates should sort last: %+v", plan.Orphans)
	}

	// --all-hosts and --older-than 0 widen what --yes may terminate.
	wide := PlanReap(sandboxes, boxes, ReapOptions{Now: now, LocalHost: "here", AllHosts: true})
	terminable := map[string]bool{}
	for _, c := range wide.Orphans {
		terminable[c.SandboxID] = c.Terminable
	}
	if !terminable["sb-elsewhere"] || !terminable["sb-noage"] || !terminable["sb-young"] || terminable["sb-tagerr"] {
		t.Fatalf("wide terminable = %v", terminable)
	}
	if wide.TooYoung != 0 {
		t.Fatalf("OlderThan 0 must not hide young sandboxes")
	}
}

// The real SDK error type must be what isNotFoundError recognises, so a
// sandbox that vanished between list and terminate is not reported as a failure.
// Only an error from before the request says for sure that the sandbox runs on.
func TestTerminateSandboxSaysWhetherItMayHaveEnded(t *testing.T) {
	failure := errors.New("connection lost")
	for name, sb := range map[string]*failingSandbox{
		"reading tags": {tagsErr: failure},
		"terminating":  {terminateErr: failure},
	} {
		client, err := NewModalClient(&types.Config{}, WithDisableFileLock(), withBackend(&failingBackend{newFakeBackend(), sb}))
		if err != nil {
			t.Fatal(err)
		}
		err = client.TerminateSandbox(context.Background(), "sb-x")
		if !errors.Is(err, failure) || errors.Is(err, ErrEndUnknown) != (sb.terminateErr != nil) {
			t.Errorf("%s: error = %v, ErrEndUnknown %v", name, err, errors.Is(err, ErrEndUnknown))
		}
		if strings.Contains(err.Error(), ErrEndUnknown.Error()) {
			t.Errorf("%s: the mark changed the text: %v", name, err)
		}
	}
}

type failingSandbox struct {
	fakeSandbox
	tagsErr, terminateErr error
}

func (s *failingSandbox) GetTags(context.Context) (map[string]string, error) {
	return map[string]string{TagMarker: TagMarkerValue}, s.tagsErr
}

func (s *failingSandbox) Terminate(context.Context, bool) (int, error) { return 0, s.terminateErr }

type failingBackend struct {
	*fakeBackend
	sb *failingSandbox
}

func (b *failingBackend) GetSandbox(context.Context, string) (sandboxHandle, error) { return b.sb, nil }

func TestTerminateSandboxNotFoundFromGetTags(t *testing.T) {
	base := newFakeBackend()
	base.sandboxes["sb-x"] = &fakeSandbox{id: "sb-x"}
	nb := &notFoundTagsBackend{fakeBackend: base}
	client, _ := NewModalClient(nil, WithDisableFileLock(), withBackend(nb))
	if err := client.TerminateSandbox(context.Background(), "sb-x"); err != nil {
		t.Fatalf("TerminateSandbox error = %v, want nil", err)
	}
}

type notFoundTagsSandbox struct{ *fakeSandbox }

func (notFoundTagsSandbox) GetTags(context.Context) (map[string]string, error) {
	return nil, modal.NotFoundError{Exception: "gone"}
}

type notFoundTagsBackend struct{ *fakeBackend }

func (b *notFoundTagsBackend) GetSandbox(ctx context.Context, id string) (sandboxHandle, error) {
	h, err := b.fakeBackend.GetSandbox(ctx, id)
	if err != nil {
		return nil, err
	}
	return notFoundTagsSandbox{h.(*fakeSandbox)}, nil
}

// newSandboxV1ProfileClient must leave MODAL_SANDBOX_V2 as it found it. A
// single loopback server URL keeps client construction offline (the SDK only
// dials eagerly when the URL lists fallbacks).
func TestNewSandboxV1ProfileClientRestoresEnv(t *testing.T) {
	t.Setenv("MODAL_CONFIG_PATH", filepath.Join(t.TempDir(), "absent.toml"))
	t.Setenv("MODAL_SERVER_URL", "http://127.0.0.1:1")
	params := modal.ClientParams{TokenID: "ak-test", TokenSecret: "as-test"}

	t.Setenv("MODAL_SANDBOX_V2", "1")
	c, err := newSandboxV1ProfileClient(context.Background(), params)
	if err != nil {
		t.Fatalf("newSandboxV1ProfileClient error = %v", err)
	}
	c.Close()
	if got := os.Getenv("MODAL_SANDBOX_V2"); got != "1" {
		t.Fatalf("MODAL_SANDBOX_V2 = %q after call, want restored \"1\"", got)
	}

	if err := os.Unsetenv("MODAL_SANDBOX_V2"); err != nil {
		t.Fatal(err)
	}
	c, err = newSandboxV1ProfileClient(context.Background(), params)
	if err != nil {
		t.Fatalf("newSandboxV1ProfileClient error = %v", err)
	}
	c.Close()
	if _, set := os.LookupEnv("MODAL_SANDBOX_V2"); set {
		t.Fatalf("MODAL_SANDBOX_V2 left set after call")
	}
}
