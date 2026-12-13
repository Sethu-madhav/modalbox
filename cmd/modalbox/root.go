package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/image"
	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/ssh"
	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:           "modalbox",
		Short:         "Zero-idle-cost cloud devboxes on Modal",
		Long:          "modalbox manages persistent cloud devboxes on Modal with on-demand SSH/SFTP, HTTPS/WSS reverse proxy, Tailscale support, and MCP integration.",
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
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve modalbox executable path: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		return resolved, nil
	}
	return exe, nil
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
