package core

import (
	"fmt"
	"sort"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// DefaultReapMinAge is the default --older-than for `modalbox reap`. A sandbox
// exists on Modal a little before its box is written to local state (during
// `modalbox up`, `fork`, or a wake that recreates a GPU box), so very young
// sandboxes are never reported as orphans by default.
const DefaultReapMinAge = 5 * time.Minute

// Reap candidate kinds.
const (
	// ReapNoLocalBox: no box in local state has the sandbox's box name.
	ReapNoLocalBox = "no_local_box"
	// ReapStaleSandbox: a local box has this name but points at another sandbox.
	ReapStaleSandbox = "stale_sandbox"
	// ReapNoBoxTag: the sandbox has the marker tag but no box name tag.
	ReapNoBoxTag = "no_box_tag"
	// ReapStateMismatch: a local box points at this sandbox, but local state
	// says the box is paused or stopped while Modal still runs it. Never
	// terminated by reap; listed so the user can pause or check it.
	ReapStateMismatch = "state_mismatch"
)

// ReapOptions controls PlanReap.
type ReapOptions struct {
	Now time.Time
	// OlderThan hides sandboxes younger than this. Zero shows all.
	OlderThan time.Duration
	// LocalHost is this machine's TagHost value (LocalHostTag()).
	LocalHost string
	// AllHosts makes sandboxes created on other hosts eligible for termination.
	AllHosts bool
	// InProgress reports whether a process on this machine is creating or waking
	// the named box (ModalClient.BoxInProgress). A sandbox's creation tag is set
	// before its image is built and a GPU found, so age does not tell. Optional.
	InProgress func(boxName string) bool
}

// ReapInProgressReason is why a sandbox of a box that is in progress is kept.
const ReapInProgressReason = "a modalbox process on this machine is creating or waking this box"

// ReapCandidate is a live modalbox sandbox that no local box refers to (or, for
// ReapStateMismatch, one whose local state is out of date).
type ReapCandidate struct {
	SandboxID string            `json:"sandbox_id"`
	BoxName   string            `json:"box_name,omitempty"`
	Host      string            `json:"host,omitempty"`
	GPU       string            `json:"gpu,omitempty"`
	Profile   string            `json:"profile,omitempty"`
	CreatedAt *time.Time        `json:"created_at,omitempty"`
	AgeSecs   *int64            `json:"age_secs,omitempty"`
	Tags      map[string]string `json:"tags,omitempty"`
	Kind      string            `json:"kind"`
	Reason    string            `json:"reason"`
	OtherHost bool              `json:"other_host"`
	// Terminable is true when `reap --yes` would terminate this sandbox.
	Terminable bool `json:"terminable"`
	// NotTerminableReason explains why Terminable is false.
	NotTerminableReason string `json:"not_terminable_reason,omitempty"`
}

// ReapPlan is the classification of every listed sandbox.
type ReapPlan struct {
	Orphans    []ReapCandidate `json:"orphans"`
	Mismatches []ReapCandidate `json:"state_mismatches"`
	// Listed is the number of live marker-tagged sandboxes Modal returned.
	Listed int `json:"listed"`
	// Referenced is how many of them a local box points at.
	Referenced int `json:"referenced"`
	// TooYoung is how many unreferenced sandboxes were hidden by OlderThan.
	TooYoung int `json:"too_young"`
}

// PlanReap compares live modalbox sandboxes with local boxes. It never has
// side effects; `modalbox reap --yes` terminates only Terminable orphans.
func PlanReap(sandboxes []ManagedSandbox, boxes []*types.Box, opts ReapOptions) ReapPlan {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	byName := make(map[string]*types.Box, len(boxes))
	bySandbox := make(map[string]*types.Box, len(boxes))
	for _, b := range boxes {
		if b == nil {
			continue
		}
		byName[b.Name] = b
		if b.SandboxID != "" {
			bySandbox[b.SandboxID] = b
		}
	}

	plan := ReapPlan{Orphans: []ReapCandidate{}, Mismatches: []ReapCandidate{}, Listed: len(sandboxes)}
	for _, sb := range sandboxes {
		c := ReapCandidate{
			SandboxID: sb.SandboxID,
			BoxName:   sb.BoxName(),
			Host:      sb.Host(),
			GPU:       sb.GPU(),
			Profile:   sb.Tags[TagProfile],
			Tags:      cloneStringMap(sb.Tags),
		}
		created, ageKnown := sb.CreatedAt()
		var age time.Duration
		if ageKnown {
			createdCopy := created
			c.CreatedAt = &createdCopy
			age = now.Sub(created)
			if age < 0 {
				age = 0
			}
			secs := int64(age / time.Second)
			c.AgeSecs = &secs
		}

		if box, ok := bySandbox[sb.SandboxID]; ok {
			plan.Referenced++
			if box.Status != types.StatusRunning {
				c.Kind = ReapStateMismatch
				c.Reason = fmt.Sprintf("box %q points at this sandbox and is recorded as %s, but Modal still runs it; run `modalbox status %s` (or `modalbox pause %s`)", box.Name, box.Status, box.Name, box.Name)
				c.NotTerminableReason = "a local box refers to it"
				plan.Mismatches = append(plan.Mismatches, c)
			}
			continue
		}

		if ageKnown && opts.OlderThan > 0 && age < opts.OlderThan {
			plan.TooYoung++
			continue
		}

		c.OtherHost = c.Host == "" || (opts.LocalHost != "" && c.Host != opts.LocalHost)
		hostNote := ""
		switch {
		case c.Host == "":
			hostNote = "; it has no host tag, so it may belong to another machine"
		case c.OtherHost:
			hostNote = fmt.Sprintf("; it was created on host %q, so it probably belongs to that machine's modalbox", c.Host)
		}

		switch {
		case sb.TagsError != "":
			c.Kind = ReapNoBoxTag
			c.Reason = "its tags could not be read (" + sb.TagsError + ")"
		case c.BoxName == "":
			c.Kind = ReapNoBoxTag
			c.Reason = "it carries the modalbox marker tag but no box name tag" + hostNote
		default:
			if box, ok := byName[c.BoxName]; ok {
				c.Kind = ReapStaleSandbox
				c.Reason = fmt.Sprintf("local box %q uses sandbox %s, not this one (left over from a recreate, a failed terminate, or an interrupted create)", box.Name, box.SandboxID) + hostNote
			} else {
				c.Kind = ReapNoLocalBox
				c.Reason = fmt.Sprintf("no box named %q in this machine's state (removed with `rm --force`, an interrupted create, or created elsewhere)", c.BoxName) + hostNote
			}
		}

		switch {
		case sb.TagsError != "":
			c.NotTerminableReason = "tags could not be read"
		case c.OtherHost && !opts.AllHosts:
			c.NotTerminableReason = "created on another host (pass --all-hosts to include)"
		case !ageKnown && opts.OlderThan > 0:
			c.NotTerminableReason = "age unknown (no creation tag); pass --older-than 0 to include"
		case opts.InProgress != nil && opts.InProgress(c.BoxName):
			c.NotTerminableReason = ReapInProgressReason
		default:
			c.Terminable = true
		}
		plan.Orphans = append(plan.Orphans, c)
	}

	sortCandidates := func(cs []ReapCandidate) {
		sort.SliceStable(cs, func(i, j int) bool {
			ai, aj := int64(-1), int64(-1)
			if cs[i].AgeSecs != nil {
				ai = *cs[i].AgeSecs
			}
			if cs[j].AgeSecs != nil {
				aj = *cs[j].AgeSecs
			}
			if ai != aj {
				return ai > aj
			}
			return cs[i].SandboxID < cs[j].SandboxID
		})
	}
	sortCandidates(plan.Orphans)
	sortCandidates(plan.Mismatches)
	return plan
}
