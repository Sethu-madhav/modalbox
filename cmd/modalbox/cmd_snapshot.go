package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func newSnapshotCmd() *cobra.Command {
	var (
		label string
		note  string
	)

	cmd := &cobra.Command{
		Use:   "snapshot <box>",
		Short: "Take, list, or remove reusable filesystem snapshots",
		Long:  "Creates a reusable Modal filesystem snapshot from an existing devbox and stores its record locally so new boxes can clone from it via `modalbox up <new-box> --from <id>`.",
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

			snap, err := createBoxSnapshot(ctx, box, trimmedLabel, strings.TrimSpace(note), st, lifecycle, time.Now().UTC())
			if err != nil {
				return err
			}

			fmt.Fprintf(out, "Snapshot created!\n\n")
			fmt.Fprintf(out, "  Snapshot ID:    %s\n", snap.ID)
			fmt.Fprintf(out, "  Modal Image ID: %s\n", snap.ImageID)
			fmt.Fprintf(out, "  Source Box:     %s\n", snap.BoxName)
			if snap.Note != "" {
				fmt.Fprintf(out, "  Note:           %s\n", snap.Note)
			}
			fmt.Fprintf(out, "\nClone into a new box:\n")
			fmt.Fprintf(out, "  modalbox up <new-box> --from %s\n", snap.ID)
			return nil
		},
	}

	cmd.Flags().StringVar(&label, "name", "", "Optional label for the snapshot ID (defaults to the Modal image ID im-...)")
	cmd.Flags().StringVar(&note, "note", "", "Optional note describing the snapshot")

	cmd.AddCommand(
		newSnapshotLsCmd(),
		newSnapshotRmCmd(),
	)

	return cmd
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

			return renderSnapshotList(cmd.OutOrStdout(), snaps, asJSON, time.Now().UTC())
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "Output snapshots as JSON")

	return cmd
}

func newSnapshotRmCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "rm <id>",
		Aliases: []string{"remove", "delete"},
		Short:   "Remove a saved snapshot record from local state",
		Args:    cobra.ExactArgs(1),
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

			if err := st.DeleteSnapshot(ctx, id); err != nil {
				return err
			}

			fmt.Fprintf(cmd.OutOrStdout(), "Removed snapshot %q.\n", id)
			return nil
		},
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
	fmt.Fprintln(tw, "ID\tIMAGE ID\tBOX\tCREATED\tNOTE")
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
			"%s\t%s\t%s\t%s\t%s\n",
			s.ID,
			s.ImageID,
			boxName,
			formatRelativeTime(s.CreatedAt, now),
			note,
		)
	}
	return tw.Flush()
}
