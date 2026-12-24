package main

import (
	"fmt"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	// publicTunnelNote is true because modalbox sets no InboundCIDRAllowlist and
	// puts nothing in front of the port inside the box.
	publicTunnelNote  = "Each exposed port gets a public Modal tunnel URL: anyone who has the URL can reach the port, and modalbox does not ask them to log in."
	privateTunnelNote = "For private access without exposing a public URL, use `modalbox tunnel <box> <port>`."
	publicPortHelp    = "Each gets a public Modal tunnel URL: anyone who has it can reach the port without logging in to modalbox. For private access, use 'modalbox tunnel <box> <port>'"
)

// Values of statusPortEntry.TunnelAccess.
const (
	accessPublic   = "public"
	accessBoxToken = "box token"
)

// statusPortEntry is one exposed port in `modalbox status`.
type statusPortEntry struct {
	Port      int    `json:"port"`
	TunnelURL string `json:"tunnel_url,omitempty"`
	// TunnelAccess says who can use the tunnel URL: "public" is anyone who has it.
	TunnelAccess string `json:"tunnel_access"`
}

func portEntries(box *types.Box) []statusPortEntry {
	var entries []statusPortEntry
	for _, p := range box.AllPorts() {
		entries = append(entries, statusPortEntry{
			Port:         p,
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
		notes = append(notes, fmt.Sprintf("For private access without exposing a public URL, use `modalbox tunnel %s <port>`.", box.Name))
	}
	return notes
}
