package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/ssh"
	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func portTestBox(edit func(*types.Box)) *types.Box {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	b := &types.Box{Name: "api", SandboxID: "sx-api", Profile: types.ProfileDev, Runtime: types.RuntimeVM,
		IdleSecs: 1800, SessionSecs: 86400, AuthToken: "secret-tok", Status: types.StatusRunning, CreatedAt: now, LastActiveAt: now}
	edit(b)
	return b
}

func noPorts(*types.Box) {}

func previewPorts(b *types.Box) {
	b.ExtraPorts = []int{3000, 8000}
	b.TunnelURLs = map[int]string{3000: "https://p3000.modal.host"}
}

func legacyT3(b *types.Box) {
	b.EncryptedPort = 3773
	b.TunnelURL = "https://primary.modal.host"
	b.Services = []string{"t3"}
}

func legacyPlain(b *types.Box) {
	legacyT3(b)
	b.Services = nil
}

func checkText(t *testing.T, out string, want, not []string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("missing %q in:\n%s", w, out)
		}
	}
	for _, n := range not {
		if strings.Contains(out, n) {
			t.Errorf("unexpected %q in:\n%s", n, out)
		}
	}
}

func TestStatusAndUpShowPortsAndWhoCanReachThem(t *testing.T) {
	local := &types.Config{ProxyAddr: "127.0.0.1:4321"}
	const (
		public      = "Public tunnel URLs: anyone who has one can reach that port"
		guarded     = "The tunnel of port 3773 asks for the box's token"
		privateHint = "modalbox tunnel api <port>"
	)

	for name, tc := range map[string]struct {
		edit            func(*types.Box)
		status, up, not []string
	}{
		"no ports": {
			edit: noPorts,
			not:  []string{"Proxy URL:", "Tunnel URL:", "HTTPS/WSS:", "Ports:", "Previews:", public, guarded, "localhost:4321"},
		},
		"preview ports": {
			edit:   previewPorts,
			status: []string{"Ports:", "PORT", "TUNNEL URL", "TUNNEL ACCESS", "3000", "https://p3000.modal.host", "8000", "public", public, privateHint},
			up:     []string{"Ports:", ":3000 -> https://p3000.modal.host (private: modalbox tunnel api 3000)", ":8000 (private: modalbox tunnel api 8000)", public, privateHint},
			not:    []string{"Proxy URL:", "PROXY URL", "Tunnel URL:", "HTTPS/WSS:", guarded, "localhost:4321"},
		},
		"older box with t3": {
			edit:   legacyT3,
			status: []string{"Tunnel URL:   https://primary.modal.host", "3773", "box token", guarded, privateHint},
			up:     []string{"Tunnel URL:  https://primary.modal.host", guarded, privateHint},
			not:    []string{"Proxy URL:", "PROXY URL", "HTTPS/WSS:", public, "localhost:4321"},
		},
		"older box without t3": {
			edit:   legacyPlain,
			status: []string{"Tunnel URL:   https://primary.modal.host", "public", public, privateHint},
			up:     []string{"Tunnel URL:  https://primary.modal.host", public, privateHint},
			not:    []string{"Proxy URL:", "PROXY URL", "HTTPS/WSS:", guarded, "box token", "localhost:4321"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			box := portTestBox(tc.edit)
			not := append([]string{"modalbox pair", "modalbox ports", "secret-tok"}, tc.not...)
			var status, up bytes.Buffer
			if err := renderBoxStatus(&status, box, nil, local, false, box.CreatedAt); err != nil {
				t.Fatal(err)
			}
			checkText(t, status.String(), append([]string{"SSH Host:     modalbox-api", "Connect:      modalbox ssh api  (or: ssh modalbox-api)"}, tc.status...), not)
			renderUpSummary(&up, box, local)
			checkText(t, up.String(), append([]string{"modalbox ssh api"}, tc.up...), not)
		})
	}
}

func TestStatusJSONPorts(t *testing.T) {
	cfg := &types.Config{}
	render := func(edit func(*types.Box)) (map[string]json.RawMessage, []statusPortEntry) {
		t.Helper()
		var buf bytes.Buffer
		box := portTestBox(edit)
		if err := renderBoxStatus(&buf, box, nil, cfg, true, box.CreatedAt); err != nil {
			t.Fatal(err)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(buf.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		var ports []statusPortEntry
		if raw["ports"] != nil {
			if err := json.Unmarshal(raw["ports"], &ports); err != nil {
				t.Fatal(err)
			}
		}
		return raw, ports
	}

	raw, _ := render(noPorts)
	if raw["ports"] != nil || raw["proxy_url"] != nil || string(raw["ssh_host"]) != `"modalbox-api"` {
		t.Errorf("no ports: %v", raw)
	}

	raw, ports := render(previewPorts)
	want := []statusPortEntry{
		{Port: 3000, TunnelURL: "https://p3000.modal.host", TunnelAccess: accessPublic},
		{Port: 8000, TunnelAccess: accessPublic},
	}
	if raw["proxy_url"] != nil || len(ports) != 2 || ports[0] != want[0] || ports[1] != want[1] {
		t.Errorf("preview ports: proxy_url %s, ports %+v", raw["proxy_url"], ports)
	}

	raw, ports = render(legacyT3)
	if raw["proxy_url"] != nil || len(ports) != 1 || ports[0].Port != 3773 ||
		ports[0].TunnelURL != "https://primary.modal.host" || ports[0].TunnelAccess != accessBoxToken {
		t.Errorf("older box: proxy_url %s, ports %+v", raw["proxy_url"], ports)
	}
}

func TestStatusCommandShowsPorts(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	t.Setenv("MODALBOX_DIR", stateDir)
	t.Setenv("MODALBOX_HUB", "")
	t.Setenv("HOME", t.TempDir()) // no Modal credentials
	t.Setenv("MODAL_TOKEN_ID", "")
	t.Setenv("MODAL_TOKEN_SECRET", "")
	st, err := store.Open(filepath.Join(stateDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateBox(context.Background(), portTestBox(previewPorts)); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	cmd := newRootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"status", "api"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	checkText(t, out.String(), []string{"3000", "https://p3000.modal.host", "modalbox tunnel api <port>"}, []string{"PROXY URL", "localhost:4321"})
}

func TestPortHelpSaysTunnelsArePublic(t *testing.T) {
	root := newRootCmd()
	for _, name := range []string{"up", "run"} {
		cmd, _, err := root.Find([]string{name})
		if err != nil {
			t.Fatal(err)
		}
		if usage := cmd.Flags().Lookup("port").Usage; !strings.Contains(usage, "public") || !strings.Contains(usage, "without logging in") {
			t.Errorf("%s --port: %q", name, usage)
		}
	}
}

// Every released version wrote `ssh-proxy %h`. --ws was only ever added by hand.
func TestExistingSSHConfigEntriesStillWork(t *testing.T) {
	block := ssh.RenderSSHConfigBlock(ssh.ConfigBlockOptions{BinaryPath: "/usr/local/bin/modalbox"})
	if !strings.Contains(block, "ProxyCommand /usr/local/bin/modalbox ssh-proxy %h\n") {
		t.Fatalf("the ProxyCommand changed:\n%s", block)
	}
	for _, args := range [][]string{{"modalbox-api"}, {"-v", "modalbox-api"}, {"--ws", "modalbox-api"}, {"modalbox-api", "--ws"}} {
		cmd, rest, err := newRootCmd().Find(append([]string{"ssh-proxy"}, args...))
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		cmd.SetOut(&out)
		if err := cmd.ParseFlags(rest); err != nil {
			t.Errorf("%v: %v", args, err)
		}
		if err := cmd.ValidateArgs(cmd.Flags().Args()); err != nil || out.Len() != 0 {
			t.Errorf("%v: err %v, stdout %q", args, err, out.String())
		}
		if !cmd.Hidden || !cmd.Flags().Lookup("ws").Hidden {
			t.Error("ssh-proxy and --ws must be hidden")
		}
	}
}
