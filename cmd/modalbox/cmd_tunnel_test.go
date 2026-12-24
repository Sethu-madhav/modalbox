package main

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func TestSSHLocalForwardValidation(t *testing.T) {
	valid := []string{
		"8188:127.0.0.1:8188",
		"1:localhost:65535",
		"127.0.0.1:8188:127.0.0.1:8188",
		"0.0.0.0:3000:127.0.0.1:8080",
		"localhost:8080:localhost:8080",
		"[::1]:8188:127.0.0.1:8188",
		"[::1]:8188:[::1]:8188",
		"8188:[::1]:8188",
		":8188:127.0.0.1:8188",
		"*:8188:127.0.0.1:8188",
		"127.0.0.1:8080:app_1.internal:80",
	}
	for _, spec := range valid {
		if err := validateSSHLocalForward(spec); err != nil {
			t.Errorf("validateSSHLocalForward(%q) unexpected error: %v", spec, err)
		}
	}

	invalid := []struct {
		name string
		spec string
	}{
		{"empty", ""},
		{"leading dash injection", "-oProxyCommand=id"},
		{"leading dash with colons", "-8080:127.0.0.1:8080"},
		{"missing parts", "8080:127.0.0.1"},
		{"single port", "8080"},
		{"too many parts", "127.0.0.1:8080:127.0.0.1:8080:extra"},
		{"unbracketed ipv6 bind", "::1:8080:127.0.0.1:8080"},
		{"unclosed bracket", "[::1:8080:127.0.0.1:8080"},
		{"unmatched close bracket", "::1]:8080:127.0.0.1:8080"},
		{"junk after close bracket", "[::1]foo:8080:127.0.0.1:8080"},
		{"bracket mid-field", "foo[::1]:8080:127.0.0.1:8080"},
		{"bracketed ipv4", "[127.0.0.1]:8080:127.0.0.1:8080"},
		{"empty brackets", "[]:8080:127.0.0.1:8080"},
		{"local port zero", "0:127.0.0.1:8080"},
		{"local port overflow", "65536:127.0.0.1:8080"},
		{"local port leading zero", "08080:127.0.0.1:8080"},
		{"local port non-numeric", "http:127.0.0.1:8080"},
		{"local port plus sign", "+8080:127.0.0.1:8080"},
		{"target port zero", "8080:127.0.0.1:0"},
		{"target port overflow", "8080:127.0.0.1:65536"},
		{"target port negative", "8080:127.0.0.1:-80"},
		{"empty target host", "8080::8080"},
		{"target host leading dash", "8080:-evil:8080"},
		{"target host slash", "8080:/tmp/sock:8080"},
		{"bind unix socket", "/tmp/sock:8080:127.0.0.1:8080"},
		{"space in spec", "8080:127.0.0.1:8080 "},
		{"leading space", " 8080:127.0.0.1:8080"},
		{"tab in spec", "8080:\t127.0.0.1:8080"},
		{"newline control char", "8080:127.0.0.1:8080\n"},
		{"nul control char", "8080:127.0.0.1:8080\x00"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateSSHLocalForward(tc.spec); err == nil {
				t.Errorf("validateSSHLocalForward(%q) expected error, got nil", tc.spec)
			}
		})
	}
}

func TestSSHLocalForwardFlagParsingAndBuildArgs(t *testing.T) {
	// Repeatable -L and --local-forward with -A before <name>, preserving remote flags.
	sshCmd := newSSHCmd()
	if err := sshCmd.ParseFlags([]string{
		"-A",
		"-L", "8188:127.0.0.1:8188",
		"--local-forward", "[::1]:6006:127.0.0.1:6006",
		"studio",
		"ls", "-L", "-la",
	}); err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	fwdAgent, _ := sshCmd.Flags().GetBool("forward-agent")
	if !fwdAgent {
		t.Errorf("expected forward-agent=true")
	}
	forwards, _ := sshCmd.Flags().GetStringArray("local-forward")
	wantForwards := []string{"8188:127.0.0.1:8188", "[::1]:6006:127.0.0.1:6006"}
	if !reflect.DeepEqual(forwards, wantForwards) {
		t.Errorf("local-forward = %v, want %v", forwards, wantForwards)
	}
	wantArgs := []string{"studio", "ls", "-L", "-la"}
	if !reflect.DeepEqual(sshCmd.Flags().Args(), wantArgs) {
		t.Errorf("args = %v, want %v", sshCmd.Flags().Args(), wantArgs)
	}

	// buildSSHArgs ordering: -A, then each -L <spec>, then modalbox-<name>, then remoteArgs.
	got := buildSSHArgs("studio", []string{"ls", "-la"}, true, wantForwards...)
	want := []string{
		"-A",
		"-L", "8188:127.0.0.1:8188",
		"-L", "[::1]:6006:127.0.0.1:6006",
		"modalbox-studio",
		"ls", "-la",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("buildSSHArgs = %v, want %v", got, want)
	}

	// Backwards-compatible 3-arg call with no forwards.
	gotNoFwd := buildSSHArgs("dev1", nil, false)
	if !reflect.DeepEqual(gotNoFwd, []string{"modalbox-dev1"}) {
		t.Errorf("buildSSHArgs(no forwards) = %v, want [modalbox-dev1]", gotNoFwd)
	}

	// Invalid -L fails before executing ssh.
	root := newRootCmd()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetArgs([]string{"ssh", "-L", "-oProxyCommand=id", "studio"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "invalid -L forward spec") {
		t.Errorf("expected invalid -L error, got %v", err)
	}
}

func TestTunnelBindNormalization(t *testing.T) {
	tests := []struct {
		raw     string
		want    string
		wantErr bool
	}{
		{raw: "127.0.0.1", want: "127.0.0.1"},
		{raw: "0.0.0.0", want: "0.0.0.0"},
		{raw: "localhost", want: "localhost"},
		{raw: "LOCALHOST", want: "localhost"},
		{raw: "::1", want: "[::1]"},
		{raw: "[::1]", want: "[::1]"},
		{raw: "::", want: "[::]"},
		{raw: "[0:0::1]", want: "[::1]"},
		{raw: "192.168.1.10", want: "192.168.1.10"},
		{raw: "", wantErr: true},
		{raw: "-oProxyCommand=id", wantErr: true},
		{raw: "127.0.0.1 ", wantErr: true},
		{raw: " 127.0.0.1", wantErr: true},
		{raw: "127.0.0.1\n", wantErr: true},
		{raw: "example.com", wantErr: true},
		{raw: "my-host", wantErr: true},
		{raw: "[127.0.0.1]", wantErr: true},
		{raw: "[::1", wantErr: true},
		{raw: "::1]", wantErr: true},
		{raw: "[]", wantErr: true},
	}

	for _, tc := range tests {
		got, err := normalizeTunnelBind(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Errorf("normalizeTunnelBind(%q) expected error, got %q", tc.raw, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("normalizeTunnelBind(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if got != tc.want {
			t.Errorf("normalizeTunnelBind(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestTunnelPortSpecParsing(t *testing.T) {
	valid := []struct {
		raw  string
		want tunnelPortSpec
	}{
		{raw: "8188", want: tunnelPortSpec{Local: 8188, Remote: 8188}},
		{raw: "1", want: tunnelPortSpec{Local: 1, Remote: 1}},
		{raw: "65535", want: tunnelPortSpec{Local: 65535, Remote: 65535}},
		{raw: "3000:8080", want: tunnelPortSpec{Local: 3000, Remote: 8080}},
		{raw: "1:65535", want: tunnelPortSpec{Local: 1, Remote: 65535}},
	}
	for _, tc := range valid {
		got, err := parseTunnelPortSpec(tc.raw)
		if err != nil {
			t.Errorf("parseTunnelPortSpec(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if got != tc.want {
			t.Errorf("parseTunnelPortSpec(%q) = %+v, want %+v", tc.raw, got, tc.want)
		}
	}

	invalid := []string{
		"",
		"0",
		"65536",
		"-80",
		"+80",
		"08080",
		"http",
		"3000:",
		":8080",
		"3000:0",
		"0:8080",
		"3000:65536",
		"3000:08080",
		"127.0.0.1:3000:8080",
		"3000:8080:9090",
		"3000 ",
		" 3000",
		"3000\n",
	}
	for _, raw := range invalid {
		if got, err := parseTunnelPortSpec(raw); err == nil {
			t.Errorf("parseTunnelPortSpec(%q) expected error, got %+v", raw, got)
		}
	}

	// Duplicate local ports must fail fast even if remote ports differ.
	if _, err := parseTunnelPortSpecs([]string{"8188", "8188:9000"}); err == nil || !strings.Contains(err.Error(), "duplicate local port 8188") {
		t.Errorf("expected duplicate local port error, got %v", err)
	}

	// Distinct local ports mapping to the same remote port are allowed.
	specs, err := parseTunnelPortSpecs([]string{"8188:8080", "8189:8080"})
	if err != nil {
		t.Fatalf("parseTunnelPortSpecs distinct local ports: %v", err)
	}
	wantSpecs := []tunnelPortSpec{{Local: 8188, Remote: 8080}, {Local: 8189, Remote: 8080}}
	if !reflect.DeepEqual(specs, wantSpecs) {
		t.Errorf("parseTunnelPortSpecs = %+v, want %+v", specs, wantSpecs)
	}
}

func TestTunnelBuildSSHArgsAndBanner(t *testing.T) {
	// Single port, default IPv4 loopback.
	single := []tunnelPortSpec{{Local: 8188, Remote: 8188}}
	gotSingle := buildTunnelSSHArgs("studio", "127.0.0.1", single)
	wantSingle := []string{
		"-N", "-o", "ExitOnForwardFailure=yes",
		"-L", "127.0.0.1:8188:127.0.0.1:8188",
		"modalbox-studio",
	}
	if !reflect.DeepEqual(gotSingle, wantSingle) {
		t.Errorf("buildTunnelSSHArgs single = %v, want %v", gotSingle, wantSingle)
	}

	bannerSingle := formatTunnelBanner("studio", "127.0.0.1", single)
	wantBannerSingle := "Forwarding http://127.0.0.1:8188 -> modalbox-studio:8188 (Ctrl-C to stop)\n"
	if bannerSingle != wantBannerSingle {
		t.Errorf("formatTunnelBanner single = %q, want %q", bannerSingle, wantBannerSingle)
	}

	// Multiple ports, IPv6 loopback.
	multi := []tunnelPortSpec{
		{Local: 8188, Remote: 8188},
		{Local: 3000, Remote: 8080},
	}
	gotMulti := buildTunnelSSHArgs("studio", "[::1]", multi)
	wantMulti := []string{
		"-N", "-o", "ExitOnForwardFailure=yes",
		"-L", "[::1]:8188:127.0.0.1:8188",
		"-L", "[::1]:3000:127.0.0.1:8080",
		"modalbox-studio",
	}
	if !reflect.DeepEqual(gotMulti, wantMulti) {
		t.Errorf("buildTunnelSSHArgs multi = %v, want %v", gotMulti, wantMulti)
	}

	bannerMulti := formatTunnelBanner("studio", "[::1]", multi)
	wantBannerMulti := "Forwarding http://[::1]:8188 -> modalbox-studio:8188\n" +
		"Forwarding http://[::1]:3000 -> modalbox-studio:8080\n" +
		"Press Ctrl-C to stop.\n"
	if bannerMulti != wantBannerMulti {
		t.Errorf("formatTunnelBanner multi = %q, want %q", bannerMulti, wantBannerMulti)
	}
}

func TestTunnelAndSSHRegistrationAndHelp(t *testing.T) {
	root := newRootCmd()

	tunnelCmd, _, err := root.Find([]string{"tunnel"})
	if err != nil || tunnelCmd.Name() != "tunnel" {
		t.Fatalf("root.Find(tunnel) failed: cmd=%v err=%v", tunnelCmd, err)
	}
	if bindFlag := tunnelCmd.Flags().Lookup("bind"); bindFlag == nil || bindFlag.DefValue != "127.0.0.1" {
		t.Errorf("tunnel --bind flag = %v, want default 127.0.0.1", bindFlag)
	}

	sshCmd, _, err := root.Find([]string{"ssh"})
	if err != nil || sshCmd.Name() != "ssh" {
		t.Fatalf("root.Find(ssh) failed: cmd=%v err=%v", sshCmd, err)
	}
	if sshCmd.Flags().Lookup("local-forward") == nil || sshCmd.Flags().ShorthandLookup("L") == nil {
		t.Errorf("ssh command missing -L / --local-forward flag")
	}

	// Verify --help output for tunnel and ssh.
	var tunnelHelp bytes.Buffer
	helpRoot1 := newRootCmd()
	helpRoot1.SetOut(&tunnelHelp)
	helpRoot1.SetErr(&tunnelHelp)
	helpRoot1.SetArgs([]string{"tunnel", "--help"})
	if err := helpRoot1.Execute(); err != nil {
		t.Fatalf("modalbox tunnel --help failed: %v", err)
	}
	for _, want := range []string{"tunnel <name> <port...>", "--bind", "127.0.0.1", "<local>:<remote>"} {
		if !strings.Contains(tunnelHelp.String(), want) {
			t.Errorf("tunnel --help missing %q\nOutput:\n%s", want, tunnelHelp.String())
		}
	}

	var sshHelp bytes.Buffer
	helpRoot2 := newRootCmd()
	helpRoot2.SetOut(&sshHelp)
	helpRoot2.SetErr(&sshHelp)
	helpRoot2.SetArgs([]string{"ssh", "--help"})
	if err := helpRoot2.Execute(); err != nil {
		t.Fatalf("modalbox ssh --help failed: %v", err)
	}
	for _, want := range []string{"-L, --local-forward", "-A, --forward-agent"} {
		if !strings.Contains(sshHelp.String(), want) {
			t.Errorf("ssh --help missing %q\nOutput:\n%s", want, sshHelp.String())
		}
	}

	// Verify tunnel rejects missing port args and invalid box/bind/port before launching ssh.
	for _, argv := range [][]string{
		{"tunnel", "studio"},
		{"tunnel", "bad box", "8188"},
		{"tunnel", "studio", "8188", "--bind", "-oEvil"},
		{"tunnel", "studio", "99999"},
		{"tunnel", "studio", "8188", "8188:9000"},
	} {
		c := newRootCmd()
		var out bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&out)
		c.SetArgs(argv)
		if err := c.Execute(); err == nil {
			t.Errorf("modalbox %v expected validation error, got nil", argv)
		}
	}
}

func TestTunnelMissingSSHPrintsNoBanner(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	c := newRootCmd()
	var stdout, stderr bytes.Buffer
	c.SetOut(&stdout)
	c.SetErr(&stderr)
	c.SetArgs([]string{"tunnel", "studio", "8188"})

	err := c.Execute()
	if err == nil || !strings.Contains(err.Error(), "ssh binary not found on PATH") {
		t.Fatalf("expected ssh not found error, got: %v", err)
	}
	if stdout.Len() != 0 {
		t.Errorf("expected no forwarding banner on stdout when ssh is missing, got: %q", stdout.String())
	}
}
