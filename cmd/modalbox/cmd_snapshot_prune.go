package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	// defaultPruneAge is well above the 24 hours a sandbox can live, so a
	// `run` that starts sandboxes from one image again and again keeps it.
	defaultPruneAge = "48h"
	minPruneAge     = time.Hour
)

// unusedImage is a recorded image that nothing in local state uses.
type unusedImage struct {
	types.SnapshotImageRecord
	Reason string `json:"reason"`
	// Deleted and Error are set by --delete.
	Deleted bool   `json:"deleted"`
	Skipped string `json:"skipped,omitempty"`
	Error   string `json:"error,omitempty"`
}

type pruneResult struct {
	Images []*unusedImage `json:"images"`
	// What was left out, by reason.
	InUse  int `json:"in_use"`
	Recent int `json:"recent"`
	Kept   int `json:"kept"`
}

func newSnapshotPruneCmd() *cobra.Command {
	var (
		doDelete  bool
		olderThan string
		asJSON    bool
	)
	cmd := &cobra.Command{
		Use:   "prune",
		Short: "List or delete snapshot images that nothing uses any more",
		Long: `Pausing a snapshot-backed box, fork, run and up --from <box> each leave an image
on Modal that does not expire. This lists the ones that nothing in local state
uses any more. With --delete they are deleted on Modal, which cannot be undone.

An image is in use while it is a saved snapshot (a prepared recipe is one), the
current snapshot of a box, the image a box was started from, or default_image in
config.toml. Images that were taken or started from within --older-than are left
alone, because a fork or run in another process may be about to use them; do not
set it below the time your longest run takes. So are images kept with
'modalbox snapshot rm --keep-image', and images modalbox has no record of, such as
those another machine took or that were made by other tools.

Only this machine's state is checked. If you gave an image ID to another machine, a
script, or a second MODALBOX_DIR, look for it in the list before you delete. A
sandbox without a local box (see 'modalbox reap') does not count as a user either.`,
		Example: `  modalbox snapshot prune
  modalbox snapshot prune --older-than 14d --delete`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			minAge, err := parseDays(strings.TrimSpace(olderThan))
			if err != nil {
				return fmt.Errorf("%w: invalid --older-than %q (examples: 48h, 14d)", types.ErrInvalidConfig, olderThan)
			}
			if minAge < minPruneAge {
				return fmt.Errorf("%w: --older-than must be at least %s", types.ErrInvalidConfig, minPruneAge)
			}
			cfg, err := types.LoadConfig()
			if err != nil {
				return err
			}
			if strings.TrimSpace(cfg.HubURL) != "" {
				return fmt.Errorf("cannot run `modalbox snapshot prune` against secondary hub client (%s): snapshots are stored on the hub host", cfg.HubURL)
			}
			st, err := openLocalStore()
			if err != nil {
				return err
			}
			defer st.Close()

			var images types.ImageDeleter
			if doDelete {
				lifecycle, err := newLifecycleClient(cfg, st)
				if err != nil {
					return err
				}
				defer lifecycle.Close()
				images = lifecycle
			}
			return runSnapshotPrune(cmd.Context(), st, images, cfg.DefaultImage, minAge, time.Now().UTC(), asJSON, cmd.OutOrStdout())
		},
	}
	cmd.Flags().BoolVar(&doDelete, "delete", false, "Delete the listed images on Modal (cannot be undone)")
	cmd.Flags().StringVar(&olderThan, "older-than", defaultPruneAge, "Leave out images taken or started from more recently than this, e.g. 72h or 14d (at least 1h)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output as JSON")
	return cmd
}

// runSnapshotPrune lists unused images and, with a non-nil images, deletes them.
func runSnapshotPrune(ctx context.Context, st types.Store, images types.ImageDeleter, defaultImage string, minAge time.Duration, now time.Time, asJSON bool, out io.Writer) error {
	res, err := findUnusedImages(ctx, st, defaultImage, now.Add(-minAge))
	if err != nil {
		return err
	}
	var errs []error
	if images != nil {
		for _, img := range res.Images {
			if ctx.Err() != nil {
				errs = append(errs, ctx.Err())
				break
			}
			if err := pruneImage(ctx, st, images, defaultImage, now.Add(-minAge), img); err != nil {
				img.Error = err.Error()
				errs = append(errs, err)
			}
		}
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		errs = append(errs, enc.Encode(res))
	} else {
		errs = append(errs, renderPrune(out, res, images != nil, minAge, now))
	}
	return errors.Join(errs...)
}

// findUnusedImages looks at every image with a local record. An image whose age
// is unknown counts as recent.
func findUnusedImages(ctx context.Context, st types.Store, defaultImage string, usedBefore time.Time) (*pruneResult, error) {
	index, ok := st.(types.SnapshotImageIndex)
	if !ok {
		return nil, errors.New("this state store keeps no record of snapshot images")
	}
	users, boxes, err := snapshotImageUsers(ctx, "", st, defaultImage)
	if err != nil {
		return nil, err
	}
	records, err := index.ListSnapshotImages(ctx)
	if err != nil {
		return nil, err
	}
	current := make(map[string]*types.Box, len(boxes))
	for _, b := range boxes {
		current[b.Name] = b
	}
	res := &pruneResult{Images: []*unusedImage{}}
	for _, rec := range records {
		switch {
		case len(users[rec.ImageID]) > 0:
			res.InUse++
		case rec.Keep:
			res.Kept++
		case usedRecently(rec, usedBefore):
			res.Recent++
		default:
			res.Images = append(res.Images, &unusedImage{SnapshotImageRecord: *rec, Reason: unusedReason(rec, current)})
		}
	}
	return res, nil
}

func usedRecently(rec *types.SnapshotImageRecord, usedBefore time.Time) bool {
	latest := rec.LatestUse()
	return latest.IsZero() || latest.After(usedBefore)
}

// stillUnused applies the rules of findUnusedImages to one image, with fresh
// data. The image's own record is read last: a create notes the use there before
// it starts a sandbox, and saves the box only afterwards.
func stillUnused(ctx context.Context, st types.Store, defaultImage string, usedBefore time.Time, imageID string) (bool, error) {
	index, ok := st.(types.SnapshotImageIndex)
	if !ok {
		return false, errors.New("this state store keeps no record of snapshot images")
	}
	users, _, err := snapshotImageUsers(ctx, "", st, defaultImage)
	if err != nil || len(users[imageID]) > 0 {
		return false, err
	}
	rec, err := index.GetSnapshotImage(ctx, imageID)
	if err != nil || rec == nil {
		return false, err
	}
	return !rec.Keep && !usedRecently(rec, usedBefore), nil
}

func unusedReason(rec *types.SnapshotImageRecord, boxes map[string]*types.Box) string {
	const unused = "no box or saved snapshot uses it"
	if rec.BoxName == "" {
		return unused
	}
	box := boxes[rec.BoxName]
	switch {
	case box == nil:
		return fmt.Sprintf("box %q was removed; %s", rec.BoxName, unused)
	case box.SnapshotImageID != "":
		return fmt.Sprintf("box %q now uses %s; %s", rec.BoxName, box.SnapshotImageID, unused)
	}
	return fmt.Sprintf("box %q does not use it; %s", rec.BoxName, unused)
}

// pruneImage deletes one image, unless something started to use it since it was
// listed. What remains is the moment between this check and the delete.
func pruneImage(ctx context.Context, st types.Store, images types.ImageDeleter, defaultImage string, usedBefore time.Time, img *unusedImage) error {
	unused, err := stillUnused(ctx, st, defaultImage, usedBefore, img.ImageID)
	if err != nil {
		return err
	}
	if !unused {
		img.Skipped = "came into use, or was deleted, since it was listed"
		return nil
	}
	if err := images.DeleteImage(ctx, img.ImageID); err != nil {
		return err
	}
	img.Deleted = true
	if img.BoxName != "" {
		_ = st.LogEvent(ctx, img.BoxName, types.EventRemoved, fmt.Sprintf("image=%s deleted on Modal by snapshot prune", img.ImageID))
	}
	return nil
}

func renderPrune(out io.Writer, res *pruneResult, deleting bool, minAge time.Duration, now time.Time) error {
	left := fmt.Sprintf("Left alone: %d in use, %d taken or used within %s, %d kept with --keep-image. Images without a local record are never listed.",
		res.InUse, res.Recent, minAge, res.Kept)
	if len(res.Images) == 0 {
		fmt.Fprintf(out, "No unused snapshot images.\n%s\n", left)
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	header := "IMAGE ID\tKIND\tTAKEN\tORIGIN\tWHY UNUSED"
	if deleting {
		header += "\tRESULT"
	}
	fmt.Fprintln(tw, header)
	deleted := 0
	for _, img := range res.Images {
		row := []string{img.ImageID, string(img.Kind), formatImageAge(&img.ImageInfo, now), formatImageOrigin(&img.ImageInfo), img.Reason}
		if deleting {
			switch {
			case img.Deleted:
				deleted++
				row = append(row, "deleted")
			case img.Error != "":
				row = append(row, "failed")
			case img.Skipped != "":
				row = append(row, "skipped: "+img.Skipped)
			default:
				row = append(row, "not tried")
			}
		}
		fmt.Fprintln(tw, strings.Join(row, "\t"))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if deleting {
		fmt.Fprintf(out, "\nDeleted %d of %d unused image(s) on Modal.\n%s\n", deleted, len(res.Images), left)
	} else {
		fmt.Fprintf(out, "\n%d unused image(s); nothing was deleted. Pass --delete to delete them on Modal, which cannot be undone.\n%s\n", len(res.Images), left)
	}
	return nil
}

// formatImageAge says when an image was taken. For an exit snapshot only the
// earliest possible time is known.
func formatImageAge(info *types.ImageInfo, now time.Time) string {
	if info.CreatedAt.IsZero() && info.Kind == types.ImageKindExit && !info.ExpiresAt.IsZero() {
		return "after " + info.ExpiresAt.Add(-types.ModalDefaultImageTTL).UTC().Format("2006-01-02")
	}
	return formatRelativeTime(info.CreatedAt, now)
}

func formatImageOrigin(info *types.ImageInfo) string {
	switch {
	case info.BoxName != "" && info.SandboxID != "":
		return fmt.Sprintf("box %s (%s)", info.BoxName, info.SandboxID)
	case info.BoxName != "":
		return "box " + info.BoxName
	case info.SandboxID != "":
		return info.SandboxID
	}
	return "-"
}
