package main

import (
	"os"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/ssh"
	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/timing"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func newSSHProxyCmd() *cobra.Command {
	var (
		verbose bool
		forceWS bool
	)

	cmd := &cobra.Command{
		Use:           "ssh-proxy <host>",
		Short:         "Internal OpenSSH ProxyCommand transport handler",
		Long:          "Streams raw SSH/SFTP bytes between OpenSSH stdin/stdout and a Modalbox sandbox (auto-waking paused boxes). Never writes non-protocol bytes to stdout.",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) (retErr error) {
			ctx := cmd.Context()
			host := args[0]

			// Opt-in phase tracing for `modalbox bench`. OpenSSH SIGHUPs its
			// ProxyCommand when the client exits, so the trace is flushed at the
			// first remote byte; the deferred flush only covers paths that never
			// get there. Trace errors are ignored and nothing touches stdout/stderr.
			endInit := func() {}
			var flushTrace func(err error)
			if traceFile := os.Getenv(timing.EnvTraceFile); traceFile != "" {
				rec := timing.NewRecorder()
				ctx = timing.WithRecorder(ctx, rec)
				endInit = sync.OnceFunc(timing.Start(ctx, "proxy.init"))
				var once sync.Once
				flushTrace = func(err error) {
					once.Do(func() {
						endInit()
						trace := timing.Trace{
							Command: "ssh-proxy",
							Host:    types.NormalizeBoxName(host),
							Phases:  rec.Phases(),
						}
						if err != nil {
							trace.Error = err.Error()
						}
						_ = timing.AppendTrace(traceFile, trace)
					})
				}
				defer func() { flushTrace(retErr) }()
			}

			cfg, err := types.LoadConfig()
			if err != nil {
				return err
			}

			var (
				st         *store.SQLiteStore
				storeIface types.Store
				hub        types.HubClient
				lifecycle  types.LifecycleClient
			)

			if strings.TrimSpace(cfg.HubURL) != "" {
				hub = core.NewHubClient(cfg.HubURL, cfg.HubToken)
			} else {
				st, err = openLocalStore()
				if err != nil {
					return err
				}
				defer st.Close()
				storeIface = st
			}

			// Create ModalClient only when local credentials are present; on secondary
			// devices without Modal credentials, lifecycle stays nil so RunProxyWithOptions
			// seamlessly falls back to the WebSocket bridge via the hub.
			if _, credErr := core.ResolveCredentials(cfg); credErr == nil {
				mc, mcErr := newLifecycleClient(cfg, storeIface)
				if mcErr == nil {
					defer mc.Close()
					lifecycle = mc
				}
			}

			envVerbose := isEnvTruthy("MODALBOX_VERBOSE")
			envTransport := strings.ToLower(strings.TrimSpace(os.Getenv("MODALBOX_SSH_TRANSPORT")))
			opts := ssh.ProxyOptions{
				Verbose:    verbose || envVerbose,
				FallbackWS: hub != nil || forceWS || envTransport == "ws" || envTransport == "fallback",
				ForceWS:    forceWS || envTransport == "ws",
				HubURL:     cfg.HubURL,
				HubToken:   cfg.HubToken,
			}
			if flushTrace != nil {
				opts.OnFirstByte = func() { flushTrace(nil) }
			}

			endInit()
			return ssh.RunProxyWithOptions(
				ctx,
				host,
				storeIface,
				lifecycle,
				hub,
				os.Stdin,
				os.Stdout,
				os.Stderr,
				opts,
			)
		},
	}

	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Forward remote sshd stderr diagnostics to local stderr")
	cmd.Flags().BoolVar(&forceWS, "ws", false, "Force WebSocket-to-SSH bridge transport instead of direct Modal exec stream")

	return cmd
}

func isEnvTruthy(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}
