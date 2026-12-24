package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/boxops"
	"github.com/Sethu-madhav/modalbox/internal/recipe"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// provisionRecipe runs once after the box is created and saved: it writes
// the recipe and generated scripts into the box, runs setup (unless
// skipSetup), and installs the service. On failure the box is paused (or,
// if pausing fails, its sandbox terminated) so it stops billing, the way in
// and the way to remove it are printed, and an error is returned.
func provisionRecipe(ctx context.Context, lc types.LifecycleClient, st types.Store, box *types.Box, r *recipe.Recipe, skipSetup bool, errOut io.Writer) error {
	if err := r.WriteFiles(ctx, lc, box, errOut); err != nil {
		return recipeSetupFailed(ctx, lc, st, box, r, fmt.Errorf("write recipe files into the box: %v", err), errOut)
	}
	if !r.HasSetup() {
		return nil
	}

	if skipSetup {
		if r.Service == nil {
			fmt.Fprintf(errOut, "Skipping setup of recipe %q (--skip-setup).\n", r.Name)
			return nil
		}
		fmt.Fprintf(errOut, "Skipping setup of recipe %q (--skip-setup); installing its service.\n", r.Name)
		if err := r.InstallService(ctx, lc, box, errOut); err != nil {
			return recipeSetupFailed(ctx, lc, st, box, r, fmt.Errorf("install service: %v", err), errOut)
		}
		return nil
	}

	fmt.Fprintf(errOut, "Running setup of recipe %q as dev (timeout %s; log in the box: %s)...\n", r.Name, r.SetupTimeout, recipe.SetupLogPath())
	start := time.Now()
	if err := r.RunSetup(ctx, lc, box, errOut); err != nil {
		return recipeSetupFailed(ctx, lc, st, box, r, err, errOut)
	}
	fmt.Fprintf(errOut, "Setup of recipe %q finished in %s.\n", r.Name, time.Since(start).Round(time.Second))
	return nil
}

func recipeSetupFailed(ctx context.Context, lc types.LifecycleClient, st types.Store, box *types.Box, r *recipe.Recipe, cause error, errOut io.Writer) error {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), types.PauseTimeout)
	defer cancel()

	fmt.Fprintf(errOut, "\nSetup of recipe %q failed: %v\n", r.Name, cause)
	_ = st.LogEvent(cctx, box.Name, types.EventError, fmt.Sprintf("recipe %s setup failed: %v", r.Name, cause))

	fmt.Fprintf(errOut, "Pausing box %q, which keeps its disk and stops the billing. This can take many minutes if a lot was installed...\n", box.Name)
	paused, perr := lc.Pause(cctx, box)
	if perr == nil {
		_, perr = boxops.SavePaused(cctx, st, lc, box, paused)
	}
	if errors.Is(perr, types.ErrPausedNotSaved) {
		// Terminating the sandbox could delete the files.
		return fmt.Errorf("recipe %s: setup failed on box %q: %v; %w", r.Name, box.Name, cause, perr)
	}
	if perr == nil {
		_ = st.LogEvent(cctx, box.Name, types.EventPaused, "after recipe setup failure")
		fmt.Fprintf(errOut, "The box %q is kept and paused ($0/hr) so you can see what went wrong.\n\n", box.Name)
		fmt.Fprintf(errOut, "  Get in:     modalbox ssh %s   (wakes it)\n", box.Name)
		fmt.Fprintf(errOut, "  Setup log:  %s\n", recipe.SetupLogPath())
		fmt.Fprintf(errOut, "  Re-run:     modalbox ssh %s -- bash -l %s\n", box.Name, recipe.SetupScriptPath())
		fmt.Fprintf(errOut, "  Remove:     modalbox rm %s\n", box.Name)
	} else {
		fmt.Fprintf(errOut, "Could not pause box %q: %v\nTerminating its sandbox so it stops billing.\n", box.Name, perr)
		// The pause may have used up its time.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), types.SandboxCleanupTimeout)
		defer cancel()
		if terr := lc.Terminate(cctx, box); terr != nil {
			fmt.Fprintf(errOut, "Could not terminate sandbox %s either: %v\n", box.SandboxID, terr)
			fmt.Fprintf(errOut, "It keeps billing until its idle timeout (%s). Remove it with: modalbox rm %s\n", formatDurationShort(box.IdleSecs), box.Name)
		} else {
			if cur, err := st.GetBox(cctx, box.Name); err == nil && cur.SameBox(box) {
				box = cur // the failed pause can have saved a snapshot
			}
			if err := st.UpdateBoxStatus(cctx, box, types.StatusStopped, time.Now().UTC()); err != nil {
				fmt.Fprintf(errOut, "Warning: could not record that box %q is stopped: %v\n", box.Name, err)
			}
			_ = st.LogEvent(cctx, box.Name, types.EventError, "sandbox terminated after recipe setup failure")
			fmt.Fprintf(errOut, "Sandbox terminated. Remove the record with: modalbox rm %s\n", box.Name)
		}
	}
	return fmt.Errorf("recipe %s: setup failed on box %q: %v", r.Name, box.Name, cause)
}

// renderRecipeSummary prints what the recipe set up, after renderUpSummary.
func renderRecipeSummary(out io.Writer, box *types.Box, r *recipe.Recipe, _ *types.Config, skipSetup bool) {
	status := ""
	if r.Status != "" {
		status = " (" + r.Status + ")"
	}
	fmt.Fprintf(out, "\nRecipe:        %s%s\n", r.Name, status)
	if r.Service != nil {
		if u := box.TunnelURLForPort(r.Service.Port); u != "" {
			fmt.Fprintf(out, "  Service:     %s on :%d -> %s (private: modalbox tunnel %s %d)\n", r.Name, r.Service.Port, u, box.Name, r.Service.Port)
		} else {
			fmt.Fprintf(out, "  Service:     %s on :%d (private: modalbox tunnel %s %d)\n", r.Name, r.Service.Port, box.Name, r.Service.Port)
		}
		fmt.Fprintf(out, "  Service log: modalbox ssh %s -- tail -f %s\n", box.Name, recipe.ServiceLogPath(r.Name))
		fmt.Fprintf(out, "  It starts again after every wake; to restart it: modalbox ssh %s -- sudo modalbox-init --bootstrap\n", box.Name)
	}
	if len(r.Setup.Commands) > 0 {
		if skipSetup {
			fmt.Fprintf(out, "  Setup:       skipped; run it with: modalbox ssh %s -- bash -l %s\n", box.Name, recipe.SetupScriptPath())
		} else {
			fmt.Fprintf(out, "  Setup log:   %s\n", recipe.SetupLogPath())
		}
	}
	if r.Batch != nil {
		fmt.Fprintf(out, "  Batch:       output in %s\n", r.Batch.OutputDir)
	}
}
