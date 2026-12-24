package core

import (
	"context"
	"strings"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// A persistent sandbox starts before it has its configuration. Its command has
// an id that is not the one on record in the image it was created from.
func TestPersistentSandboxCommandHasTheIDOfItsConfig(t *testing.T) {
	fb := newFakeBackend()
	client, err := NewModalClient(&types.Config{}, WithCredentials(&Credentials{TokenID: "ak-test", TokenSecret: "as-test", Source: "env"}), WithLockDir(t.TempDir()), withBackend(fb))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	seen := map[string]bool{}
	for i, name := range []string{"b1", "b2"} {
		box, err := client.Create(context.Background(), types.CreateOpts{Name: name, Profile: types.ProfileDev, Image: "im-src", Services: []string{"comfyui"}})
		if err != nil {
			t.Fatal(err)
		}
		cmd := fb.createReqs[i].Params.Command
		if len(cmd) != 2 || cmd[0] != modalboxInitPath {
			t.Fatalf("command = %v", cmd)
		}
		id, ok := strings.CutPrefix(cmd[1], "--box-id=")
		if !ok || id == "" || seen[id] {
			t.Errorf("command = %v, want an id of its own", cmd)
		}
		seen[id] = true
		if got := fb.sandboxes[box.SandboxID].execCalls[0].params.Env["MODALBOX_BOX_ID"]; got != id {
			t.Errorf("bootstrap has id %q, the command %q", got, id)
		}
	}
}
