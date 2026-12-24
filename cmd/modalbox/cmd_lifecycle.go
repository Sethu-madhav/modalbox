package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/boxops"
	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/ssh"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func newWakeCmd() *cobra.Command {
	var acceptOlder bool
	var gpu string

	cmd := &cobra.Command{
		Use:   "wake <name>",
		Short: "Wake a paused or stopped devbox",
		Long: `Resumes a persistent box, or starts a new sandbox from the snapshot of any other.

When such a box stopped by itself (idle, session limit), its last state is in a
snapshot that Modal takes at that moment. If Modal cannot say whether that
snapshot exists, wake fails instead of quietly continuing from an older one, and
can be tried again. --accept-older-snapshot continues from the older one when the
last state cannot be had; what changed after it is lost.

A GPU box starts on the GPU type it was created with, and waits while Modal has
none free. --gpu gives it another type, or a list in order of preference
(L4,A10G,A100) that Modal chooses from by availability. The box keeps the new
setting for later wakes, also those by ssh. Pause a running box first.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			out := cmd.OutOrStdout()

			name := types.NormalizeBoxName(args[0])
			if err := types.ValidateBoxName(name); err != nil {
				return err
			}

			cfg, err := types.LoadConfig()
			if err != nil {
				return err
			}

			var updated *types.Box
			if hub := newHubClient(cfg); hub != nil {
				if acceptOlder {
					return fmt.Errorf("--accept-older-snapshot is not available through a hub (%s); run it on the hub host", cfg.HubURL)
				}
				if gpu != "" {
					return fmt.Errorf("--gpu is not available through a hub (%s); run it on the hub host", cfg.HubURL)
				}
				updated, err = hub.WakeBox(ctx, name)
				if err != nil {
					return err
				}
			} else {
				st, err := openLocalStore()
				if err != nil {
					return err
				}
				defer st.Close()

				box, err := st.GetBox(ctx, name)
				if err != nil {
					return err
				}

				lifecycle, err := newLifecycleClient(cfg, st)
				if err != nil {
					return err
				}
				defer lifecycle.Close()

				before := *box
				for _, note := range types.GPUNotes(gpu) {
					fmt.Fprintf(cmd.ErrOrStderr(), "Note: %s.\n", note)
				}
				updated, err = lifecycle.WakeWith(ctx, box, core.WakeOpts{AcceptOlder: acceptOlder, GPU: gpu})
				if err != nil {
					_ = st.LogEvent(ctx, box.Name, types.EventError, fmt.Sprintf("wake failed: %v", err))
					return err
				}
				if updated == nil {
					updated = box
				}
				if updated.Status == "" {
					updated.Status = types.StatusRunning
				}
				updated.LastActiveAt = time.Now().UTC()

				if err := boxops.SaveWoken(ctx, st, lifecycle, before, updated); err != nil {
					return fmt.Errorf("update box state: %w", err)
				}
				_ = st.LogEvent(ctx, updated.Name, types.EventWoken, fmt.Sprintf("sandbox=%s", updated.SandboxID))
			}

			fmt.Fprintf(out, "Box %q is %s.\n", updated.Name, updated.Status)
			fmt.Fprintf(out, "  Sandbox ID: %s\n", updated.SandboxID)
			fmt.Fprintf(out, "  SSH host:   %s\n", updated.SSHHost())
			printSandboxWarnings(cmd.ErrOrStderr(), updated)
			printBoxWarning(cmd.ErrOrStderr(), updated)
			return nil
		},
	}

	cmd.Flags().BoolVar(&acceptOlder, "accept-older-snapshot", false, "If the last state of the box cannot be had, continue from its older snapshot and lose what changed after it")
	cmd.Flags().StringVar(&gpu, "gpu", "", "Wake a paused GPU box on this GPU type instead, or on the first available of a list (L4,A10G,A100); later wakes use it too")

	return cmd
}

// printBoxWarning reports what went wrong in the wake or pause that returned box.
func printBoxWarning(w io.Writer, box *types.Box) {
	if box != nil && box.Warning != "" {
		fmt.Fprintf(w, "Warning: %s.\n", box.Warning)
	}
}

func newPauseCmd() *cobra.Command {
	var pauseAll bool

	cmd := &cobra.Command{
		Use:   "pause [<name> | --all]",
		Short: "Pause a running devbox or all running devboxes ($0/hr idle)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			out := cmd.OutOrStdout()
			errOut := cmd.ErrOrStderr()

			if pauseAll && len(args) > 0 {
				return fmt.Errorf("%w: cannot specify both a box name and --all", types.ErrInvalidConfig)
			}
			if !pauseAll && len(args) == 0 {
				return fmt.Errorf("%w: specify a box name or pass --all", types.ErrInvalidConfig)
			}

			cfg, err := types.LoadConfig()
			if err != nil {
				return err
			}

			if pauseAll {
				return runPauseAll(ctx, cfg, out, errOut)
			}

			name := types.NormalizeBoxName(args[0])
			if err := types.ValidateBoxName(name); err != nil {
				return err
			}

			// Close any lingering local SSH ControlMaster mux socket before pausing
			// so ExperimentalPause doesn't stall waiting for connections to drain.
			_ = ssh.CloseControlMaster(ctx, types.SSHHostPrefix+name)

			var updated *types.Box
			if hub := newHubClient(cfg); hub != nil {
				updated, err = hub.PauseBox(ctx, name)
				if err != nil {
					return err
				}
			} else {
				st, err := openLocalStore()
				if err != nil {
					return err
				}
				defer st.Close()

				box, err := st.GetBox(ctx, name)
				if err != nil {
					return err
				}

				lifecycle, err := newLifecycleClient(cfg, st)
				if err != nil {
					return err
				}
				defer lifecycle.Close()

				updated, err = pauseLocalBox(ctx, box, st, lifecycle)
				if err != nil {
					return err
				}
			}

			fmt.Fprintf(out, "Paused box %q ($0/hr idle).\n", updated.Name)
			if updated.SnapshotImageID != "" {
				fmt.Fprintf(out, "  Snapshot: %s\n", formatPauseSnapshot(updated))
			}
			printBoxWarning(errOut, updated)
			return nil
		},
	}

	cmd.Flags().BoolVarP(&pauseAll, "all", "a", false, "Pause all running devboxes")

	return cmd
}

func pauseLocalBox(ctx context.Context, box *types.Box, st types.Store, lifecycle types.LifecycleClient) (*types.Box, error) {
	return boxops.Pause(ctx, box, st, lifecycle)
}

// formatPauseSnapshot names a paused box's snapshot and says when Modal deletes
// it, if it does.
func formatPauseSnapshot(box *types.Box) string {
	if box.IsPersistent() || !box.SnapshotIsFinal() || box.SnapshotInfo.NoExpiry {
		return box.SnapshotImageID
	}
	return fmt.Sprintf("%s (expires %s; to keep the box longer, wake it and pause it again)", box.SnapshotImageID, types.FormatImageExpiry(box.SnapshotInfo))
}

func runPauseAll(ctx context.Context, cfg *types.Config, out, errOut io.Writer) error {
	if hub := newHubClient(cfg); hub != nil {
		boxes, err := hub.ListBoxes(ctx)
		if err != nil {
			return err
		}
		return pauseAllBoxes(ctx, boxes, func(ctx context.Context, b *types.Box) (*types.Box, error) {
			_ = ssh.CloseControlMaster(ctx, b.SSHHost())
			return hub.PauseBox(ctx, b.Name)
		}, out, errOut)
	}

	st, err := openLocalStore()
	if err != nil {
		return err
	}
	defer st.Close()

	boxes, err := st.ListBoxes(ctx)
	if err != nil {
		return err
	}

	running := filterRunningBoxes(boxes)
	if len(running) == 0 {
		fmt.Fprintln(out, "All boxes are already paused ($0/hr idle).")
		return nil
	}

	lifecycle, err := newLifecycleClient(cfg, st)
	if err != nil {
		return err
	}
	defer lifecycle.Close()

	return pauseAllBoxes(ctx, running, func(ctx context.Context, b *types.Box) (*types.Box, error) {
		_ = ssh.CloseControlMaster(ctx, b.SSHHost())
		return pauseLocalBox(ctx, b, st, lifecycle)
	}, out, errOut)
}

func filterRunningBoxes(boxes []*types.Box) []*types.Box {
	running := make([]*types.Box, 0, len(boxes))
	for _, b := range boxes {
		if b != nil && b.Status == types.StatusRunning {
			running = append(running, b)
		}
	}
	return running
}

func pauseAllBoxes(
	ctx context.Context,
	boxes []*types.Box,
	pauseFn func(ctx context.Context, box *types.Box) (*types.Box, error),
	out, errOut io.Writer,
) error {
	running := filterRunningBoxes(boxes)
	if len(running) == 0 {
		fmt.Fprintln(out, "All boxes are already paused ($0/hr idle).")
		return nil
	}

	var (
		pausedCount int
		errs        []error
	)
	for _, b := range running {
		updated, err := pauseFn(ctx, b)
		if err != nil {
			fmt.Fprintf(errOut, "Error pausing box %q: %v\n", b.Name, err)
			errs = append(errs, fmt.Errorf("pause %s: %w", b.Name, err))
			continue
		}
		if updated == nil {
			updated = b
		}
		pausedCount++
		fmt.Fprintf(out, "Paused box %q ($0/hr idle).\n", updated.Name)
		if updated.SnapshotImageID != "" {
			fmt.Fprintf(out, "  Snapshot: %s\n", formatPauseSnapshot(updated))
		}
		printBoxWarning(errOut, updated)
	}

	if pausedCount > 0 {
		fmt.Fprintf(out, "Paused %d box(es) ($0/hr idle).\n", pausedCount)
	}
	return errors.Join(errs...)
}

type rmDeps struct {
	openStore    func() (types.Store, error)
	newLifecycle func(cfg *types.Config, st types.Store) (types.LifecycleClient, func(), error)
	closeSSH     func(ctx context.Context, host string) error
}

func defaultRmDeps() rmDeps {
	return rmDeps{
		openStore: func() (types.Store, error) {
			return openLocalStore()
		},
		newLifecycle: func(cfg *types.Config, st types.Store) (types.LifecycleClient, func(), error) {
			mc, err := newLifecycleClient(cfg, st)
			if err != nil {
				return nil, nil, err
			}
			return mc, mc.Close, nil
		},
		closeSSH: ssh.CloseControlMaster,
	}
}

func newRmCmd() *cobra.Command {
	return newRmCmdWith(defaultRmDeps())
}

func newRmCmdWith(deps rmDeps) *cobra.Command {
	var (
		yes   bool
		force bool
	)

	cmd := &cobra.Command{
		Use:     "rm <name>",
		Aliases: []string{"remove", "delete"},
		Short:   "Terminate and remove a devbox",
		Long: `Terminates the box's Modal sandbox and deletes its local record.

If terminating the sandbox fails, the command returns an error and keeps the
local record so you can retry with 'modalbox rm <name>' instead of losing track
of a running sandbox.

Use --yes (-y) to skip the confirmation prompt in scripts while keeping this
safety check. Use --force (-f) only when you want to drop the local record even
if the sandbox could not be terminated.`,
		Args: cobra.ExactArgs(1),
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
				return fmt.Errorf("cannot run `modalbox rm` against secondary hub client (%s): removing boxes must be run on the hub host to avoid split-brain state.db", cfg.HubURL)
			}

			st, err := deps.openStore()
			if err != nil {
				return err
			}
			defer st.Close()

			box, err := st.GetBox(ctx, name)
			if err != nil {
				return err
			}

			if !yes && !force {
				fmt.Fprintf(errOut, "Terminate and remove box %q (sandbox %s)? [y/N]: ", box.Name, box.SandboxID)
				reader := bufio.NewReader(cmd.InOrStdin())
				line, readErr := reader.ReadString('\n')
				if readErr != nil && len(line) == 0 {
					fmt.Fprintln(out, "Aborted.")
					return nil
				}
				ans := strings.ToLower(strings.TrimSpace(line))
				if ans != "y" && ans != "yes" {
					fmt.Fprintln(out, "Aborted.")
					return nil
				}
			}

			// Close any lingering local SSH ControlMaster mux socket before terminating.
			if deps.closeSSH != nil {
				_ = deps.closeSSH(ctx, box.SSHHost())
			}

			var lifecycle types.LifecycleClient
			lc, closeLC, lcErr := deps.newLifecycle(cfg, st)
			if lcErr != nil {
				if !force {
					return lcErr
				}
			} else {
				if closeLC != nil {
					defer closeLC()
				}
				lifecycle = lc
			}

			left := false
			if force {
				left, err = forceRemoveLocalBox(ctx, box, st, lifecycle, lcErr, errOut)
			} else {
				err = boxops.Remove(ctx, box, st, lifecycle)
			}
			if err != nil {
				return err
			}
			if left {
				fmt.Fprintf(out, "Removed the local record of box %q; its sandbox may still be running.\n", box.Name)
				return nil
			}
			fmt.Fprintf(out, "Removed box %q.\n", box.Name)
			return nil
		},
	}

	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip the confirmation prompt while still keeping the local record if terminating the sandbox fails")
	cmd.Flags().BoolVarP(&force, "force", "f", false, "Skip confirmation, and drop the local record even if the sandbox could not be terminated and may still be running and billing")

	return cmd
}

// removeLocalBox removes box, with force as `rm --force` does.
func removeLocalBox(ctx context.Context, box *types.Box, st types.Store, lifecycle types.LifecycleClient, force bool, errOut io.Writer) error {
	if !force {
		return boxops.Remove(ctx, box, st, lifecycle)
	}
	_, err := forceRemoveLocalBox(ctx, box, st, lifecycle, nil, errOut)
	return err
}

// forceRemoveLocalBox terminates box's sandbox and deletes its local record even
// if that failed, in which case it returns true and warns on errOut: the record
// can be the only way to find the sandbox. lifecycle is nil when there is no
// Modal client because of lcErr.
func forceRemoveLocalBox(ctx context.Context, box *types.Box, st types.Store, lifecycle types.LifecycleClient, lcErr error, errOut io.Writer) (left bool, err error) {
	var leftErr error
	if lifecycle != nil {
		leftErr, err = boxops.ForceRemove(ctx, box, st, lifecycle)
	} else {
		if lcErr == nil {
			lcErr = errors.New("no Modal client")
		}
		if box.SandboxID != "" {
			leftErr = types.LeftRunningError(box.SandboxID, lcErr)
		}
		err = boxops.Forget(ctx, box, st)
	}
	if leftErr == nil || err != nil {
		if leftErr != nil {
			err = fmt.Errorf("%w; its sandbox %s may still be running", err, box.SandboxID)
		}
		return false, err
	}
	fmt.Fprintf(errOut, "Warning: dropped the local record of box %q (last known status: %s) due to --force, but %v\n", box.Name, box.Status, leftErr)
	return true, nil
}
