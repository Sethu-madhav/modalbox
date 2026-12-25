package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/boxops"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func newSnapshotCmd() *cobra.Command {
	var (
		label string
		note  string
		ttl   string
	)

	cmd := &cobra.Command{
		Use:   "snapshot <box>",
		Short: "Take, list, or remove reusable filesystem snapshots",
		Long:  "Creates a reusable Modal filesystem snapshot from an existing devbox and stores its record locally so new boxes can clone from it via `modalbox up <new-box> --from <id>`.\n\nThe image is kept on Modal until you delete it with `modalbox snapshot rm`, unless --ttl is given. Pausing, forking and `up --from <box>` leave images there too; `modalbox snapshot prune` finds the ones nothing uses any more. A box that is not running is not snapshotted again: its existing snapshot is saved, with whatever expiry it already has.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			out := cmd.OutOrStdout()
			errOut := cmd.ErrOrStderr()

			name := types.NormalizeBoxName(args[0])
			if err := types.ValidateBoxName(name); err != nil {
				return err
			}

			cfg, err := types.LoadConfig()
			if err != nil {
				return err
			}
			if strings.TrimSpace(cfg.HubURL) != "" {
				return fmt.Errorf("cannot run `modalbox snapshot` against secondary hub client (%s): snapshots must be run on the hub host to avoid split-brain state.db", cfg.HubURL)
			}

			st, err := openLocalStore()
			if err != nil {
				return err
			}
			defer st.Close()

			lifetime, err := parseSnapshotTTL(ttl)
			if err != nil {
				return err
			}

			trimmedLabel := strings.TrimSpace(label)
			if trimmedLabel != "" {
				if _, err := st.GetSnapshot(ctx, trimmedLabel); err == nil {
					return fmt.Errorf("%w: %s", types.ErrSnapshotExists, trimmedLabel)
				}
			}

			box, err := st.GetBox(ctx, name)
			if err != nil {
				return err
			}

			lifecycle, err := newLifecycleClient(cfg, st)
			if err != nil {
				return err
			}
			defer lifecycle.Close()

			fmt.Fprintf(errOut, "Snapshotting box %q...\n", box.Name)

			var taker types.LifecycleClient = lifecycle
			if lifetime > 0 {
				taker = ttlSnapshots{LifecycleClient: lifecycle, taker: lifecycle, ttl: lifetime}
			}
			now := time.Now().UTC()
			snap, err := createBoxSnapshot(ctx, box, trimmedLabel, strings.TrimSpace(note), st, taker, now)
			if err != nil {
				return err
			}
			// Read it back for what was recorded about the image's expiry.
			if stored, getErr := st.GetSnapshot(ctx, snap.ID); getErr == nil {
				snap = stored
			}

			fmt.Fprintf(out, "Snapshot created!\n\n")
			fmt.Fprintf(out, "  Snapshot ID:    %s\n", snap.ID)
			fmt.Fprintf(out, "  Modal Image ID: %s\n", snap.ImageID)
			fmt.Fprintf(out, "  Source Box:     %s\n", snap.BoxName)
			if snap.Note != "" {
				fmt.Fprintf(out, "  Note:           %s\n", snap.Note)
			}
			fmt.Fprintf(out, "  Expires:        %s\n", types.FormatImageExpiry(snap.ImageInfo))
			if lifetime == 0 && (snap.ImageInfo == nil || !snap.ImageInfo.NoExpiry) {
				fmt.Fprintf(errOut, "Warning: box %q was not running, so its existing snapshot was saved, and Modal may delete that one after 30 days. For one that is kept, run `modalbox wake %s` and take the snapshot again.\n", box.Name, box.Name)
			}
			if w := boxops.SourceWarning(ctx, st, box.Name, snap.ImageID); w != "" {
				fmt.Fprintf(errOut, "Warning: %s.\n", w)
			}
			fmt.Fprintf(out, "\nClone into a new box:\n")
			fmt.Fprintf(out, "  modalbox up <new-box> --from %s\n", snap.ID)
			return nil
		},
	}

	cmd.Flags().StringVar(&label, "name", "", "Optional label for the snapshot ID (defaults to the Modal image ID im-...)")
	cmd.Flags().StringVar(&note, "note", "", "Optional note describing the snapshot")
	cmd.Flags().StringVar(&ttl, "ttl", "", "Let Modal delete the snapshot after this long, e.g. 72h or 14d (default: keep it)")

	cmd.AddCommand(
		newSnapshotLsCmd(),
		newSnapshotRmCmd(),
		newSnapshotPruneCmd(),
	)

	return cmd
}

// ttlSnapshots is a LifecycleClient whose snapshots expire.
type ttlSnapshots struct {
	types.LifecycleClient
	taker types.TTLSnapshotter
	ttl   time.Duration
}

func (t ttlSnapshots) Snapshot(ctx context.Context, box *types.Box) (string, error) {
	return t.taker.SnapshotWithTTL(ctx, box, t.ttl)
}

// PersistsTo implements types.BoxStatePersister.
func (t ttlSnapshots) PersistsTo(st types.Store) bool {
	return types.PersistsTo(t.LifecycleClient, st)
}

// InspectTermination implements types.SandboxStatusInspector.
func (t ttlSnapshots) InspectTermination(ctx context.Context, box *types.Box) (*types.TerminationInfo, error) {
	return types.InspectTermination(ctx, t.LifecycleClient, box)
}

// parseSnapshotTTL parses --ttl: a Go duration or a number of days ("14d").
// "" is 0, which means no expiry.
func parseSnapshotTTL(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	d, err := parseDays(raw)
	if err != nil {
		return 0, fmt.Errorf("%w: invalid --ttl %q (examples: 72h, 14d)", types.ErrInvalidConfig, raw)
	}
	if d < time.Second || d%time.Second != 0 {
		return 0, fmt.Errorf("%w: --ttl %q must be a whole number of seconds, at least 1s", types.ErrInvalidConfig, raw)
	}
	return d, nil
}

// parseDays parses a Go duration or a number of days ("14d").
func parseDays(raw string) (d time.Duration, err error) {
	if days, ok := strings.CutSuffix(raw, "d"); ok {
		var n int
		if n, err = strconv.Atoi(days); err == nil && n > 36500 {
			err = errors.New("too long")
		}
		d = time.Duration(n) * 24 * time.Hour
	} else {
		d, err = time.ParseDuration(raw)
	}
	return d, err
}

func createBoxSnapshot(
	ctx context.Context,
	box *types.Box,
	label string,
	note string,
	st types.Store,
	lifecycle types.LifecycleClient,
	now time.Time,
) (*types.Snapshot, error) {
	imageID, err := lifecycle.Snapshot(ctx, box)
	if err != nil {
		if st != nil {
			_ = st.LogEvent(ctx, box.Name, types.EventError, fmt.Sprintf("snapshot failed: %v", err))
		}
		return nil, err
	}
	imageID = strings.TrimSpace(imageID)
	if imageID == "" {
		return nil, fmt.Errorf("snapshot of box %q returned an empty Modal image ID", box.Name)
	}

	id := strings.TrimSpace(label)
	if id == "" {
		id = imageID
	}

	snap := &types.Snapshot{
		ID:        id,
		ImageID:   imageID,
		BoxName:   box.Name,
		Note:      strings.TrimSpace(note),
		CreatedAt: now,
	}
	if err := st.CreateSnapshot(ctx, snap); err != nil {
		return nil, fmt.Errorf("save snapshot %q: %w", snap.ID, err)
	}

	detail := fmt.Sprintf("id=%s image=%s", snap.ID, snap.ImageID)
	if snap.Note != "" {
		detail += " note=" + snap.Note
	}
	_ = st.LogEvent(ctx, box.Name, types.EventSnapshot, detail)

	return snap, nil
}

func newSnapshotLsCmd() *cobra.Command {
	var asJSON bool

	cmd := &cobra.Command{
		Use:     "ls [box]",
		Aliases: []string{"list"},
		Short:   "List saved snapshots",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			var filterBox string
			if len(args) == 1 {
				filterBox = types.NormalizeBoxName(args[0])
				if err := types.ValidateBoxName(filterBox); err != nil {
					return err
				}
			}

			cfg, err := types.LoadConfig()
			if err != nil {
				return err
			}
			if strings.TrimSpace(cfg.HubURL) != "" {
				return fmt.Errorf("cannot run `modalbox snapshot ls` against secondary hub client (%s): snapshots are stored on the hub host", cfg.HubURL)
			}

			st, err := openLocalStore()
			if err != nil {
				return err
			}
			defer st.Close()

			snaps, err := st.ListSnapshots(ctx, filterBox)
			if err != nil {
				return err
			}

			now := time.Now().UTC()
			if err := renderSnapshotList(cmd.OutOrStdout(), snaps, asJSON, now); err != nil {
				return err
			}
			if !asJSON {
				printSnapshotWarnings(cmd.ErrOrStderr(), nil, snaps, now)
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "Output snapshots as JSON")

	return cmd
}

func newSnapshotRmCmd() *cobra.Command {
	var keepImage bool

	cmd := &cobra.Command{
		Use:     "rm <id>",
		Aliases: []string{"remove", "delete"},
		Short:   "Delete a saved snapshot and its image on Modal",
		Long: `Deletes the snapshot's image on Modal, which cannot be undone, and then its
local record. With --keep-image only the local record is removed.

The image is not deleted while local state shows that something uses it: another
saved snapshot, the current snapshot of a box, a box that was started from it, or
default_image in config.toml. Only this machine's state is checked, and Modal has
no way to list snapshots, so note the image ID if you keep the image; 'modalbox
snapshot prune' leaves it alone.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			id := strings.TrimSpace(args[0])
			if id == "" {
				return fmt.Errorf("%w: snapshot ID must not be empty", types.ErrInvalidConfig)
			}

			cfg, err := types.LoadConfig()
			if err != nil {
				return err
			}
			if strings.TrimSpace(cfg.HubURL) != "" {
				return fmt.Errorf("cannot run `modalbox snapshot rm` against secondary hub client (%s): snapshots are stored on the hub host", cfg.HubURL)
			}

			st, err := openLocalStore()
			if err != nil {
				return err
			}
			defer st.Close()

			var images types.ImageDeleter
			if !keepImage {
				lifecycle, err := newLifecycleClient(cfg, st)
				if err != nil {
					return err
				}
				defer lifecycle.Close()
				images = lifecycle
			}
			return removeSnapshot(ctx, id, st, images, cfg.DefaultImage, cmd.OutOrStdout())
		},
	}

	cmd.Flags().BoolVar(&keepImage, "keep-image", false, "Remove only the local record and leave the image on Modal")

	return cmd
}

// removeSnapshot deletes a saved snapshot. With a nil images only the local
// record goes. The image is deleted first, so a failure keeps the record, which
// is the only index of the image.
func removeSnapshot(ctx context.Context, id string, st types.Store, images types.ImageDeleter, defaultImage string, out io.Writer) error {
	snap, err := st.GetSnapshot(ctx, id)
	if err != nil {
		return err
	}
	if images == nil {
		if err := st.DeleteSnapshot(ctx, snap.ID); err != nil {
			return err
		}
		// Without this, `snapshot prune` would delete the image later.
		if index, ok := st.(types.SnapshotImageIndex); ok {
			if err := index.KeepSnapshotImage(ctx, snap.ImageID); err != nil {
				return err
			}
		}
		fmt.Fprintf(out, "Removed snapshot %q. Its image %s is still on Modal.\n", snap.ID, snap.ImageID)
		return nil
	}

	allUsers, _, err := snapshotImageUsers(ctx, snap.ID, st, defaultImage)
	if err != nil {
		return err
	}
	if users := allUsers[snap.ImageID]; len(users) > 0 {
		return fmt.Errorf("not deleting snapshot %q: its image %s is still used by %s; remove those first, or pass --keep-image to remove only the local record",
			snap.ID, snap.ImageID, strings.Join(users, ", "))
	}
	if err := images.DeleteImage(ctx, snap.ImageID); err != nil {
		return fmt.Errorf("%w (snapshot %q was kept; pass --keep-image to remove only the local record)", err, snap.ID)
	}
	if err := st.DeleteSnapshot(ctx, snap.ID); err != nil {
		return err
	}
	if snap.BoxName != "" {
		_ = st.LogEvent(ctx, snap.BoxName, types.EventRemoved, fmt.Sprintf("snapshot=%s image=%s deleted on Modal", snap.ID, snap.ImageID))
	}
	fmt.Fprintf(out, "Removed snapshot %q and deleted its image %s on Modal.\n", snap.ID, snap.ImageID)
	return nil
}

// snapshotImageUsers returns what in local state, other than the saved snapshot
// exceptID, uses each image, by image ID, and the boxes it read for that. It is
// the one place that decides what counts as a use.
// A box started from the image counts even if it has a newer snapshot: what
// Modal does to sandboxes whose image is deleted is not documented, and a
// native persistent box names the image in every session it starts.
func snapshotImageUsers(ctx context.Context, exceptID string, st types.Store, defaultImage string) (map[string][]string, []*types.Box, error) {
	snaps, err := st.ListSnapshots(ctx, "")
	if err != nil {
		return nil, nil, err
	}
	boxes, err := st.ListBoxes(ctx)
	if err != nil {
		return nil, nil, err
	}
	users := make(map[string][]string)
	add := func(imageID, user string) { users[imageID] = append(users[imageID], user) }
	for _, s := range snaps {
		if s.ID != exceptID {
			add(s.ImageID, fmt.Sprintf("saved snapshot %q", s.ID))
		}
	}
	for _, b := range boxes {
		add(b.SnapshotImageID, fmt.Sprintf("box %q (its current snapshot, until the box is snapshotted or paused again)", b.Name))
		if b.SourceImageID != b.SnapshotImageID {
			add(b.SourceImageID, fmt.Sprintf("box %q (started from it)", b.Name))
		}
	}
	add(strings.TrimSpace(defaultImage), "default_image in config.toml")
	return users, boxes, nil
}

// printSnapshotWarnings reports snapshots that expired or soon will. It goes to
// stderr so table and JSON output on stdout stay clean.
func printSnapshotWarnings(w io.Writer, boxes []*types.Box, snaps []*types.Snapshot, now time.Time) {
	for _, msg := range types.SnapshotWarnings(boxes, snaps, now) {
		fmt.Fprintf(w, "Warning: %s\n", msg)
	}
}

func renderSnapshotList(w io.Writer, snaps []*types.Snapshot, asJSON bool, now time.Time) error {
	if snaps == nil {
		snaps = []*types.Snapshot{}
	}
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(snaps)
	}
	if len(snaps) == 0 {
		fmt.Fprintln(w, "No snapshots found. Create one with: modalbox snapshot <box>")
		return nil
	}

	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tIMAGE ID\tBOX\tCREATED\tEXPIRES\tNOTE")
	for _, s := range snaps {
		boxName := s.BoxName
		if boxName == "" {
			boxName = "-"
		}
		note := s.Note
		if note == "" {
			note = "-"
		}
		fmt.Fprintf(
			tw,
			"%s\t%s\t%s\t%s\t%s\t%s\n",
			s.ID,
			s.ImageID,
			boxName,
			formatRelativeTime(s.CreatedAt, now),
			types.FormatImageExpiry(s.ImageInfo),
			note,
		)
	}
	return tw.Flush()
}
