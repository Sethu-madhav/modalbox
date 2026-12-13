package core

import (
	"context"
	"strings"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestModalClientCreateSkipRepoCloneKeepsRepoMetadata(t *testing.T) {
	ctx := context.Background()
	fb := newFakeBackend()
	client, err := NewModalClient(&types.Config{AppName: "modalbox"}, WithDisableFileLock(), withBackend(fb))
	if err != nil {
		t.Fatalf("NewModalClient error = %v", err)
	}

	for _, tc := range []struct {
		name string
		opts types.CreateOpts
	}{
		{name: "persistent", opts: types.CreateOpts{Name: "fork-dev", Profile: types.ProfileDev}},
		{name: "gpu-v1", opts: types.CreateOpts{Name: "fork-gpu", Profile: types.ProfileGPU, GPU: "L4"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.opts
			opts.Image = "im-forksnap"
			opts.RepoURL = "https://github.com/acme/webapp.git"
			opts.SkipRepoClone = true
			box, err := client.Create(ctx, opts)
			if err != nil {
				t.Fatalf("Create error = %v", err)
			}
			if box.RepoURL != "https://github.com/acme/webapp.git" {
				t.Fatalf("box.RepoURL = %q, want repo metadata kept", box.RepoURL)
			}
			sb := fb.sandboxes[box.SandboxID]
			for _, call := range sb.execCalls {
				if strings.Contains(strings.Join(call.cmd, " "), "git clone") {
					t.Fatalf("SkipRepoClone must not run git clone, got exec %v", call.cmd)
				}
			}
		})
	}
}

func TestRepoCloneDir(t *testing.T) {
	cases := map[string]string{
		"https://github.com/acme/webapp.git": "/home/dev/workspace/webapp",
		"git@github.com:acme/ml-models.git":  "/home/dev/workspace/ml-models",
		"https://github.com/":                "/home/dev/workspace",
		"":                                   "/home/dev/workspace",
	}
	for in, want := range cases {
		if got := RepoCloneDir(in); got != want {
			t.Errorf("RepoCloneDir(%q) = %q, want %q", in, got, want)
		}
	}
}
