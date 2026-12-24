package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/image"
	"github.com/Sethu-madhav/modalbox/internal/batch"
	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/ssh"
	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "modalbox",
		Short: "Run short GPU jobs on Modal Sandboxes, and keep devboxes there",
		Long: `modalbox runs short GPU jobs on Modal Sandboxes. Set a GPU box up once, over SSH
or from a recipe file. modalbox snapshots its disk, starts the same environment in
up to ` + strconv.Itoa(batch.MaxCount) + ` sandboxes, runs your command in each, copies the results back, and
removes the sandboxes:

  modalbox up ml --gpu L4        # one GPU box
  modalbox ssh ml                # install what the job needs, try it, exit
  modalbox pause ml              # save its disk as a snapshot and stop the box
  modalbox run --from ml --gpu L4 -n 4 --collect ./out -- <command>

It also manages devboxes that cost nothing while paused and wake when you connect,
with SSH and SFTP, HTTPS preview URLs, a local proxy and hub, and an MCP server for
coding agents.

Start with 'modalbox init' and 'modalbox doctor'.`,
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	root.AddCommand(
		newInitCmd(),
		newUpCmd(),
		newLsCmd(),
		newStatusCmd(),
		newSSHCmd(),
		newSSHProxyCmd(),
		newWakeCmd(),
		newPauseCmd(),
		newRmCmd(),
		newSnapshotCmd(),
		newPortsCmd(),
		newSetupCmd(),
		newServeCmd(),
		newPairCmd(),
		newMCPCmd(),
		newDoctorCmd(),
		newForkCmd(),
		newRunCmd(),
		newBenchCmd(),
		newCostCmd(),
		newReapCmd(),
		newRecipeCmd(),
	)

	return root
}

func openLocalStore() (*store.SQLiteStore, error) {
	if _, err := types.EnsureStateDir(); err != nil {
		return nil, err
	}
	dbPath, err := types.StateDBPath()
	if err != nil {
		return nil, err
	}
	return store.Open(dbPath)
}

func newLifecycleClient(cfg *types.Config, st types.Store) (*core.ModalClient, error) {
	opts := []core.ModalOption{
		core.WithImageScripts(image.InitScript, image.DockerLazyScript),
		// stdout can carry a protocol (ssh-proxy, mcp).
		core.WithWaitNotice(func(msg string) { fmt.Fprintf(os.Stderr, "[modalbox] %s\n", msg) }),
	}
	if st != nil {
		opts = append(opts, core.WithStore(st))
	}
	return core.NewModalClient(cfg, opts...)
}

func newHubClient(cfg *types.Config) types.HubClient {
	if cfg == nil || strings.TrimSpace(cfg.HubURL) == "" {
		return nil
	}
	return core.NewHubClient(cfg.HubURL, cfg.HubToken)
}

func ensureOrReadPublicKey(cfg *types.Config) (pubKey string, privPath string, err error) {
	pubKey, privPath, err = ssh.ReadPublicKey(cfg)
	if err == nil && strings.TrimSpace(pubKey) != "" {
		return pubKey, privPath, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// Fall through to EnsureSSHKeypair if ReadPublicKey wrapped missing key.
		if !strings.Contains(strings.ToLower(err.Error()), "no such file") &&
			!strings.Contains(strings.ToLower(err.Error()), "not found") {
			return "", "", err
		}
	}
	privPath, pubKey, _, err = ssh.EnsureSSHKeypair(cfg)
	if err != nil {
		return "", "", err
	}
	return pubKey, privPath, nil
}

func defaultSSHConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".ssh", "config"), nil
}

func resolveExecutablePath() (string, error) {
	var arg0 string
	if len(os.Args) > 0 {
		arg0 = os.Args[0]
	}
	return resolveExecutablePathFrom(arg0, os.Executable, exec.LookPath)
}

// resolveExecutablePathFrom returns a stable path to the running modalbox
// binary without resolving symlinked installs (such as Homebrew's
// /opt/homebrew/bin/modalbox -> .../Cellar/modalbox/<ver>/bin/modalbox) to a
// versioned target that disappears on upgrade.
func resolveExecutablePathFrom(
	arg0 string,
	executable func() (string, error),
	lookPath func(string) (string, error),
) (string, error) {
	exe, err := executable()
	if err != nil {
		return "", fmt.Errorf("resolve modalbox executable path: %w", err)
	}
	exeClean := filepath.Clean(exe)

	if arg0 != "" {
		var candidate string
		hasSep := strings.ContainsRune(arg0, os.PathSeparator) ||
			(os.PathSeparator != '/' && strings.ContainsRune(arg0, '/'))
		if hasSep {
			if abs, absErr := filepath.Abs(arg0); absErr == nil {
				candidate = abs
			}
		} else if lookPath != nil {
			if found, lookErr := lookPath(arg0); lookErr == nil && found != "" {
				if abs, absErr := filepath.Abs(found); absErr == nil {
					candidate = abs
				} else {
					candidate = filepath.Clean(found)
				}
			}
		}

		if candidate != "" {
			if exeInfo, statErr := os.Stat(exeClean); statErr == nil {
				if candInfo, candErr := os.Stat(candidate); candErr == nil && os.SameFile(candInfo, exeInfo) {
					return filepath.Clean(candidate), nil
				}
			}
		}
	}

	return exeClean, nil
}

func parseIdleDuration(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid --idle duration %q: %w (examples: 10m, 30m, 1h)", raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("invalid --idle duration %q: must be positive", raw)
	}
	secs := int(d.Seconds())
	if secs < 1 {
		return 0, fmt.Errorf("invalid --idle duration %q: must be at least 1s", raw)
	}
	return secs, nil
}

func formatRelativeTime(t time.Time, now time.Time) string {
	if t.IsZero() {
		return "-"
	}
	diff := now.Sub(t)
	if diff < 0 {
		return "just now"
	}
	switch {
	case diff < time.Minute:
		return "just now"
	case diff < time.Hour:
		return fmt.Sprintf("%dm ago", int(diff.Minutes()))
	case diff < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(diff.Hours()))
	case diff < 30*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(diff.Hours()/24))
	default:
		return t.UTC().Format("2006-01-02")
	}
}

func formatDurationShort(secs int) string {
	if secs <= 0 {
		return "-"
	}
	d := time.Duration(secs) * time.Second
	if d%time.Hour == 0 {
		return fmt.Sprintf("%dh", int(d/time.Hour))
	}
	if d%time.Minute == 0 {
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
	return d.String()
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func fetchBox(ctx context.Context, cfg *types.Config, name string) (*types.Box, *store.SQLiteStore, error) {
	if hub := newHubClient(cfg); hub != nil {
		box, err := hub.GetBox(ctx, name)
		return box, nil, err
	}
	st, err := openLocalStore()
	if err != nil {
		return nil, nil, err
	}
	box, err := st.GetBox(ctx, name)
	if err != nil {
		_ = st.Close()
		return nil, nil, err
	}
	return box, st, nil
}
