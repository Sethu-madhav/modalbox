package batch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/boxops"
	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	// expiryMargin is how long before a snapshot image expires it is no longer
	// used, so a run never starts from one that is about to disappear.
	expiryMargin = 24 * time.Hour

	// prepareSlack is added to the setup timeout to give the hard lifetime of
	// the sandbox that prepares a recipe: time to write files and snapshot.
	prepareSlack = finalizeTimeout + types.SnapshotTimeout + 5*time.Minute

	// snapshotFormat is part of the cache key. Raise it when modalbox changes
	// in a way that makes snapshots taken by older versions unusable.
	snapshotFormat = 1

	finalizeTimeout = 5 * time.Minute
	saveTimeout     = 30 * time.Second
)

// finalizeScript runs as root right before the snapshot. It deletes the
// variables this sandbox was created with ($1), which can come from the user's
// --env-file and would otherwise be in every later sandbox, and flushes the
// Volumes ($2...), where setup typically puts model weights.
const finalizeScript = `set -u
rm -f -- "$1"
shift
for v in "$@"; do sync "$v" || true; done
sync || true`

// Prepared is a recipe whose setup is saved as a snapshot.
type Prepared struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	Status string `json:"status"`
	// SnapshotID names the local record: recipe-<name>-<hash>.
	SnapshotID string `json:"snapshot_id"`
	ImageID    string `json:"image_id"`
	// Cached is true when the snapshot already existed.
	Cached    bool      `json:"cached"`
	CreatedAt time.Time `json:"created_at"`
	// UsableUntil is when modalbox will prepare the recipe again because the
	// image is about to expire; nil when it does not expire.
	UsableUntil *time.Time `json:"usable_until,omitempty"`
	// DurationMS and Estimate describe the sandbox that prepared the recipe;
	// zero and nil when Cached.
	DurationMS int64                `json:"duration_ms,omitempty"`
	Estimate   *fanout.CostEstimate `json:"cost_estimate,omitempty"`
	// BilledCostCommand reports what Modal billed for preparing ("" when
	// Cached).
	BilledCostCommand string `json:"billed_cost_command,omitempty"`
	BilledCostNote    string `json:"billed_cost_note,omitempty"`
	// SaveError is set when the snapshot was taken but could not be recorded,
	// so the next run will have to prepare again.
	SaveError string `json:"save_error,omitempty"`
	// CleanupError is set when the sandbox could not be removed and may still
	// be billing.
	CleanupError string `json:"cleanup_error,omitempty"`

	member *fanout.Member
}

// problems lists what went wrong although the recipe was prepared.
func (p *Prepared) problems() []string {
	var problems []string
	for _, e := range []string{p.CleanupError, p.SaveError} {
		if e != "" {
			problems = append(problems, e)
		}
	}
	return problems
}

// needsPrepare reports whether the run has to start from a prepared snapshot.
func (o *Options) needsPrepare() bool {
	return o.recipe != nil && !o.SkipSetup && len(o.recipe.Setup.Commands) > 0
}

// CheckPrepare validates o for Prepare without contacting Modal.
func (o *Options) CheckPrepare() error {
	if strings.TrimSpace(o.Recipe) == "" {
		return invalid("no recipe given")
	}
	if err := o.normalizeMachine(); err != nil {
		return err
	}
	if !o.needsPrepare() {
		return invalid("recipe %s has no setup commands, so there is nothing to prepare; `modalbox run --recipe` starts straight from its image", o.recipe.Name)
	}
	return nil
}

// Prepare makes sure opts.Recipe's setup is saved as a snapshot in local
// state: it returns the saved one, or creates one sandbox, runs setup in it,
// snapshots it, and removes it. Of opts it uses RunID, Recipe, Rebuild, From,
// Image, Profile, GPU, Idle, Secrets, Volumes, EnvFile, Tags and JSON; Run
// with the same values finds the snapshot.
//
// When it fails nothing is saved. The error is also non-nil, with a non-nil
// Prepared, when the snapshot could not be recorded or the sandbox could not
// be removed.
func Prepare(ctx context.Context, deps Deps, opts Options) (*Prepared, error) {
	if err := opts.CheckPrepare(); err != nil {
		return nil, err
	}
	deps.fillDefaults()
	runID := strings.TrimSpace(opts.RunID)
	if runID == "" {
		var err error
		if runID, err = deps.NewRunID(); err != nil {
			return nil, fmt.Errorf("generate run id: %w", err)
		}
	} else if !runIDPattern.MatchString(runID) {
		return nil, invalid("run id %q must be 1-12 lowercase letters or digits", runID)
	}
	console := fanout.NewConsole(deps.Out, deps.ErrOut, opts.JSON)
	console.Progressf("Recipe %q (%s): %s", opts.recipe.Name, opts.recipe.Status, opts.recipe.StatusNote)
	for _, n := range types.GPUNotes(opts.GPU) {
		console.Progressf("Note: %s.", n)
	}
	p, err := prepareRecipe(ctx, deps, console, &opts, runID)
	if err != nil {
		return nil, err
	}
	if problems := p.problems(); len(problems) > 0 {
		return p, errors.New(strings.Join(problems, "; "))
	}
	return p, nil
}

// PreparePlan says whether a recipe has to be prepared before a run.
type PreparePlan struct {
	// Saved is the snapshot a run starts from, nil if there is no usable one.
	Saved *Prepared
	// Notice says, in lines, why the recipe must be prepared and what that
	// costs; nil with Saved.
	Notice []string

	snapshotID string
	outdated   *types.Snapshot  // the unusable record with that ID, if any
	create     types.CreateOpts // resolved, without the run tag
}

// PlanPrepare finds out from local state what Prepare would do with the same
// options. It creates and changes nothing. Whether Modal still has the image of
// a saved snapshot is not checked.
func PlanPrepare(ctx context.Context, deps Deps, opts Options) (*PreparePlan, error) {
	if err := opts.CheckPrepare(); err != nil {
		return nil, err
	}
	return planPrepare(ctx, deps, &opts)
}

// planPrepare is PlanPrepare for options that were already checked.
func planPrepare(ctx context.Context, deps Deps, opts *Options) (*PreparePlan, error) {
	r, st := opts.recipe, deps.Store
	c, err := prepareCreateOpts(ctx, deps, opts)
	if err != nil {
		return nil, err
	}
	key := snapshotKey(opts, c, deps.Workspace)
	plan := &PreparePlan{snapshotID: "recipe-" + r.Name + "-" + key}

	saved, err := st.GetSnapshot(ctx, plan.snapshotID)
	if err != nil && !errors.Is(err, types.ErrSnapshotNotFound) {
		return nil, fmt.Errorf("look up saved snapshot %s: %w", plan.snapshotID, err)
	}
	why := "there is no saved snapshot of it on this machine"
	if err == nil && saved != nil && strings.TrimSpace(saved.ImageID) != "" {
		usableUntil := usableUntil(saved)
		switch {
		case opts.Rebuild:
			why = "--rebuild was given"
		case usableUntil != nil && time.Now().After(*usableUntil):
			why = fmt.Sprintf("its saved snapshot from %s has expired on Modal or is about to", saved.CreatedAt.Format("2006-01-02"))
		default:
			plan.Saved = &Prepared{
				Name: r.Name, Source: r.Source, Status: r.Status, SnapshotID: plan.snapshotID,
				ImageID: saved.ImageID, Cached: true, CreatedAt: saved.CreatedAt, UsableUntil: usableUntil,
			}
			return plan, nil
		}
		plan.outdated = saved
	}

	c.Name = prepareBoxName(r.Name, key)
	if plan.create, _, err = core.ResolveCreateOpts(c); err != nil {
		return nil, fmt.Errorf("recipe %s: %w", r.Name, err)
	}
	// The name is the same for every prepare of this snapshot. While a create is
	// under way the box is not on record yet; prepareRecipe reserves the name.
	if other, err := st.GetBox(ctx, c.Name); err == nil {
		return nil, fmt.Errorf("%w: recipe %s is being prepared by another modalbox process on this machine, or an earlier one was killed: box %s, created %s ago, %s. Run this again once it is done, or remove the box with `modalbox rm %s`",
			types.ErrBoxExists, r.Name, other.Name, fanout.FormatDuration(time.Since(other.CreatedAt).Round(time.Second)), other.Status, other.Name)
	} else if !errors.Is(err, types.ErrBoxNotFound) {
		return nil, fmt.Errorf("look up box %s: %w", c.Name, err)
	}

	rate := hourlyRate(plan.create)
	machine := "profile " + string(plan.create.Profile)
	if plan.create.GPU != "" {
		machine = "GPU " + plan.create.GPU
	}
	plan.Notice = append(plan.Notice, fmt.Sprintf("Recipe %q must be prepared first: %s. This costs extra, once:", r.Name, why))
	if plan.create.ImageBuild.IsSet() {
		plan.Notice = append(plan.Notice, "  - Modal builds the recipe's image if it is not cached. That can take a long time and is not in the estimate below.")
	}
	plan.Notice = append(plan.Notice,
		fmt.Sprintf("  - One sandbox (%s, box %s) then runs setup for at most %s: up to ~$%.2f at the list price of $%.2f/hr, plus CPU/memory used above the profile floor.", machine, c.Name, shortDuration(r.SetupTimeout), rate*r.SetupTimeout.Hours(), rate),
		"  - It is snapshotted and removed. Later runs on this machine start from the snapshot.")
	return plan, nil
}

// prepareCreateOpts describes the sandbox that runs the recipe's setup. It
// has no service (Services is empty): one that is running would hold GPU
// memory during setup, and its name would be saved in the snapshot's box
// configuration and start it in every sandbox of every run.
func prepareCreateOpts(ctx context.Context, deps Deps, opts *Options) (types.CreateOpts, error) {
	c := deps.template(opts.create)
	c.ExtraPorts = nil
	c.SessionSecs = int((opts.recipe.SetupTimeout + prepareSlack) / time.Second)
	if opts.From != "" {
		imageID, box, err := boxops.ResolveSource(ctx, opts.From, deps.Store)
		if err != nil {
			return c, err
		}
		if box != nil {
			return c, invalid("--from %s would need a new snapshot of that box, and so a new setup, for every run; add --skip-setup if the box is already set up, or save a snapshot first (modalbox snapshot %s --name LABEL) and use --from LABEL", opts.From, box.Name)
		}
		c.Image, c.ImageBuild = imageID, types.ImageBuild{}
	}
	return c, nil
}

// snapshotKey hashes everything that decides what setup leaves on disk: the
// machine type, the starting image, the setup commands, the service that setup
// installs, the recipe's env as it will be seen, the Volumes (setup may put
// weights there), and the workspace the image lives in.
//
// Left out on purpose: the batch section, description, licence, ports, idle time and
// GPU list of the recipe, so editing those does not cost another setup; and
// --secret, --gpu and --env-file keys the recipe does not define, which setup
// can see but which normally do not change what it installs.
func snapshotKey(opts *Options, c types.CreateOpts, workspace string) string {
	r := opts.recipe
	env := make(map[string]string, len(r.Env))
	for k := range r.Env {
		env[k] = c.EnvVars[k]
	}
	volumes := make([]string, 0, len(c.Volumes))
	for _, v := range c.Volumes {
		volumes = append(volumes, v.MountPath+"="+v.Name)
	}
	sort.Strings(volumes)
	image := c.Image
	if c.ImageBuild.IsSet() {
		image = ""
	}
	service := ""
	if r.Service != nil {
		service = fmt.Sprintf("%q", []string{r.Service.Command, r.Service.Workdir})
	}
	data, err := json.Marshal(struct {
		Format     int
		Name       string
		Profile    types.ProfileName
		Runtime    types.Runtime
		Image      string
		ImageBuild types.ImageBuild
		Setup      []string
		Service    string
		Env        map[string]string
		Volumes    []string
		Secrets    []string
		App        string
		Workspace  string
	}{snapshotFormat, r.Name, c.Profile, c.Runtime, image, c.ImageBuild, r.Setup.Commands, service, env, volumes, r.Box.Secrets, c.AppName, workspace})
	if err != nil {
		panic(err) // strings, ints and maps of strings always marshal
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:12]
}

// prepareRecipe returns the saved snapshot of opts.recipe, or creates it.
func prepareRecipe(ctx context.Context, deps Deps, console *fanout.Console, opts *Options, runID string) (*Prepared, error) {
	r, st := opts.recipe, deps.Store
	plan, err := planPrepare(ctx, deps, opts)
	if err != nil {
		return nil, err
	}
	if plan.Saved == nil {
		// Creating the box can take many minutes, and only then is it on record.
		// Reserving its name keeps a second process from paying as well.
		name := plan.create.Name
		release, err := core.ReserveName(name)
		switch {
		case errors.Is(err, core.ErrNameReserved):
			return nil, fmt.Errorf("%w: recipe %s is being prepared by another modalbox run on this machine (box %s). Run this again once it is done", types.ErrBoxExists, r.Name, name)
		case err != nil:
			console.Progressf("Warning: could not reserve %s, so another modalbox process may prepare the recipe as well: %v", name, err)
		default:
			defer release()
			// Another process may have finished since the plan was made.
			if plan, err = planPrepare(ctx, deps, opts); err != nil {
				return nil, err
			}
		}
	}
	if p := plan.Saved; p != nil {
		console.Progressf("Using the saved snapshot %s of recipe %q (%s, prepared %s); setup is not run again.", p.SnapshotID, r.Name, p.ImageID, p.CreatedAt.Format("2006-01-02 15:04 MST"))
		return p, nil
	}
	if r.Licence != "" {
		console.Progressf("Licence of recipe %q:\n  %s", r.Name, strings.ReplaceAll(r.Licence, "\n", "\n  "))
	}
	console.Progressf("%s", strings.Join(plan.Notice, "\n"))
	p := &Prepared{Name: r.Name, Source: r.Source, Status: r.Status, SnapshotID: plan.snapshotID}
	saved, c := plan.outdated, withRunTag(plan.create, runID)

	start := time.Now()
	m := fanout.NewMember(0, c.Name, c)
	fleet := &fanout.Fleet{
		Deps:         deps.fleetDeps(),
		Console:      console,
		Members:      []*fanout.Member{m},
		Parallel:     1,
		Noun:         "The sandbox that prepares the recipe",
		CreatingNote: "to prepare recipe " + r.Name,
		CreateDetail: func(_ *fanout.Member, box *types.Box) string {
			return fmt.Sprintf("prepare recipe %s run=%s profile=%s sandbox=%s gpu=%s", r.Name, runID, box.Profile, box.SandboxID, box.GPU)
		},
		InterruptGrace: deps.InterruptGrace,
		OrphanHint:     orphanHint(c.Profile, shortDuration(time.Duration(c.SessionSecs)*time.Second)),
	}
	stopNotice := context.AfterFunc(ctx, func() {
		console.Progressf("Interrupted: stopping the preparation of recipe %q and removing its sandbox...", r.Name)
	})
	defer stopNotice()
	notCreated := errors.New("its sandbox was not created")
	workErr := notCreated
	fleet.Create(ctx, func(m *fanout.Member) {
		p.ImageID, workErr = setUpAndSnapshot(ctx, deps, console, opts, m)
	})
	if workErr == nil {
		// Save before teardown and despite Ctrl-C: the setup is paid for.
		p.CreatedAt = time.Now().UTC()
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
		if err := saveSnapshot(sctx, st, p, c.Name, saved); err != nil {
			p.SaveError = fmt.Sprintf("recipe %s was prepared, but its snapshot %s could not be saved in local state, so the next run prepares it again: %v", r.Name, p.ImageID, err)
			console.Progressf("Warning: %s", p.SaveError)
		} else if rec, err := st.GetSnapshot(sctx, p.SnapshotID); err == nil {
			p.UsableUntil = usableUntil(rec)
		}
		if saved != nil && p.SaveError == "" {
			if kept := keepReplaced(sctx, st, saved); kept != "" {
				console.Progressf("The replaced snapshot %s is still on Modal, now listed as %s. Delete it with `modalbox snapshot rm %s`.", saved.ImageID, kept, kept)
			}
		}
		cancel()
	}
	fleet.ApplyAfter(ctx, fanout.AfterRm)
	fleet.ReportLeftovers(ctx.Err() != nil, fanout.AfterRm)

	if m.AfterError != "" {
		p.CleanupError = fmt.Sprintf("box %s, which prepared recipe %s, could not be removed and may still be billing (%s); remove it with `modalbox rm %s`", m.Name, r.Name, m.AfterError, m.Name)
	}
	if workErr != nil {
		if m.Created() {
			console.Progressf("Cost of the failed preparation: %s.", fanout.EstimateCost([]*fanout.Member{m}, time.Now()))
		}
		switch {
		case ctx.Err() != nil:
			workErr = errors.New(fanout.ErrInterrupted)
		case m.CreateError != "":
			workErr = errors.New(m.CreateError)
		}
		state := "Its sandbox was removed and no snapshot was saved."
		switch {
		case p.CleanupError != "":
			state = "No snapshot was saved, and " + p.CleanupError + "."
		case !m.Created():
			state = "No snapshot was saved."
		}
		hint := ""
		if m.Created() && ctx.Err() == nil {
			hint = fmt.Sprintf(" To look into a failing setup, `modalbox up NAME --recipe %s` keeps the box, paused.", opts.Recipe)
		}
		return nil, fmt.Errorf("prepare recipe %s: %w. %s%s", r.Name, workErr, state, hint)
	}

	est := fanout.EstimateCost([]*fanout.Member{m}, time.Now())
	p.member = m
	p.Estimate = &est
	p.DurationMS = time.Since(start).Milliseconds()
	p.BilledCostCommand = fanout.BilledCostCommand(fanout.TagRun, runID)
	p.BilledCostNote = fanout.BilledCostNote([]*fanout.Member{m})
	if p.SaveError == "" {
		console.Progressf("Recipe %q prepared in %s and saved as %s. Cost %s.", r.Name, fanout.FormatDuration(time.Since(start)), p.SnapshotID, est)
	}
	return p, nil
}

// prepareBoxName keeps the name within the 63 characters a box name may have.
func prepareBoxName(recipeName, key string) string {
	const maxRecipePart = 63 - len("prep--") - 12
	if len(recipeName) > maxRecipePart {
		recipeName = strings.TrimRight(recipeName[:maxRecipePart], "-")
	}
	return "prep-" + recipeName + "-" + key
}

// setUpAndSnapshot runs the recipe's setup in the created sandbox and
// snapshots it.
func setUpAndSnapshot(ctx context.Context, deps Deps, console *fanout.Console, opts *Options, m *fanout.Member) (string, error) {
	r, lc := opts.recipe, deps.Lifecycle
	out := console.StderrWriter(m.Name)
	defer out.Close()

	if err := r.WriteFiles(ctx, lc, m.Box, out); err != nil {
		return "", fmt.Errorf("write recipe files into the sandbox: %w", err)
	}
	console.Progressf("[%s] running setup as dev (at most %s)...", m.Name, shortDuration(r.SetupTimeout))
	if err := r.RunSetup(ctx, lc, m.Box, out); err != nil {
		return "", fmt.Errorf("setup failed: %w", err)
	}

	argv := []string{"/bin/bash", "-c", finalizeScript, "modalbox-recipe-finalize", "/home/dev/.modalbox_env"}
	for _, v := range m.Opts.Volumes {
		argv = append(argv, v.MountPath)
	}
	fctx, cancel := context.WithTimeout(ctx, finalizeTimeout)
	defer cancel()
	code, stderr, err := fanout.ExecCapture(fctx, lc, m.Box, argv, nil, finalizeTimeout, out)
	if err == nil && code != 0 {
		err = fanout.ExitErrorWithStderr(code, stderr)
	}
	if err != nil {
		return "", fmt.Errorf("clean up before the snapshot: %w", err)
	}

	console.Progressf("[%s] setup done; taking the snapshot...", m.Name)
	imageID, err := boxops.SnapshotSource(ctx, lc, m.Box)
	if err != nil {
		return "", err
	}
	return imageID, nil
}

// usableUntil is when a saved snapshot stops being used, nil for never. An
// image whose expiry is not on record is assumed to have Modal's default.
func usableUntil(s *types.Snapshot) *time.Time {
	expires := s.CreatedAt.Add(types.ModalDefaultImageTTL)
	if info := s.ImageInfo; info != nil {
		if info.NoExpiry {
			return nil
		}
		if !info.ExpiresAt.IsZero() {
			expires = info.ExpiresAt
		}
	}
	until := expires.Add(-expiryMargin)
	return &until
}

// keepReplaced records the snapshot that was just replaced under another ID,
// so its image, which may never expire, can still be found and deleted. It
// returns the ID, or "" if the image has expired or could not be recorded.
func keepReplaced(ctx context.Context, st types.Store, old *types.Snapshot) string {
	if until := usableUntil(old); until != nil && time.Now().After(until.Add(expiryMargin)) {
		return ""
	}
	replaced := *old
	replaced.ID = fmt.Sprintf("%s-replaced-%d", old.ID, old.CreatedAt.Unix())
	replaced.Note = "replaced by a newer " + old.ID
	if err := st.CreateSnapshot(ctx, &replaced); err != nil {
		return ""
	}
	return replaced.ID
}

// saveSnapshot records p, replacing old (the outdated record with the same
// ID, if any). If the new record cannot be written the old one is put back.
func saveSnapshot(ctx context.Context, st types.Store, p *Prepared, boxName string, old *types.Snapshot) error {
	if old != nil {
		if err := st.DeleteSnapshot(ctx, old.ID); err != nil && !errors.Is(err, types.ErrSnapshotNotFound) {
			return err
		}
	}
	err := st.CreateSnapshot(ctx, &types.Snapshot{
		ID:        p.SnapshotID,
		ImageID:   p.ImageID,
		BoxName:   boxName,
		Note:      fmt.Sprintf("recipe %s after setup, for modalbox run --recipe", p.Name),
		CreatedAt: p.CreatedAt,
	})
	if err != nil {
		if old != nil {
			_ = st.CreateSnapshot(ctx, old)
		}
		return err
	}
	_ = st.LogEvent(ctx, boxName, types.EventSnapshot, fmt.Sprintf("id=%s image=%s", p.SnapshotID, p.ImageID))
	return nil
}
