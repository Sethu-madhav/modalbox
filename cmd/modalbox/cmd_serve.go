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
		addr     string
		hubToken string
	)

	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the modalbox hub control API and SSH WebSocket bridge",
		Long:  "Starts the hub HTTP server exposing the control REST API (/api/v1/*) and SSH WebSocket bridge (/api/v1/boxes/{name}/ssh) for secondary machines.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			out := cmd.OutOrStdout()

			cfg, err := types.LoadConfig()
			if err != nil {
				return err
			}

			listenAddr := resolveServeAddr(cmd.Flags().Changed("addr"), addr, cfg)

			// When binding to a non-loopback address, remote requests require a
			// hub token, so auto-generate and persist one in config.toml if none
			// is configured.
			remoteReachable := !isLoopbackAddr(listenAddr)
			hubTok, err := ensureServeHubToken(hubToken, cfg, remoteReachable, core.GenerateAuthToken)
			if err != nil {
				return err
			}
			token := hubTok.Token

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
				Addr:      listenAddr,
				HubToken:  token,
				Version:   version,
				Store:     st,
				Lifecycle: lifecycle,
			})
			if err != nil {
				return err
			}

			fmt.Fprintf(out, "modalbox serve listening on http://%s\n", listenAddr)
			fmt.Fprintf(out, "  Hub API:          http://%s/api/v1/health\n", listenAddr)
			if token != "" {
				fmt.Fprintf(out, "  Hub auth:         Bearer token enabled (required for /api/v1/* and all remote requests)\n")
			} else {
				fmt.Fprintf(out, "  Remote access:    disabled (no hub token); only requests from this machine are served\n")
			}
			if hubTok.Generated {
				printGeneratedHubToken(out, hubTok, serveHubURLHint(listenAddr))
			}

			return srv.ListenAndServe(ctx)
		},
	}

	cmd.Flags().StringVar(&addr, "addr", types.DefaultProxyAddr, "Listen address for the hub API")
	cmd.Flags().StringVar(&hubToken, "hub-token", "", "Hub token required for /api/v1/* and for every remote (non-local) request (overrides config.toml; generated and saved automatically when listening on a non-loopback address)")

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

// serveHubToken describes the hub token `modalbox serve` will enforce.
type serveHubToken struct {
	Token      string
	Generated  bool   // a new token was created by this invocation
	Persisted  bool   // config.toml was updated with Token
	ConfigPath string // set when config.toml was consulted
}

// ensureServeHubToken resolves the hub token (flag, then config.toml /
// MODALBOX_HUB_TOKEN via cfg). When serve is reachable remotely (non-loopback
// --addr) and no token is configured, it generates one and persists it to
// config.toml.
func ensureServeHubToken(flagToken string, cfg *types.Config, remoteReachable bool, generate func() (string, error)) (serveHubToken, error) {
	res := serveHubToken{Token: strings.TrimSpace(flagToken)}
	if res.Token == "" && cfg != nil {
		res.Token = strings.TrimSpace(cfg.HubToken)
	}
	if res.Token != "" {
		return res, nil
	}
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
	if cfg != nil {
		cfg.HubToken = res.Token
	}
	return res, nil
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
func serveHubURLHint(listenAddr string) string {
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
	fmt.Fprintf(w, "\nRemote access is enabled (non-loopback --addr) and no hub token was configured.\n")
	fmt.Fprintf(w, "Generated a hub token and saved it as hub_token in %s:\n\n", tok.ConfigPath)
	fmt.Fprintf(w, "    %s\n\n", tok.Token)
	fmt.Fprintf(w, "Every request that does not come directly from this machine must present it.\n")
	fmt.Fprintf(w, "  Other machines: modalbox init --hub %s --hub-token %s\n", hubURL, tok.Token)
	fmt.Fprintf(w, "This is the only time it is printed. Rotate it by changing hub_token and restarting serve.\n\n")
}
