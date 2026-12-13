package proxy

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestTailscaleServeCommand(t *testing.T) {
	tests := []struct {
		name string
		addr string
		want []string
	}{
		{
			name: "host and port",
			addr: "127.0.0.1:4321",
			want: []string{"tailscale", "serve", "--bg", "http://127.0.0.1:4321"},
		},
		{
			name: "empty defaults to DefaultProxyAddr",
			addr: "",
			want: []string{"tailscale", "serve", "--bg", "http://127.0.0.1:4321"},
		},
		{
			name: "colon port normalized",
			addr: ":8443",
			want: []string{"tailscale", "serve", "--bg", "http://127.0.0.1:8443"},
		},
		{
			name: "already has http scheme",
			addr: "http://127.0.0.1:9999",
			want: []string{"tailscale", "serve", "--bg", "http://127.0.0.1:9999"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := TailscaleServeCommand(tc.addr)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("TailscaleServeCommand(%q) = %v, want %v", tc.addr, got, tc.want)
			}
		})
	}
}

func TestParseTailscaleStatusJSON(t *testing.T) {
	t.Run("prefers Self.DNSName and strips trailing dot", func(t *testing.T) {
		raw := []byte(`{
			"Self": {"DNSName": "mac-mini.tail1234.ts.net."},
			"MagicDNSSuffix": "tail1234.ts.net"
		}`)
		got, err := ParseTailscaleStatusJSON(raw)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got != "mac-mini.tail1234.ts.net" {
			t.Fatalf("got %q, want %q", got, "mac-mini.tail1234.ts.net")
		}
	})

	t.Run("falls back to MagicDNSSuffix", func(t *testing.T) {
		raw := []byte(`{
			"Self": {"DNSName": ""},
			"MagicDNSSuffix": "tail9999.ts.net."
		}`)
		got, err := ParseTailscaleStatusJSON(raw)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got != "tail9999.ts.net" {
			t.Fatalf("got %q, want %q", got, "tail9999.ts.net")
		}
	})

	t.Run("errors when neither field present", func(t *testing.T) {
		if _, err := ParseTailscaleStatusJSON([]byte(`{"Self":{}}`)); err == nil {
			t.Fatal("expected error for missing DNS fields")
		}
	})

	t.Run("errors on invalid JSON", func(t *testing.T) {
		if _, err := ParseTailscaleStatusJSON([]byte(`not-json`)); err == nil {
			t.Fatal("expected error for invalid JSON")
		}
	})
}

func TestDetectTailscaleDomainAndSetupServe(t *testing.T) {
	var invoked [][]string
	restore := SetCommandRunner(func(_ context.Context, name string, args ...string) ([]byte, error) {
		cmd := append([]string{name}, args...)
		invoked = append(invoked, cmd)
		if name == "tailscale" && len(args) >= 2 && args[0] == "serve" {
			return []byte("Available within your tailnet\n"), nil
		}
		if name == "tailscale" && len(args) >= 2 && args[0] == "status" && args[1] == "--json" {
			return []byte(`{"Self":{"DNSName":"hub.my-tailnet.ts.net."},"MagicDNSSuffix":"my-tailnet.ts.net"}`), nil
		}
		return nil, errors.New("unexpected command")
	})
	defer restore()

	domain, err := DetectTailscaleDomain(context.Background())
	if err != nil {
		t.Fatalf("DetectTailscaleDomain: %v", err)
	}
	if domain != "hub.my-tailnet.ts.net" {
		t.Fatalf("DetectTailscaleDomain = %q, want %q", domain, "hub.my-tailnet.ts.net")
	}

	invoked = nil
	domain, err = SetupTailscaleServe(context.Background(), "127.0.0.1:4321")
	if err != nil {
		t.Fatalf("SetupTailscaleServe: %v", err)
	}
	if domain != "hub.my-tailnet.ts.net" {
		t.Fatalf("SetupTailscaleServe domain = %q, want %q", domain, "hub.my-tailnet.ts.net")
	}
	wantCmds := [][]string{
		{"tailscale", "serve", "--bg", "http://127.0.0.1:4321"},
		{"tailscale", "status", "--json"},
	}
	if !reflect.DeepEqual(invoked, wantCmds) {
		t.Fatalf("invoked commands = %v, want %v", invoked, wantCmds)
	}
}

func TestRenderLaunchdPlist(t *testing.T) {
	stateDir := "/tmp/modalbox-state"
	plist := RenderLaunchdPlist("/usr/local/bin/modalbox", "127.0.0.1:4321", true, stateDir)

	// Verify well-formed XML via encoding/xml decoder.
	dec := xml.NewDecoder(strings.NewReader(plist))
	for {
		_, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("rendered plist is not valid XML: %v\n%s", err, plist)
		}
	}

	requiredSnippets := []string{
		"<string>com.modalbox.serve</string>",
		"<string>/usr/local/bin/modalbox</string>",
		"<string>serve</string>",
		"<string>--addr</string>",
		"<string>127.0.0.1:4321</string>",
		"<string>--tailscale</string>",
		"<key>EnvironmentVariables</key>",
		"<key>PATH</key>",
		"<string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>",
		"<key>RunAtLoad</key>",
		"<key>KeepAlive</key>",
		"<string>" + filepath.Join(stateDir, "serve.log") + "</string>",
	}
	for _, s := range requiredSnippets {
		if !strings.Contains(plist, s) {
			t.Errorf("plist missing expected snippet %q:\n%s", s, plist)
		}
	}

	noTS := RenderLaunchdPlist("/usr/local/bin/modalbox", "127.0.0.1:4321", false, stateDir)
	if strings.Contains(noTS, "--tailscale") {
		t.Errorf("expected --tailscale omitted when tailscale=false:\n%s", noTS)
	}
}

func TestInstallLaunchdToPath(t *testing.T) {
	tmp := t.TempDir()
	plistPath := filepath.Join(tmp, "LaunchAgents", "com.modalbox.serve.plist")
	stateDir := filepath.Join(tmp, "state")

	if err := InstallLaunchdToPath(plistPath, "/opt/bin/modalbox", "127.0.0.1:4321", true, stateDir); err != nil {
		t.Fatalf("InstallLaunchdToPath: %v", err)
	}

	info, err := os.Stat(plistPath)
	if err != nil {
		t.Fatalf("stat plist: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o644 {
		t.Fatalf("plist mode = %o, want 0644", perm)
	}

	data, err := os.ReadFile(plistPath)
	if err != nil {
		t.Fatalf("read plist: %v", err)
	}
	if !strings.Contains(string(data), "com.modalbox.serve") {
		t.Fatalf("unexpected plist contents:\n%s", string(data))
	}

	// Verify state directory was created as well.
	if _, err := os.Stat(stateDir); err != nil {
		t.Fatalf("expected stateDir to be created: %v", err)
	}

	// Verify atomic overwrite updates content cleanly.
	if err := InstallLaunchdToPath(plistPath, "/opt/bin/modalbox", "127.0.0.1:5555", false, stateDir); err != nil {
		t.Fatalf("second InstallLaunchdToPath: %v", err)
	}
	data, err = os.ReadFile(plistPath)
	if err != nil {
		t.Fatalf("read updated plist: %v", err)
	}
	if !strings.Contains(string(data), "127.0.0.1:5555") || strings.Contains(string(data), "--tailscale") {
		t.Fatalf("plist was not updated properly:\n%s", string(data))
	}
}
