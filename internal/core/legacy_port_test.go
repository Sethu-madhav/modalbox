package core

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// Boxes from versions with an auth proxy have encrypted_port 3773 on record, and the init.sh on
// their disk may run an auth proxy there that checks the box's token.
func TestWakeKeepsTheAuthProxyPortOfOlderBoxes(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	for name, tc := range map[string]struct {
		box     types.Box
		wantNew bool // the wake starts a new sandbox from the snapshot
	}{
		"persistent, tunnel on record": {box: types.Box{SandboxID: "sx-old", Profile: types.ProfileDev, Runtime: types.RuntimeVM, TunnelURL: "https://stale.modal.host"}},
		"persistent, no tunnel":        {box: types.Box{SandboxID: "sx-old", Profile: types.ProfileDev, Runtime: types.RuntimeVM}},
		"snapshot-backed": {box: types.Box{SandboxID: "sb-old", Profile: types.ProfileGPU, Runtime: types.RuntimeGVisor, GPU: "L4",
			TunnelURL: "https://stale.modal.host", SnapshotImageID: "im-old"}, wantNew: true},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.db")
			st, err := store.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			old := tc.box
			old.Name, old.EncryptedPort, old.AuthToken, old.Services = "old", 3773, "old-token", []string{"t3"}
			old.IdleSecs, old.SessionSecs, old.Status, old.CreatedAt, old.LastActiveAt = 600, 86400, types.StatusPaused, now, now
			if err := st.CreateBox(ctx, &old); err != nil {
				t.Fatal(err)
			}
			_ = st.Close()
			if st, err = store.Open(path); err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			box, err := st.GetBox(ctx, "old")
			if err != nil {
				t.Fatal(err)
			}

			fb := newFakeBackend()
			if !tc.wantNew {
				fb.sandboxes["sx-old"] = &fakeSandbox{id: "sx-old", persistent: true, paused: true, tunnels: map[int]string{3773: "https://fresh.modal.host"}}
			}
			client, err := NewModalClient(&types.Config{}, WithStore(st), WithLockDir(t.TempDir()), withBackend(fb))
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()

			woken, err := client.EnsureRunning(ctx, box)
			if err != nil {
				t.Fatal(err)
			}
			wantURL := "https://fresh.modal.host"
			if tc.wantNew {
				if len(fb.createReqs) != 1 {
					t.Fatalf("creates = %d, want 1", len(fb.createReqs))
				}
				p := fb.createReqs[0].Params
				if !reflect.DeepEqual(p.EncryptedPorts, []int{3773}) {
					t.Errorf("EncryptedPorts = %v, want [3773]", p.EncryptedPorts)
				}
				if p.Env["MODALBOX_PORT"] != "3773" || p.Env["MODALBOX_AUTH_TOKEN"] != "old-token" || p.Env["MODALBOX_SERVICES"] != "t3" {
					t.Errorf("env = %v", p.Env)
				}
				wantURL = "https://" + woken.SandboxID + ".modal.host"
			} else if len(fb.createReqs) != 0 {
				t.Errorf("a persistent box must be resumed, not created again")
			}
			if woken.EncryptedPort != 3773 || woken.AuthToken != "old-token" || woken.TunnelURL != wantURL || woken.TunnelURLForPort(3773) != wantURL {
				t.Errorf("woken: port %d, token %q, tunnel %q %v; want tunnel %q", woken.EncryptedPort, woken.AuthToken, woken.TunnelURL, woken.TunnelURLs, wantURL)
			}
		})
	}
}
