package main

import (
	"fmt"
	"net"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/proxy"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func newServeCmd() *cobra.Command {
	var (
		addr           string
		useTailscale   bool
		installLaunchd bool
		hubToken       string
	)

	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the local HTTP/WSS reverse proxy and hub control API",
		Long:  "Starts the single-port reverse proxy (<box>.localhost / <box>.<tailnet>.ts.net / /m/<box>) with auto-wake, WebSocket forwarding, and hub REST API (/api/v1/*).",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			out := cmd.OutOrStdout()
			errOut := cmd.ErrOrStderr()

			cfg, err := types.LoadConfig()
			if err != nil {
				return err
			}

			listenAddr := resolveServeAddr(cmd.Flags().Changed("addr"), addr, cfg)

			token := strings.TrimSpace(hubToken)
			if token == "" {
				token = cfg.HubToken
			}

			if !isLoopbackAddr(listenAddr) && token == "" {
				fmt.Fprintf(errOut, "Warning: binding to non-loopback address %q without a hub token configured; /api/v1/* endpoints are unauthenticated (set --hub-token or MODALBOX_HUB_TOKEN)\n", listenAddr)
			}

			if installLaunchd {
				stateDir, err := types.EnsureStateDir()
				if err != nil {
					return err
				}
				binPath, err := resolveExecutablePath()
				if err != nil {
					return err
				}
				plistPath, err := proxy.InstallLaunchd(binPath, listenAddr, useTailscale, stateDir)
				if err != nil {
					return fmt.Errorf("install launchd agent: %w", err)
				}
				fmt.Fprintf(out, "Installed LaunchAgent plist: %s\n", plistPath)
				fmt.Fprintf(out, "Load and start it with:\n")
				fmt.Fprintf(out, "  launchctl bootstrap gui/$(id -u) %s\n", plistPath)
				return nil
			}

			if useTailscale {
				domain, tsErr := proxy.SetupTailscaleServe(ctx, listenAddr)
				if tsErr != nil {
					tsCmd := strings.Join(proxy.TailscaleServeCommand(listenAddr), " ")
					fmt.Fprintf(errOut, "Warning: could not configure Tailscale Serve automatically (%v)\n", tsErr)
					fmt.Fprintf(errOut, "Run manually if needed:\n  %s\n", tsCmd)
					if detected, detErr := proxy.DetectTailscaleDomain(ctx); detErr == nil && detected != "" {
						domain = detected
					}
				}
				if domain != "" {
					cfg.TailscaleDomain = domain
					if saveErr := types.SaveConfig(cfg); saveErr != nil {
						fmt.Fprintf(errOut, "Warning: could not save tailscale_domain to config.toml: %v\n", saveErr)
					}
				}
			}

			st, err := openLocalStore()
			if err != nil {
				return err
			}
			defer st.Close()

			lifecycle, err := newLifecycleClient(cfg, st)
			if err != nil {
				return err
			}
			defer lifecycle.Close()

			srv, err := proxy.NewServer(proxy.ServerConfig{
				Addr:            listenAddr,
				HubToken:        token,
				TailscaleDomain: cfg.TailscaleDomain,
				Version:         version,
				Store:           st,
				Lifecycle:       lifecycle,
			})
			if err != nil {
				return err
			}

			fmt.Fprintf(out, "modalbox serve listening on http://%s\n", listenAddr)
			if cfg.TailscaleDomain != "" {
				fmt.Fprintf(out, "  Tailscale domain: https://%s\n", cfg.TailscaleDomain)
				fmt.Fprintf(out, "  Box URL pattern:  https://<box>.%s\n", cfg.TailscaleDomain)
			} else {
				fmt.Fprintf(out, "  Box URL pattern:  http://<box>.localhost%s\n", portSuffix(listenAddr))
			}
			fmt.Fprintf(out, "  Hub API:          http://%s/api/v1/health\n", listenAddr)
			if token != "" {
				fmt.Fprintf(out, "  Hub auth:         Bearer token enabled\n")
			}

			return srv.ListenAndServe(ctx)
		},
	}

	cmd.Flags().StringVar(&addr, "addr", types.DefaultProxyAddr, "Listen address for the proxy and hub API")
	cmd.Flags().BoolVar(&useTailscale, "tailscale", false, "Configure Tailscale Serve HTTPS forwarding and persist detected Tailscale domain")
	cmd.Flags().BoolVar(&installLaunchd, "install-launchd", false, "Install macOS LaunchAgent (com.modalbox.serve.plist) and exit")
	cmd.Flags().StringVar(&hubToken, "hub-token", "", "Bearer token required for /api/v1/* hub endpoints (overrides config.toml)")

	return cmd
}

func resolveServeAddr(flagChanged bool, flagAddr string, cfg *types.Config) string {
	if flagChanged {
		if trimmed := strings.TrimSpace(flagAddr); trimmed != "" {
			return trimmed
		}
	}
	var cfgAddr string
	if cfg != nil {
		cfgAddr = cfg.ProxyAddr
	}
	return firstNonEmpty(cfgAddr, types.DefaultProxyAddr)
}

func isLoopbackAddr(addr string) bool {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return false
	}
	host := addr
	if h, _, err := net.SplitHostPort(addr); err == nil {
		host = h
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func portSuffix(addr string) string {
	idx := strings.LastIndex(addr, ":")
	if idx < 0 {
		return ""
	}
	return addr[idx:]
}
