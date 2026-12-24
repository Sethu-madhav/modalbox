package types

import "strings"

// ImageBuild describes a box image built on Modal for `modalbox up --recipe`:
// Base (a registry image, default ubuntu:24.04), then the modalbox layer
// (sshd, the dev user), then Commands, each built and cached as its own layer,
// and modalbox-init last. When set it takes precedence over CreateOpts.Image,
// including the config default image; callers that want Image leave it empty.
type ImageBuild struct {
	Base     string   `json:"base,omitempty"`
	Commands []string `json:"commands,omitempty"`
}

// IsSet reports whether b asks for a recipe image build.
func (b ImageBuild) IsSet() bool {
	return strings.TrimSpace(b.Base) != "" || len(b.Commands) > 0
}
