package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/ssh"
	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

type checkSeverity string

const (
	severityPass checkSeverity = "PASS"
	severityWarn checkSeverity = "WARN"
	severityFail checkSeverity = "FAIL"
)

type doctorCheck struct {
	Name   string
	Status checkSeverity
	Detail string
}

func newDoctorCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check Modal auth, SSH/SFTP binaries, Tailscale, SSH config, and local state",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cfg, err := types.LoadConfig()
			if err != nil {
				return err
			}

			checks := runDoctorChecks(ctx, cfg)
			if err := renderDoctorTable(cmd.OutOrStdout(), checks); err != nil {
				return err
			}

			for _, c := range checks {
				if c.Status == severityFail {
					return errors.New("one or more doctor checks failed")
				}
			}
			return nil
		},
	}
}

func runDoctorChecks(ctx context.Context, cfg *types.Config) []doctorCheck {
	checks := make([]doctorCheck, 0, 6)

	// 1. Modal credentials + SDK connectivity (without creating any sandbox).
	creds, credErr := core.ResolveCredentials(cfg)
	if credErr != nil {
		if cfg != nil && strings.TrimSpace(cfg.HubURL) != "" {
			checks = append(checks, doctorCheck{
				Name:   "Modal credentials",
				Status: severityWarn,
				Detail: fmt.Sprintf("not configured locally (using hub %s)", cfg.HubURL),
			})
		} else {
			checks = append(checks, doctorCheck{
				Name:   "Modal credentials",
				Status: severityFail,
				Detail: "missing (run `modal token set` or set MODAL_TOKEN_ID & MODAL_TOKEN_SECRET)",
			})
		}
	} else {
		mc, mcErr := newLifecycleClient(cfg, nil)
		if mcErr != nil {
			checks = append(checks, doctorCheck{
				Name:   "Modal credentials",
				Status: severityFail,
				Detail: fmt.Sprintf("source=%s, client init error: %v", creds.Source, mcErr),
			})
		} else {
			authCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			authErr := mc.CheckAuth(authCtx)
			cancel()
			mc.Close()
			if authErr != nil {
				checks = append(checks, doctorCheck{
					Name:   "Modal credentials",
					Status: severityFail,
					Detail: fmt.Sprintf("source=%s, connectivity failed: %v", creds.Source, authErr),
				})
			} else {
				checks = append(checks, doctorCheck{
					Name:   "Modal credentials",
					Status: severityPass,
					Detail: fmt.Sprintf("authenticated (source: %s)", creds.Source),
				})
			}
		}
	}

	// 1b. Hub connectivity (when hub_url / MODALBOX_HUB is configured).
	if cfg != nil && strings.TrimSpace(cfg.HubURL) != "" {
		hub := core.NewHubClient(cfg.HubURL, cfg.HubToken)
		hubCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		hubErr := hub.Health(hubCtx)
		cancel()
		if hubErr != nil {
			checks = append(checks, doctorCheck{
				Name:   "Hub connectivity",
				Status: severityFail,
				Detail: fmt.Sprintf("%s unreachable/unauthorized: %v", cfg.HubURL, hubErr),
			})
		} else {
			checks = append(checks, doctorCheck{
				Name:   "Hub connectivity",
				Status: severityPass,
				Detail: fmt.Sprintf("%s healthy", cfg.HubURL),
			})
		}
	}

	// 2. ssh and sftp binaries on PATH.
	sshPath, sshErr := exec.LookPath("ssh")
	sftpPath, sftpErr := exec.LookPath("sftp")
	switch {
	case sshErr == nil && sftpErr == nil:
		checks = append(checks, doctorCheck{
			Name:   "SSH / SFTP binaries",
			Status: severityPass,
			Detail: fmt.Sprintf("ssh=%s, sftp=%s", sshPath, sftpPath),
		})
	case sshErr != nil:
		checks = append(checks, doctorCheck{
			Name:   "SSH / SFTP binaries",
			Status: severityFail,
			Detail: "ssh binary not found on PATH",
		})
	default:
		checks = append(checks, doctorCheck{
			Name:   "SSH / SFTP binaries",
			Status: severityWarn,
			Detail: fmt.Sprintf("ssh=%s found, but sftp not found on PATH", sshPath),
		})
	}

	// 3. tailscale binary on PATH (optional).
	if tsPath, tsErr := exec.LookPath("tailscale"); tsErr == nil {
		detail := tsPath
		if cfg != nil && strings.TrimSpace(cfg.TailscaleDomain) != "" {
			detail += fmt.Sprintf(" (domain: %s)", cfg.TailscaleDomain)
		}
		checks = append(checks, doctorCheck{
			Name:   "Tailscale (optional)",
			Status: severityPass,
			Detail: detail,
		})
	} else {
		checks = append(checks, doctorCheck{
			Name:   "Tailscale (optional)",
			Status: severityWarn,
			Detail: "not found on PATH (optional; needed only for cross-device HTTPS/hub)",
		})
	}

	// 4. ~/.ssh/config contains # BEGIN modalbox block.
	sshCfgPath, pathErr := defaultSSHConfigPath()
	if pathErr != nil {
		checks = append(checks, doctorCheck{
			Name:   "SSH config block",
			Status: severityFail,
			Detail: pathErr.Error(),
		})
	} else {
		ok, chkErr := ssh.CheckSSHConfig(sshCfgPath)
		switch {
		case chkErr != nil:
			checks = append(checks, doctorCheck{
				Name:   "SSH config block",
				Status: severityFail,
				Detail: fmt.Sprintf("error reading %s: %v", sshCfgPath, chkErr),
			})
		case ok:
			checks = append(checks, doctorCheck{
				Name:   "SSH config block",
				Status: severityPass,
				Detail: fmt.Sprintf("%s contains # BEGIN modalbox", sshCfgPath),
			})
		default:
			checks = append(checks, doctorCheck{
				Name:   "SSH config block",
				Status: severityWarn,
				Detail: fmt.Sprintf("missing # BEGIN modalbox in %s (run `modalbox init`)", sshCfgPath),
			})
		}
	}

	// 5. ~/.modalbox/state.db accessible (strictly read-only; never creates state.db) & SSH keypair present.
	dbPath, dbPathErr := types.StateDBPath()
	var dbDetail string
	dbOK := false
	dbMissing := false
	var snapshotCheck *doctorCheck
	if dbPathErr != nil {
		dbDetail = dbPathErr.Error()
	} else if _, statErr := os.Stat(dbPath); statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			dbMissing = true
			dbDetail = "state.db not initialized yet (run modalbox init)"
		} else {
			dbDetail = fmt.Sprintf("state.db stat error: %v", statErr)
		}
	} else if st, openErr := store.Open(dbPath); openErr != nil {
		dbDetail = fmt.Sprintf("state.db error: %v", openErr)
	} else {
		boxes, listErr := st.ListBoxes(ctx)
		if listErr == nil {
			var snaps []*types.Snapshot
			if snaps, listErr = st.ListSnapshots(ctx, ""); listErr == nil {
				snapshotCheck = checkSnapshotExpiry(boxes, snaps, time.Now().UTC())
			}
		}
		_ = st.Close()
		if listErr != nil {
			dbDetail = fmt.Sprintf("state.db query error: %v", listErr)
		} else {
			dbOK = true
			dbDetail = fmt.Sprintf("state.db ok (%d boxes)", len(boxes))
		}
	}

	_, privPath, keyErr := ssh.ReadPublicKey(cfg)
	keyOK := keyErr == nil && privPath != ""

	switch {
	case dbOK && keyOK:
		checks = append(checks, doctorCheck{
			Name:   "Local state & SSH key",
			Status: severityPass,
			Detail: fmt.Sprintf("%s; key=%s", dbDetail, privPath),
		})
	case dbMissing:
		detail := dbDetail
		if keyOK {
			detail = fmt.Sprintf("%s; key=%s", dbDetail, privPath)
		} else {
			detail = fmt.Sprintf("%s; SSH keypair missing (run `modalbox init`)", dbDetail)
		}
		checks = append(checks, doctorCheck{
			Name:   "Local state & SSH key",
			Status: severityWarn,
			Detail: detail,
		})
	case !dbOK:
		checks = append(checks, doctorCheck{
			Name:   "Local state & SSH key",
			Status: severityFail,
			Detail: dbDetail,
		})
	default:
		checks = append(checks, doctorCheck{
			Name:   "Local state & SSH key",
			Status: severityWarn,
			Detail: fmt.Sprintf("%s; SSH keypair missing (run `modalbox init`)", dbDetail),
		})
	}

	if snapshotCheck != nil {
		checks = append(checks, *snapshotCheck)
	}

	return checks
}

// checkSnapshotExpiry warns about paused boxes and saved snapshots whose image
// on Modal expired or will within 7 days. It returns nil when there are none to
// check.
func checkSnapshotExpiry(boxes []*types.Box, snaps []*types.Snapshot, now time.Time) *doctorCheck {
	count := len(snaps)
	for _, b := range boxes {
		if b != nil && b.Status != types.StatusRunning && !b.IsPersistent() && b.SnapshotImageID != "" {
			count++
		}
	}
	if count == 0 {
		return nil
	}
	check := &doctorCheck{Name: "Snapshot expiry", Status: severityPass, Detail: fmt.Sprintf("%d snapshot(s), none known to expire within 7 days", count)}
	if warnings := types.SnapshotWarnings(boxes, snaps, now); len(warnings) > 0 {
		check.Status = severityWarn
		check.Detail = strings.Join(warnings, " | ")
	}
	return check
}

func renderDoctorTable(w io.Writer, checks []doctorCheck) error {
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "STATUS\tCHECK\tDETAIL")
	for _, c := range checks {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", c.Status, c.Name, c.Detail)
	}
	return tw.Flush()
}
