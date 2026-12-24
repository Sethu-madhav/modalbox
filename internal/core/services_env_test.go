package core

import (
	"context"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// What modalbox-init is told about services decides whether one that is on
// record in the source image or the box's own disk starts.
func TestServicesReachTheSandbox(t *testing.T) {
	for _, profile := range []types.ProfileName{types.ProfileGPU, types.ProfileDev} {
		for name, tc := range map[string]struct {
			services []string
			none     bool
			want     string
			sent     bool
		}{
			"named":             {services: []string{"comfyui"}, want: "comfyui", sent: true},
			"none on purpose":   {none: true, want: noServices, sent: true},
			"nothing said":      {},
			"named despite any": {services: []string{"vllm"}, none: true, want: "vllm", sent: true},
		} {
			fb := newFakeBackend()
			client, err := NewModalClient(&types.Config{}, WithCredentials(&Credentials{TokenID: "ak-test", TokenSecret: "as-test", Source: "env"}), WithLockDir(t.TempDir()), withBackend(fb))
			if err != nil {
				t.Fatal(err)
			}
			opts := types.CreateOpts{Name: "b1", Profile: profile, Image: "im-src", Services: tc.services, NoServices: tc.none}
			if profile == types.ProfileGPU {
				opts.GPU = "L4"
			}
			// Callers resolve the options before Create resolves them again.
			opts, _, err = ResolveCreateOpts(opts)
			if err != nil {
				t.Fatal(err)
			}
			box, err := client.Create(context.Background(), opts)
			if err != nil {
				t.Fatal(err)
			}
			env := fb.createReqs[0].Params.Env
			if box.IsPersistent() {
				calls := fb.sandboxes[box.SandboxID].execCalls
				if len(calls) == 0 {
					t.Fatalf("%s: no bootstrap", name)
				}
				env = calls[0].params.Env
			}
			if got, sent := env["MODALBOX_SERVICES"]; got != tc.want || sent != tc.sent {
				t.Errorf("%s, %s: MODALBOX_SERVICES = %q, sent %v; want %q, %v", profile, name, got, sent, tc.want, tc.sent)
			}
			client.Close()
		}
	}

	// Waking recreates a GPU box from its own disk, which has the record.
	if env := buildBootstrapEnv("", "tok", nil, 3773, types.RuntimeGVisor, nil); len(env) == 0 || env["MODALBOX_AUTH_TOKEN"] != "tok" || env["MODALBOX_PORT"] != "3773" {
		t.Errorf("env = %v", env)
	} else if _, sent := env["MODALBOX_SERVICES"]; sent {
		t.Error("waking a box without known services must not clear the record on its disk")
	}
	if env := buildBootstrapEnv("", "tok", nil, 0, types.RuntimeGVisor, nil); env["MODALBOX_AUTH_TOKEN"] != "tok" {
		t.Errorf("env(port=0) = %v", env)
	} else if _, sent := env["MODALBOX_PORT"]; sent {
		t.Errorf("buildBootstrapEnv(port=0) must omit MODALBOX_PORT, got %q", env["MODALBOX_PORT"])
	}
}
