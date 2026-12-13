package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/core"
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

			// Serve is reachable from other machines through Tailscale Serve
			// (which forwards the tailnet to the loopback listener) or a
			// non-loopback bind. Remote requests always need the hub token, so
			// make sure one exists and is persisted in config.toml, where a
			// launchd-started serve will also find it.
			remoteReachable := useTailscale || !isLoopbackAddr(listenAddr)
			hubTok, err := ensureServeHubToken(hubToken, cfg, remoteReachable, installLaunchd, core.GenerateAuthToken)
			if err != nil {
				return err
			}
			token := hubTok.Token

			if installLaunchd {
				if hubTok.Generated {
					printGeneratedHubToken(out, hubTok, serveHubURLHint(cfg, useTailscale, listenAddr))
				} else if hubTok.Persisted {
					fmt.Fprintf(out, "Saved the hub token to %s (hub_token) so the LaunchAgent uses it.\n", hubTok.ConfigPath)
				}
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
					if saveErr := persistTailscaleDomain(domain); saveErr != nil {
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
				fmt.Fprintf(out, "  Hub auth:         Bearer token enabled (required for /api/v1/* and all remote requests)\n")
			} else {
				fmt.Fprintf(out, "  Remote access:    disabled (no hub token); only requests from this machine are served\n")
			}
			if hubTok.Generated {
				printGeneratedHubToken(out, hubTok, serveHubURLHint(cfg, useTailscale, listenAddr))
			}

			return srv.ListenAndServe(ctx)
		},
	}

	cmd.Flags().StringVar(&addr, "addr", types.DefaultProxyAddr, "Listen address for the proxy and hub API")
	cmd.Flags().BoolVar(&useTailscale, "tailscale", false, "Configure Tailscale Serve HTTPS forwarding and persist detected Tailscale domain")
	cmd.Flags().BoolVar(&installLaunchd, "install-launchd", false, "Install macOS LaunchAgent (com.modalbox.serve.plist) and exit")
	cmd.Flags().StringVar(&hubToken, "hub-token", "", "Hub token required for /api/v1/* and for every remote (non-local) request (overrides config.toml; generated and saved automatically when serve is reachable remotely)")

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

// serveHubToken describes the hub token `modalbox serve` will enforce.
type serveHubToken struct {
	Token      string
	Generated  bool   // a new token was created by this invocation
	Persisted  bool   // config.toml was updated with Token
	ConfigPath string // set when config.toml was consulted
}

// ensureServeHubToken resolves the hub token (flag, then config.toml /
// MODALBOX_HUB_TOKEN via cfg). When serve is reachable remotely and no token
// is configured, it generates one and persists it to config.toml. When
// persist is true (--install-launchd), a token that is not yet in config.toml
// (for example one given with --hub-token) is written there too, because the
// LaunchAgent runs `modalbox serve` without that flag or the caller's
// environment and must find the same token in config.toml. The token is never
// put on a command line or in the plist.
func ensureServeHubToken(flagToken string, cfg *types.Config, remoteReachable, persist bool, generate func() (string, error)) (serveHubToken, error) {
	res := serveHubToken{Token: strings.TrimSpace(flagToken)}
	if res.Token == "" && cfg != nil {
		res.Token = strings.TrimSpace(cfg.HubToken)
	}
	if res.Token == "" {
		if !remoteReachable {
			return res, nil
		}
		tok, err := generate()
		if err != nil {
			return res, fmt.Errorf("generate hub token: %w", err)
		}
		tok = strings.TrimSpace(tok)
		if tok == "" {
			return res, errors.New("generate hub token: empty token")
		}
		res.Token = tok
		res.Generated = true
	}
	if !res.Generated && !persist {
		return res, nil
	}

	path, err := types.ConfigPath()
	if err != nil {
		return res, err
	}
	res.ConfigPath = path
	// Update the on-disk file rather than saving cfg, so environment overrides
	// (MODALBOX_PROXY_ADDR, MODALBOX_HUB, ...) are not baked into config.toml.
	fileCfg, err := readConfigFile(path)
	if err != nil {
		return res, err
	}
	if fileCfg.HubToken != res.Token {
		fileCfg.HubToken = res.Token
		if err := types.SaveConfigToPath(path, fileCfg); err != nil {
			return res, fmt.Errorf("save hub token to %s: %w", path, err)
		}
		res.Persisted = true
	}
	if cfg != nil && res.Generated {
		cfg.HubToken = res.Token
	}
	return res, nil
}

// persistTailscaleDomain records domain as tailscale_domain in config.toml.
// Like ensureServeHubToken it edits the on-disk file rather than saving the
// loaded config, so environment overrides (MODALBOX_HUB_TOKEN,
// MODALBOX_PROXY_ADDR, MODALBOX_HUB, ...) and defaults are never written to
// disk. The file is left untouched when it already holds domain.
func persistTailscaleDomain(domain string) error {
	path, err := types.ConfigPath()
	if err != nil {
		return err
	}
	fileCfg, err := readConfigFile(path)
	if err != nil {
		return err
	}
	if fileCfg.TailscaleDomain == domain {
		return nil
	}
	fileCfg.TailscaleDomain = domain
	if err := types.SaveConfigToPath(path, fileCfg); err != nil {
		return fmt.Errorf("save tailscale_domain to %s: %w", path, err)
	}
	return nil
}

// readConfigFile parses config.toml without applying environment overrides or defaults.
func readConfigFile(path string) (*types.Config, error) {
	fileCfg := &types.Config{}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fileCfg, nil
		}
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	if err := toml.Unmarshal(data, fileCfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	return fileCfg, nil
}

// serveHubURLHint returns the URL other machines should use for `modalbox init --hub`.
func serveHubURLHint(cfg *types.Config, useTailscale bool, listenAddr string) string {
	if cfg != nil {
		if domain := strings.Trim(strings.TrimSpace(cfg.TailscaleDomain), "./"); domain != "" {
			return "https://" + strings.TrimPrefix(strings.TrimPrefix(domain, "https://"), "http://")
		}
	}
	if useTailscale {
		return "https://<this-machine>.<tailnet>.ts.net"
	}
	host, port, err := net.SplitHostPort(strings.TrimSpace(listenAddr))
	if err != nil {
		return "http://" + strings.TrimSpace(listenAddr)
	}
	if ip := net.ParseIP(strings.Trim(host, "[]")); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "<this-machine>"
	}
	return "http://" + net.JoinHostPort(host, port)
}

func printGeneratedHubToken(w io.Writer, tok serveHubToken, hubURL string) {
	fmt.Fprintf(w, "\nRemote access is enabled (Tailscale Serve or a non-loopback --addr) and no hub token was configured.\n")
	fmt.Fprintf(w, "Generated a hub token and saved it as hub_token in %s:\n\n", tok.ConfigPath)
	fmt.Fprintf(w, "    %s\n\n", tok.Token)
	fmt.Fprintf(w, "Every request that does not come directly from this machine must present it.\n")
	fmt.Fprintf(w, "  Other machines: modalbox init --hub %s --hub-token %s\n", hubURL, tok.Token)
	fmt.Fprintf(w, "  Browsers:       opening a box URL shows a login page; paste the token there.\n")
	fmt.Fprintf(w, "This is the only time it is printed. Rotate it by changing hub_token and restarting serve.\n\n")
}
