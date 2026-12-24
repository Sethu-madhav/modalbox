package main

import (
	"fmt"

	"github.com/Sethu-madhav/modalbox/internal/proxy"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	// publicTunnelNote is true because modalbox sets no InboundCIDRAllowlist and
	// puts nothing in front of the port inside the box.
	publicTunnelNote = "Each exposed port gets a public Modal tunnel URL: anyone who has the URL can reach the port, and modalbox does not ask them to log in."
	proxyURLNote     = "Proxy URLs work while `modalbox serve` runs; from other machines they need the hub token."
	publicPortHelp   = "Each gets a public Modal tunnel URL: anyone who has it can reach the port without logging in to modalbox"
)

// Values of statusPortEntry.TunnelAccess.
const (
	accessPublic   = "public"
	accessBoxToken = "box token"
)

// statusPortEntry is one exposed port in `modalbox status`.
type statusPortEntry struct {
	Port      int    `json:"port"`
	ProxyURL  string `json:"proxy_url"`
	TunnelURL string `json:"tunnel_url,omitempty"`
	// TunnelAccess says who can use the tunnel URL: "public" is anyone who has it.
	TunnelAccess string `json:"tunnel_access"`
}

func portEntries(box *types.Box, cfg *types.Config) []statusPortEntry {
	var entries []statusPortEntry
	for _, p := range box.AllPorts() {
		entries = append(entries, statusPortEntry{
			Port:         p,
			ProxyURL:     proxy.BoxPortProxyURL(box.Name, p, cfg),
			TunnelURL:    box.TunnelURLForPort(p),
			TunnelAccess: tunnelAccess(box, p),
		})
	}
	return entries
}

// tunnelAccess says what protects the tunnel of port. Only boxes from versions
// with the t3 service have an auth proxy, on their primary port. Without that
// service nothing guards the primary port either.
func tunnelAccess(box *types.Box, port int) string {
	if box.EncryptedPort > 0 && port == box.EncryptedPort && box.HasService("t3") {
		return accessBoxToken
	}
	return accessPublic
}

// portNotes says in words who can reach the ports of box.
func portNotes(box *types.Box) []string {
	var public, guarded bool
	for _, p := range box.AllPorts() {
		if tunnelAccess(box, p) == accessPublic {
			public = true
		} else {
			guarded = true
		}
	}
	var notes []string
	if public {
		notes = append(notes, "Public tunnel URLs: anyone who has one can reach that port; modalbox does not ask them to log in.")
	}
	if guarded {
		notes = append(notes, fmt.Sprintf("The tunnel of port %d asks for the box's token.", box.EncryptedPort))
	}
	if len(notes) > 0 {
		notes = append(notes, proxyURLNote)
	}
	return notes
}

// mainProxyURL is the proxy URL without a port, or "" if the box has no primary
// port for it to go to. Only boxes from older versions have one.
func mainProxyURL(box *types.Box, cfg *types.Config) string {
	if box.EncryptedPort <= 0 && box.TunnelURL == "" {
		return ""
	}
	return proxy.BoxProxyURL(box.Name, cfg)
}

// listProxyURL is the PROXY URL cell of `modalbox ls`.
func listProxyURL(box *types.Box, cfg *types.Config) string {
	if u := mainProxyURL(box, cfg); u != "" {
		return u
	}
	ports := box.AllPorts()
	if len(ports) == 0 {
		return "-"
	}
	cell := proxy.BoxPortProxyURL(box.Name, ports[0], cfg)
	if more := len(ports) - 1; more > 0 {
		cell += fmt.Sprintf(" (+%d more)", more)
	}
	return cell
}
