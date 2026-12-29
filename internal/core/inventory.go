package core

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	modal "github.com/modal-labs/modal-client/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// MaxCostWindow is the longest range Modal's sandbox stats accept
// (AppSandboxesManager.Stats in Modal Go SDK v0.12.1: "The maximum time range
// is 7 days").
const MaxCostWindow = 7 * 24 * time.Hour

// CostQuery selects billed sandbox cost from Modal.
type CostQuery struct {
	// Since is the start of the range. Modal wants a UTC hour boundary, so it
	// is truncated down to the hour (see CostWindowStart).
	Since time.Time
	// GroupBy lists tag keys to group by. Empty means one group for the app.
	GroupBy []string
	// Filter keeps only sandboxes that carry all of these tags.
	Filter map[string]string
}

// CostGroup is one group of Modal's sandbox stats. Amounts are USD decimal
// strings exactly as Modal returns them.
type CostGroup struct {
	// Tags holds the value of each GroupBy key; nil where the sandboxes did
	// not have that tag.
	Tags           map[string]*string `json:"tags"`
	Cost           string             `json:"cost_usd"`
	CostByResource map[string]string  `json:"cost_by_resource_usd,omitempty"`
}

// CostReport is the result of a CostQuery.
type CostReport struct {
	App     string            `json:"app"`
	Since   time.Time         `json:"since"`
	Until   time.Time         `json:"until"`
	GroupBy []string          `json:"group_by,omitempty"`
	Filter  map[string]string `json:"filter,omitempty"`
	// AppFound is false when the Modal app does not exist yet; Groups is
	// then empty and the total is zero.
	AppFound bool        `json:"app_found"`
	Groups   []CostGroup `json:"groups"`
	Total    string      `json:"total_usd"`
}

// CostReporter reports billed sandbox cost. *ModalClient implements it.
type CostReporter interface {
	SandboxCost(ctx context.Context, q CostQuery) (*CostReport, error)
}

// ManagedSandbox is a live sandbox in the modalbox app that carries TagMarker.
type ManagedSandbox struct {
	SandboxID string            `json:"sandbox_id"`
	Tags      map[string]string `json:"tags,omitempty"`
	// TagsError is set when the sandbox's tags could not be read.
	TagsError string `json:"tags_error,omitempty"`
}

// BoxName returns the TagBox value.
func (m ManagedSandbox) BoxName() string { return m.Tags[TagBox] }

// Host returns the TagHost value.
func (m ManagedSandbox) Host() string { return m.Tags[TagHost] }

// GPU returns the TagGPU value.
func (m ManagedSandbox) GPU() string { return m.Tags[TagGPU] }

// CreatedAt parses TagCreated.
func (m ManagedSandbox) CreatedAt() (time.Time, bool) {
	raw := strings.TrimSpace(m.Tags[TagCreated])
	if raw == "" {
		return time.Time{}, false
	}
	secs, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || secs <= 0 {
		return time.Time{}, false
	}
	return time.Unix(secs, 0).UTC(), true
}

// SandboxListing is the result of listing modalbox-tagged sandboxes.
type SandboxListing struct {
	Sandboxes []ManagedSandbox `json:"sandboxes"`
	// Warnings describe parts of the listing that may be incomplete.
	Warnings []string `json:"warnings,omitempty"`
}

// SandboxInventory lists and terminates modalbox-tagged sandboxes.
// *ModalClient implements it.
type SandboxInventory interface {
	ListManagedSandboxes(ctx context.Context) (*SandboxListing, error)
	TerminateSandbox(ctx context.Context, sandboxID string) error
}

var (
	_ CostReporter     = (*ModalClient)(nil)
	_ SandboxInventory = (*ModalClient)(nil)
)

// Optional backend capabilities, kept out of sandboxBackend so test fakes
// that predate them keep compiling.
type sandboxListerBackend interface {
	ListSandboxes(ctx context.Context, appName string, tags map[string]string) (*SandboxListing, error)
}

type sandboxStatsBackend interface {
	SandboxStats(ctx context.Context, appName string, q CostQuery) ([]CostGroup, bool, error)
}

type sandboxTagReader interface {
	GetTags(ctx context.Context) (map[string]string, error)
}

// CostWindowStart returns the start of a cost window that covers the last d
// before now: now-d truncated down to a UTC hour boundary, as Modal requires,
// moved forward an hour if truncation would exceed MaxCostWindow.
func CostWindowStart(d time.Duration, now time.Time) (time.Time, error) {
	if d <= 0 {
		return time.Time{}, fmt.Errorf("%w: cost window must be positive (got %s)", types.ErrInvalidConfig, d)
	}
	if d > MaxCostWindow {
		return time.Time{}, fmt.Errorf("%w: cost window %s is longer than Modal's maximum of 7 days (168h)", types.ErrInvalidConfig, d)
	}
	now = now.UTC()
	since := now.Add(-d).Truncate(time.Hour)
	if now.Sub(since) > MaxCostWindow {
		since = since.Add(time.Hour)
	}
	return since, nil
}

func (c *ModalClient) appName() string {
	if c.cfg != nil && c.cfg.AppName != "" {
		return c.cfg.AppName
	}
	return types.DefaultAppName
}

// SandboxCost returns Modal's billed sandbox cost for the modalbox app.
func (c *ModalClient) SandboxCost(ctx context.Context, q CostQuery) (*CostReport, error) {
	if q.Since.IsZero() {
		return nil, fmt.Errorf("%w: cost query needs a start time", types.ErrInvalidConfig)
	}
	now := time.Now().UTC()
	since := q.Since.UTC().Truncate(time.Hour)
	if !since.Before(now) {
		return nil, fmt.Errorf("%w: cost window start %s is not in the past", types.ErrInvalidConfig, since.Format(time.RFC3339))
	}
	if now.Sub(since) > MaxCostWindow+time.Hour {
		return nil, fmt.Errorf("%w: cost window starting %s is longer than Modal's maximum of 7 days", types.ErrInvalidConfig, since.Format(time.RFC3339))
	}
	backend, err := c.ensureBackend(ctx)
	if err != nil {
		return nil, err
	}
	stats, ok := backend.(sandboxStatsBackend)
	if !ok {
		return nil, errors.New("sandbox cost is not available from this Modal backend")
	}
	query := CostQuery{Since: since, GroupBy: append([]string(nil), q.GroupBy...), Filter: cloneStringMap(q.Filter)}
	app := c.appName()
	groups, found, err := stats.SandboxStats(ctx, app, query)
	if err != nil {
		return nil, fmt.Errorf("query modal sandbox stats for app %q: %w", app, err)
	}
	sortCostGroups(groups)
	total, err := SumCosts(groups)
	if err != nil {
		return nil, err
	}
	if groups == nil {
		groups = []CostGroup{}
	}
	return &CostReport{
		App:      app,
		Since:    since,
		Until:    now,
		GroupBy:  query.GroupBy,
		Filter:   query.Filter,
		AppFound: found,
		Groups:   groups,
		Total:    total,
	}, nil
}

// ParseCost parses a Modal USD decimal string; "" counts as zero.
func ParseCost(s string) (*big.Rat, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return new(big.Rat), nil
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, fmt.Errorf("invalid cost value %q from Modal", s)
	}
	return r, nil
}

// SumCosts adds the groups' Cost strings exactly and returns the total as a
// decimal string with 6 fractional digits.
func SumCosts(groups []CostGroup) (string, error) {
	total := new(big.Rat)
	for _, g := range groups {
		r, err := ParseCost(g.Cost)
		if err != nil {
			return "", err
		}
		total.Add(total, r)
	}
	return total.FloatString(6), nil
}

// FormatUSD renders a Modal cost string for display: "$1.23", "<$0.01" for
// small non-zero amounts, "$0.00" for zero.
func FormatUSD(cost string) string {
	r, err := ParseCost(cost)
	if err != nil {
		return cost
	}
	if r.Sign() > 0 && r.Cmp(big.NewRat(1, 200)) < 0 {
		return "<$0.01"
	}
	return "$" + r.FloatString(2)
}

func sortCostGroups(groups []CostGroup) {
	sort.SliceStable(groups, func(i, j int) bool {
		ri, erri := ParseCost(groups[i].Cost)
		rj, errj := ParseCost(groups[j].Cost)
		if erri != nil || errj != nil {
			return false
		}
		return ri.Cmp(rj) > 0
	})
}

// ListManagedSandboxes lists live (not finished) sandboxes in the modalbox app
// that carry TagMarker, with their tags. Persistent sx- sandboxes are
// not tagged and are therefore never listed.
func (c *ModalClient) ListManagedSandboxes(ctx context.Context) (*SandboxListing, error) {
	backend, err := c.ensureBackend(ctx)
	if err != nil {
		return nil, err
	}
	lister, ok := backend.(sandboxListerBackend)
	if !ok {
		return nil, errors.New("listing sandboxes is not available from this Modal backend")
	}
	app := c.appName()
	out, err := lister.ListSandboxes(ctx, app, map[string]string{TagMarker: TagMarkerValue})
	if err != nil {
		return nil, fmt.Errorf("list sandboxes in modal app %q: %w", app, err)
	}
	if out == nil {
		out = &SandboxListing{}
	}
	if out.Sandboxes == nil {
		out.Sandboxes = []ManagedSandbox{}
	}
	return out, nil
}

// ErrEndUnknown is in the errors of TerminateSandbox that came after it had
// begun to ask Modal to terminate the sandbox, which may therefore have ended.
// After any other error of TerminateSandbox, it did not end the sandbox.
var ErrEndUnknown = errors.New("the sandbox may have ended")

// endUnknown adds ErrEndUnknown to an error without changing its text.
type endUnknown struct{ error }

func (e endUnknown) Unwrap() []error { return []error{e.error, ErrEndUnknown} }

// IsCanceled reports whether a call to Modal or to local state failed because its
// context was cancelled. The SDK then returns a gRPC status, not context.Canceled.
func IsCanceled(err error) bool {
	return errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled
}

// TerminateSandbox terminates one sandbox by ID and waits for its end. When the
// backend can read tags it first checks that the sandbox carries TagMarker, so it
// never terminates a sandbox modalbox did not create. A sandbox that is already
// gone is not an error. It can be called for several sandboxes at once.
func (c *ModalClient) TerminateSandbox(ctx context.Context, sandboxID string) error {
	sandboxID = strings.TrimSpace(sandboxID)
	if sandboxID == "" {
		return fmt.Errorf("%w: sandbox id is required", types.ErrInvalidConfig)
	}
	backend, err := c.ensureBackend(ctx)
	if err != nil {
		return fmt.Errorf("load sandbox %s: %w", sandboxID, err)
	}
	sb, err := backend.GetSandbox(ctx, sandboxID)
	if err != nil {
		if isNotFoundError(err) {
			return nil
		}
		return fmt.Errorf("load sandbox %s: %w", sandboxID, err)
	}
	if tr, ok := sb.(sandboxTagReader); ok {
		tags, err := tr.GetTags(ctx)
		if err != nil {
			if isNotFoundError(err) {
				return nil
			}
			return fmt.Errorf("read tags of sandbox %s: %w", sandboxID, err)
		}
		if tags[TagMarker] != TagMarkerValue {
			return fmt.Errorf("refusing to terminate sandbox %s: it does not carry the %s=%s tag", sandboxID, TagMarker, TagMarkerValue)
		}
	}
	if _, err := sb.Terminate(ctx, true); err != nil && !isNotFoundError(err) {
		return endUnknown{fmt.Errorf("terminate sandbox %s: %w", sandboxID, err)}
	}
	return nil
}

// --- Modal SDK implementations ---

// lookupApp resolves an existing app without creating it.
func (b *modalSDKBackend) lookupApp(ctx context.Context, appName string) (*modal.App, bool, error) {
	app, err := b.client.Apps.FromName(ctx, appName, &modal.AppFromNameParams{Environment: b.environment})
	if err != nil {
		if isNotFoundError(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return app, true, nil
}

// ListSandboxes lists live sandboxes in the app that carry all of tags.
//
// Since Modal Go SDK v0.12.1, listing by app goes through one RPC,
// SandboxListPage, unless the client profile turns SandboxV2 off. That it
// returns V1 sandboxes, which GPU ones always are, was seen but is not
// documented. So this also lists through a second client created with the SDK's
// documented MODAL_SANDBOX_V2=0 opt-out, and merges the two by sandbox ID.
// Finished sandboxes are left out. List yields only IDs, so each sandbox's tags
// are read with GetTags, a few sandboxes at a time.
func (b *modalSDKBackend) ListSandboxes(ctx context.Context, appName string, tags map[string]string) (*SandboxListing, error) {
	app, found, err := b.lookupApp(ctx, appName)
	if err != nil {
		return nil, err
	}
	out := &SandboxListing{Sandboxes: []ManagedSandbox{}}
	if !found {
		return out, nil
	}
	seen := make(map[string]struct{})
	if err := listSandboxesInto(ctx, b.client, app.AppID, b.environment, tags, seen, out); err != nil {
		return nil, err
	}

	v1Client, err := newSandboxV1ProfileClient(ctx, b.clientParams)
	if err != nil {
		out.Warnings = append(out.Warnings, fmt.Sprintf("could not open a V1 listing client, so GPU (V1) sandboxes may be missing: %v", err))
		return out, nil
	}
	defer v1Client.Close()
	if err := listSandboxesInto(ctx, v1Client, app.AppID, b.environment, tags, seen, out); err != nil {
		out.Warnings = append(out.Warnings, fmt.Sprintf("listing through the V1 sandbox backend failed, so GPU (V1) sandboxes may be missing: %v", err))
	}
	return out, nil
}

// listSandboxesInto adds the sandboxes that client lists and that are not in seen
// to out, in the order of the list. If the listing breaks off, it adds those that
// came before and returns the error.
func listSandboxesInto(ctx context.Context, client *modal.Client, appID, environment string, tags map[string]string, seen map[string]struct{}, out *SandboxListing) error {
	seq, err := client.Sandboxes.List(ctx, &modal.SandboxListParams{
		AppID:       appID,
		Tags:        tags,
		Environment: environment,
	})
	if err != nil {
		return err
	}
	var listed []*modal.Sandbox
	var listErr error
	for sb, err := range seq {
		if err != nil {
			listErr = err
			break
		}
		if sb == nil {
			continue
		}
		if _, dup := seen[sb.SandboxID]; dup {
			continue
		}
		seen[sb.SandboxID] = struct{}{}
		listed = append(listed, sb)
	}

	read := make([]*ManagedSandbox, len(listed))
	InParallel(ctx, len(listed), ParallelCalls, func(i int) error {
		m := &ManagedSandbox{SandboxID: listed[i].SandboxID}
		got, err := listed[i].GetTags(ctx, nil)
		switch {
		case err == nil:
			m.Tags = got
		case isNotFoundError(err):
			m = nil // finished between List and GetTags
		default:
			m.TagsError = err.Error()
		}
		read[i] = m
		return err
	})
	for _, m := range read {
		if m != nil {
			out.Sandboxes = append(out.Sandboxes, *m)
		}
	}
	return listErr
}

// newSandboxV1ProfileClient creates a Modal client whose profile has
// SandboxV2 disabled.
func newSandboxV1ProfileClient(ctx context.Context, params modal.ClientParams) (*modal.Client, error) {
	return connectSDKClient(ctx, params, map[string]string{"MODAL_SANDBOX_V2": "0"}, limitsFor[patient])
}

// SandboxStats calls App.Sandboxes.Stats (Modal Go SDK >= 0.11.2).
func (b *modalSDKBackend) SandboxStats(ctx context.Context, appName string, q CostQuery) ([]CostGroup, bool, error) {
	app, found, err := b.lookupApp(ctx, appName)
	if err != nil || !found {
		return nil, found, err
	}
	since := q.Since.UTC()
	seq, err := app.Sandboxes.Stats(ctx, &modal.SandboxStatsParams{
		Since:       &since,
		GroupByTags: q.GroupBy,
		Tags:        q.Filter,
	})
	if err != nil {
		return nil, true, err
	}
	var out []CostGroup
	for g, err := range seq {
		if err != nil {
			return nil, true, err
		}
		out = append(out, CostGroup{Tags: g.Tags, Cost: g.Cost, CostByResource: g.CostByResource})
	}
	return out, true, nil
}

// GetTags lets TerminateSandbox verify the marker tag before terminating.
func (s *modalSDKSandbox) GetTags(ctx context.Context) (map[string]string, error) {
	return s.sb.GetTags(ctx, nil)
}
