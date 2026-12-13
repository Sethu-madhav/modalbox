package ssh

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestRenderSSHConfigBlock(t *testing.T) {
	t.Run("defaults without identity file", func(t *testing.T) {
		block := RenderSSHConfigBlock(ConfigBlockOptions{
			BinaryPath: "/opt/homebrew/bin/modalbox",
		})

		mustContain := []string{
			"# BEGIN modalbox\n",
			"Host modalbox-*\n",
			"  User dev\n",
			"  ProxyCommand /opt/homebrew/bin/modalbox ssh-proxy %h\n",
			"  ServerAliveInterval 30\n",
			"  ServerAliveCountMax 3\n",
			"  ControlMaster auto\n",
			"  ControlPersist 60s\n",
			"  ControlPath ~/.modalbox/cm-%C\n",
			"  StrictHostKeyChecking accept-new\n",
			"  UserKnownHostsFile ~/.modalbox/known_hosts\n",
			"# END modalbox\n",
		}
		for _, want := range mustContain {
			if !strings.Contains(block, want) {
				t.Errorf("rendered block missing %q\nfull block:\n%s", want, block)
			}
		}
		if strings.Contains(block, "IdentityFile") {
			t.Errorf("block should omit IdentityFile when empty:\n%s", block)
		}
		if strings.Contains(block, "IdentitiesOnly") {
			t.Errorf("block should omit IdentitiesOnly when IdentityFile is empty:\n%s", block)
		}
		if strings.Contains(block, "ForwardAgent") {
			t.Errorf("block should omit ForwardAgent when ForwardAgent is false:\n%s", block)
		}
	})

	t.Run("with spaces in binary path and identity file", func(t *testing.T) {
		block := RenderSSHConfigBlock(ConfigBlockOptions{
			BinaryPath:     "/Applications/My Tools/modalbox",
			IdentityFile:   "/Users/alice smith/.modalbox/id_ed25519",
			KnownHostsPath: "/Users/alice smith/.modalbox/known_hosts",
			User:           "ubuntu",
		})

		if !strings.Contains(block, `  User ubuntu`+"\n") {
			t.Errorf("expected custom user ubuntu in:\n%s", block)
		}
		if !strings.Contains(block, `  ProxyCommand "/Applications/My Tools/modalbox" ssh-proxy %h`+"\n") {
			t.Errorf("expected safely quoted binary path in:\n%s", block)
		}
		if !strings.Contains(block, `  UserKnownHostsFile "/Users/alice smith/.modalbox/known_hosts"`+"\n") {
			t.Errorf("expected quoted UserKnownHostsFile in:\n%s", block)
		}
		if !strings.Contains(block, `  IdentityFile "/Users/alice smith/.modalbox/id_ed25519"`+"\n") {
			t.Errorf("expected quoted IdentityFile in:\n%s", block)
		}
		if !strings.Contains(block, "  IdentitiesOnly yes\n") {
			t.Errorf("expected IdentitiesOnly yes in:\n%s", block)
		}
	})

	t.Run("custom ControlPath plain and with spaces", func(t *testing.T) {
		plain := RenderSSHConfigBlock(ConfigBlockOptions{
			BinaryPath:  "/opt/homebrew/bin/modalbox",
			ControlPath: "/var/tmp/modalbox/cm-%C",
		})
		if !strings.Contains(plain, "  ControlPath /var/tmp/modalbox/cm-%C\n") {
			t.Errorf("expected custom unquoted ControlPath in:\n%s", plain)
		}

		spaced := RenderSSHConfigBlock(ConfigBlockOptions{
			BinaryPath:  "/opt/homebrew/bin/modalbox",
			ControlPath: "/Users/alice smith/.modalbox/cm-%C",
		})
		if !strings.Contains(spaced, `  ControlPath "/Users/alice smith/.modalbox/cm-%C"`+"\n") {
			t.Errorf("expected quoted ControlPath with spaces in:\n%s", spaced)
		}
	})

	t.Run("validated by real OpenSSH ssh -G when available", func(t *testing.T) {
		sshBin, err := exec.LookPath("ssh")
		if err != nil {
			t.Skip("ssh binary not found in PATH")
		}
		tmpDir := t.TempDir()
		cfgPath := filepath.Join(tmpDir, "ssh_config")
		customControlPath := filepath.Join(tmpDir, "dir with space", "cm-%C")
		opts := ConfigBlockOptions{
			BinaryPath:     "/Applications/My Tools/modalbox",
			IdentityFile:   filepath.Join(tmpDir, "id_ed25519"),
			KnownHostsPath: filepath.Join(tmpDir, "known_hosts"),
			ControlPath:    customControlPath,
			User:           "dev",
		}
		if err := UpdateSSHConfig(cfgPath, opts); err != nil {
			t.Fatalf("UpdateSSHConfig failed: %v", err)
		}

		cmd := exec.Command(sshBin, "-G", "-F", cfgPath, "modalbox-api")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("ssh -G failed: %v\noutput:\n%s", err, string(out))
		}
		text := string(out)
		for _, want := range []string{
			"user dev\n",
			`proxycommand "/Applications/My Tools/modalbox" ssh-proxy %h` + "\n",
			"controlmaster auto\n",
			"controlpath " + filepath.Join(tmpDir, "dir with space", "cm-"),
			"stricthostkeychecking accept-new\n",
			"identitiesonly yes\n",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("ssh -G output missing %q\nfull output:\n%s", want, text)
			}
		}
	})
}

func TestUpdateSSHConfigIdempotent(t *testing.T) {
	t.Run("fresh file creates parent dir 0700 and file 0600", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "nested", ".ssh")
		cfgPath := filepath.Join(dir, "config")

		found, err := CheckSSHConfig(cfgPath)
		if err != nil {
			t.Fatalf("CheckSSHConfig on missing file error: %v", err)
		}
		if found {
			t.Fatalf("CheckSSHConfig on missing file = true; want false")
		}

		opts := ConfigBlockOptions{
			BinaryPath:     "/usr/local/bin/modalbox",
			IdentityFile:   "~/.modalbox/id_ed25519",
			KnownHostsPath: "~/.modalbox/known_hosts",
		}
		if err := UpdateSSHConfig(cfgPath, opts); err != nil {
			t.Fatalf("first UpdateSSHConfig failed: %v", err)
		}

		dirInfo, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat parent dir: %v", err)
		}
		if perm := dirInfo.Mode().Perm(); perm != 0o700 {
			t.Errorf("parent dir perm = %o; want 0700", perm)
		}

		fileInfo, err := os.Stat(cfgPath)
		if err != nil {
			t.Fatalf("stat config file: %v", err)
		}
		if perm := fileInfo.Mode().Perm(); perm != 0o600 {
			t.Errorf("config file perm = %o; want 0600", perm)
		}

		firstBytes, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf("read config: %v", err)
		}

		// Second call must produce byte-for-byte identical output.
		if err := UpdateSSHConfig(cfgPath, opts); err != nil {
			t.Fatalf("second UpdateSSHConfig failed: %v", err)
		}
		secondBytes, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf("read config after second call: %v", err)
		}
		if !bytes.Equal(firstBytes, secondBytes) {
			t.Fatalf("repeated UpdateSSHConfig drifted:\nfirst:\n%q\nsecond:\n%q", firstBytes, secondBytes)
		}

		found, err = CheckSSHConfig(cfgPath)
		if err != nil || !found {
			t.Fatalf("CheckSSHConfig = (%v, %v); want (true, nil)", found, err)
		}
	})

	t.Run("preserves existing user hosts before and after block verbatim", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config")
		initial := strings.Join([]string{
			"# Personal servers",
			"Host prod",
			"  HostName 10.0.0.10",
			"  User ops",
			"",
			"# BEGIN modalbox",
			"Host modalbox-*",
			"  User olduser",
			"  ProxyCommand /old/path/modalbox ssh-proxy %h",
			"# END modalbox",
			"",
			"Host github.com",
			"  User git",
			"  IdentityFile ~/.ssh/id_github",
			"",
		}, "\n")
		if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
			t.Fatalf("seed config: %v", err)
		}

		opts := ConfigBlockOptions{
			BinaryPath:   "/opt/homebrew/bin/modalbox",
			IdentityFile: "~/.modalbox/id_ed25519",
		}
		if err := UpdateSSHConfig(cfgPath, opts); err != nil {
			t.Fatalf("UpdateSSHConfig failed: %v", err)
		}
		first, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf("read updated config: %v", err)
		}

		// Verify user blocks preserved verbatim and old modalbox block replaced.
		content := string(first)
		if strings.Count(content, SSHConfigBeginMarker) != 1 || strings.Count(content, SSHConfigEndMarker) != 1 {
			t.Fatalf("expected exactly one managed block:\n%s", content)
		}
		if strings.Contains(content, "olduser") || strings.Contains(content, "/old/path/modalbox") {
			t.Fatalf("old managed block content was not replaced:\n%s", content)
		}
		if !strings.HasPrefix(content, "# Personal servers\nHost prod\n  HostName 10.0.0.10\n  User ops\n\n# BEGIN modalbox\n") {
			t.Errorf("leading user config altered:\n%q", content)
		}
		if !strings.HasSuffix(content, "# END modalbox\n\nHost github.com\n  User git\n  IdentityFile ~/.ssh/id_github\n") {
			t.Errorf("trailing user config altered:\n%q", content)
		}

		// Repeat twice to guarantee zero drift.
		for i := 0; i < 2; i++ {
			if err := UpdateSSHConfig(cfgPath, opts); err != nil {
				t.Fatalf("repeat %d UpdateSSHConfig failed: %v", i, err)
			}
			again, err := os.ReadFile(cfgPath)
			if err != nil {
				t.Fatalf("read repeat %d: %v", i, err)
			}
			if !bytes.Equal(first, again) {
				t.Fatalf("repeat %d drifted:\nwant:\n%q\ngot:\n%q", i, first, again)
			}
		}

		// Remove managed block and verify surrounding user hosts remain intact and cleanly spaced.
		if err := RemoveSSHConfigBlock(cfgPath); err != nil {
			t.Fatalf("RemoveSSHConfigBlock failed: %v", err)
		}
		afterRemove, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf("read after remove: %v", err)
		}
		wantAfterRemove := strings.Join([]string{
			"# Personal servers",
			"Host prod",
			"  HostName 10.0.0.10",
			"  User ops",
			"",
			"Host github.com",
			"  User git",
			"  IdentityFile ~/.ssh/id_github",
			"",
		}, "\n")
		if string(afterRemove) != wantAfterRemove {
			t.Fatalf("after removal:\ngot:\n%q\nwant:\n%q", string(afterRemove), wantAfterRemove)
		}

		found, err := CheckSSHConfig(cfgPath)
		if err != nil || found {
			t.Fatalf("CheckSSHConfig after removal = (%v, %v); want (false, nil)", found, err)
		}
	})

	t.Run("append to existing file without trailing newline and clean round-trip remove", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config")
		original := "Host staging\n  HostName 10.0.0.2"
		if err := os.WriteFile(cfgPath, []byte(original), 0o600); err != nil {
			t.Fatalf("write initial: %v", err)
		}

		opts := ConfigBlockOptions{BinaryPath: "/usr/local/bin/modalbox"}
		if err := UpdateSSHConfig(cfgPath, opts); err != nil {
			t.Fatalf("UpdateSSHConfig failed: %v", err)
		}
		once, _ := os.ReadFile(cfgPath)

		if err := UpdateSSHConfig(cfgPath, opts); err != nil {
			t.Fatalf("second UpdateSSHConfig failed: %v", err)
		}
		twice, _ := os.ReadFile(cfgPath)
		if !bytes.Equal(once, twice) {
			t.Fatalf("drifted on second call:\nonce:\n%q\ntwice:\n%q", once, twice)
		}
		if !strings.HasPrefix(string(once), "Host staging\n  HostName 10.0.0.2\n\n# BEGIN modalbox\n") {
			t.Fatalf("unexpected layout:\n%q", string(once))
		}

		if err := RemoveSSHConfigBlock(cfgPath); err != nil {
			t.Fatalf("RemoveSSHConfigBlock failed: %v", err)
		}
		after, _ := os.ReadFile(cfgPath)
		if string(after) != "Host staging\n  HostName 10.0.0.2\n" {
			t.Fatalf("after removal = %q; want clean original host entry", string(after))
		}
	})

	t.Run("remove on missing file or missing block is no-op", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "does-not-exist")
		if err := RemoveSSHConfigBlock(missing); err != nil {
			t.Fatalf("RemoveSSHConfigBlock on missing file returned error: %v", err)
		}

		noBlock := filepath.Join(t.TempDir(), "plain")
		orig := "Host foo\n  User bar\n"
		if err := os.WriteFile(noBlock, []byte(orig), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := RemoveSSHConfigBlock(noBlock); err != nil {
			t.Fatalf("RemoveSSHConfigBlock without block returned error: %v", err)
		}
		got, _ := os.ReadFile(noBlock)
		if string(got) != orig {
			t.Fatalf("plain config modified: got %q want %q", string(got), orig)
		}
	})

	t.Run("malformed markers return error without clobbering config", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "bad_config")
		bad := "Host keep\n  User alice\n# BEGIN modalbox\nHost modalbox-*\n"
		if err := os.WriteFile(cfgPath, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := UpdateSSHConfig(cfgPath, ConfigBlockOptions{BinaryPath: "/usr/local/bin/modalbox"}); err == nil {
			t.Fatal("expected error for unmatched begin marker, got nil")
		}
		got, _ := os.ReadFile(cfgPath)
		if string(got) != bad {
			t.Fatal("malformed config file was modified on error")
		}
	})
}

func TestEnsureSSHKeypairInDirAndReadPublicKeyInDir(t *testing.T) {
	t.Run("generates new ed25519 keypair in stateDir when none exists", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "modalbox")
		sshDir := filepath.Join(root, "ssh")

		// ReadPublicKeyInDir must not generate a key.
		_, _, err := ReadPublicKeyInDir(stateDir, sshDir, "")
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("ReadPublicKeyInDir error = %v; want os.ErrNotExist", err)
		}

		privPath, pubKey, created, err := EnsureSSHKeypairInDir(stateDir, sshDir, "")
		if err != nil {
			t.Fatalf("EnsureSSHKeypairInDir failed: %v", err)
		}
		if !created {
			t.Fatalf("expected created=true for newly generated keypair")
		}

		wantPriv := filepath.Join(stateDir, "id_ed25519")
		if privPath != wantPriv {
			t.Fatalf("privPath = %q; want %q", privPath, wantPriv)
		}
		if !strings.HasPrefix(pubKey, "ssh-ed25519 ") {
			t.Fatalf("pubKey = %q; want ssh-ed25519 prefix", pubKey)
		}
		if !strings.HasSuffix(pubKey, " modalbox") {
			t.Errorf("pubKey = %q; want modalbox comment", pubKey)
		}

		privInfo, err := os.Stat(privPath)
		if err != nil {
			t.Fatalf("stat private key: %v", err)
		}
		if perm := privInfo.Mode().Perm(); perm != 0o600 {
			t.Errorf("private key perm = %o; want 0600", perm)
		}

		pubInfo, err := os.Stat(privPath + ".pub")
		if err != nil {
			t.Fatalf("stat public key: %v", err)
		}
		if perm := pubInfo.Mode().Perm(); perm != 0o644 {
			t.Errorf("public key perm = %o; want 0644", perm)
		}

		// Subsequent EnsureSSHKeypairInDir reuses the key without recreating.
		privPath2, pubKey2, created2, err := EnsureSSHKeypairInDir(stateDir, sshDir, "")
		if err != nil {
			t.Fatalf("second EnsureSSHKeypairInDir failed: %v", err)
		}
		if created2 {
			t.Fatalf("expected created=false on second call")
		}
		if privPath2 != privPath || pubKey2 != pubKey {
			t.Fatalf("second call mismatch: (%q, %q) vs (%q, %q)", privPath2, pubKey2, privPath, pubKey)
		}

		// ReadPublicKeyInDir now finds the generated key.
		readPub, readPriv, err := ReadPublicKeyInDir(stateDir, sshDir, "")
		if err != nil {
			t.Fatalf("ReadPublicKeyInDir failed: %v", err)
		}
		if readPub != pubKey || readPriv != privPath {
			t.Fatalf("ReadPublicKeyInDir = (%q, %q); want (%q, %q)", readPub, readPriv, pubKey, privPath)
		}
	})

	t.Run("discovery precedence: configured > sshDir > stateDir", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "modalbox")
		sshDir := filepath.Join(root, "ssh")
		customDir := filepath.Join(root, "custom")

		writeFakePair := func(dir, name, pubContent string) string {
			t.Helper()
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			priv := filepath.Join(dir, name)
			if err := os.WriteFile(priv, []byte("FAKE-PRIVATE-KEY\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(priv+".pub", []byte(pubContent+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			return priv
		}

		stateKey := writeFakePair(stateDir, "id_ed25519", "ssh-ed25519 AAAAstate modalbox-state")
		// Orphan private key in sshDir (missing .pub) must be skipped in favor of stateDir key.
		if err := os.MkdirAll(sshDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519"), []byte("ORPHAN\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		priv, pub, created, err := EnsureSSHKeypairInDir(stateDir, sshDir, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if created || priv != stateKey || pub != "ssh-ed25519 AAAAstate modalbox-state" {
			t.Fatalf("got (%q, %q, %v); want stateDir key", priv, pub, created)
		}

		// Adding matching .pub in sshDir makes sshDir take precedence over stateDir.
		sshKey := writeFakePair(sshDir, "id_ed25519", "ssh-ed25519 AAAAssh user@host")
		priv, pub, created, err = EnsureSSHKeypairInDir(stateDir, sshDir, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if created || priv != sshKey || pub != "ssh-ed25519 AAAAssh user@host" {
			t.Fatalf("got (%q, %q, %v); want sshDir key", priv, pub, created)
		}

		// Explicitly configured key takes highest precedence over both sshDir and stateDir.
		customKey := writeFakePair(customDir, "my_key", "ssh-ed25519 AAAAcustom custom@host")
		priv, pub, created, err = EnsureSSHKeypairInDir(stateDir, sshDir, customKey)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if created || priv != customKey || pub != "ssh-ed25519 AAAAcustom custom@host" {
			t.Fatalf("got (%q, %q, %v); want custom key", priv, pub, created)
		}

		// Also verify configured key works when user supplied the .pub path.
		readPub, readPriv, err := ReadPublicKeyInDir(stateDir, sshDir, customKey+".pub")
		if err != nil {
			t.Fatalf("ReadPublicKeyInDir(.pub) failed: %v", err)
		}
		if readPriv != customKey || readPub != "ssh-ed25519 AAAAcustom custom@host" {
			t.Fatalf("ReadPublicKeyInDir(.pub) = (%q, %q); want custom key", readPub, readPriv)
		}
	})
}

func TestCloseControlMaster(t *testing.T) {
	prevRunner := controlMasterRunner
	t.Cleanup(func() { controlMasterRunner = prevRunner })

	t.Run("normalizes host and passes exact ssh exit arguments", func(t *testing.T) {
		cases := []struct {
			input    string
			wantHost string
		}{
			{input: "api", wantHost: "modalbox-api"},
			{input: "modalbox-api", wantHost: "modalbox-api"},
			{input: "  MODALBOX-Dev-1  ", wantHost: "modalbox-dev-1"},
		}

		for _, tc := range cases {
			var gotName string
			var gotArgs []string
			var hasDeadline bool
			var remaining time.Duration

			controlMasterRunner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				gotName = name
				gotArgs = append([]string(nil), args...)
				if dl, ok := ctx.Deadline(); ok {
					hasDeadline = true
					remaining = time.Until(dl)
				}
				return []byte("Exit request sent.\n"), nil
			}

			if err := CloseControlMaster(context.Background(), tc.input); err != nil {
				t.Fatalf("CloseControlMaster(%q) unexpected error: %v", tc.input, err)
			}
			if gotName != "ssh" {
				t.Errorf("command = %q; want ssh", gotName)
			}
			wantArgs := []string{"-O", "exit", "-o", "ControlMaster=no", tc.wantHost}
			if !reflect.DeepEqual(gotArgs, wantArgs) {
				t.Errorf("args for %q = %v; want %v", tc.input, gotArgs, wantArgs)
			}
			if !hasDeadline {
				t.Errorf("expected bounded deadline on runner ctx for %q", tc.input)
			}
			if remaining <= 0 || remaining > controlMasterTimeout+100*time.Millisecond {
				t.Errorf("timeout remaining = %v; want (0, %v]", remaining, controlMasterTimeout)
			}
		}
	})

	t.Run("clamps long parent timeout to 2s and preserves tighter timeout", func(t *testing.T) {
		var observed time.Duration
		controlMasterRunner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			dl, ok := ctx.Deadline()
			if !ok {
				t.Error("missing deadline")
			}
			observed = time.Until(dl)
			return nil, nil
		}

		longCtx, cancelLong := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancelLong()
		if err := CloseControlMaster(longCtx, "api"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if observed > controlMasterTimeout+100*time.Millisecond {
			t.Errorf("long parent timeout was not clamped: remaining=%v want <= %v", observed, controlMasterTimeout)
		}

		shortCtx, cancelShort := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancelShort()
		if err := CloseControlMaster(shortCtx, "api"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if observed > 250*time.Millisecond {
			t.Errorf("tighter parent timeout was not preserved: remaining=%v want <= 250ms", observed)
		}
	})

	t.Run("gracefully ignores missing control master, missing ssh binary, and timeout", func(t *testing.T) {
		benignCases := []struct {
			name string
			out  string
			err  error
		}{
			{
				name: "socket does not exist",
				out:  "Control socket connect(/tmp/cm-abc): No such file or directory\n",
				err:  errors.New("exit status 255"),
			},
			{
				name: "stale socket connection refused",
				out:  "Control socket connect(/tmp/cm-abc): Connection refused\n",
				err:  errors.New("exit status 255"),
			},
			{
				name: "no ControlPath configured",
				out:  `No ControlPath specified for "modalbox-api"` + "\n",
				err:  errors.New("exit status 255"),
			},
			{
				name: "ssh binary missing",
				out:  "",
				err:  exec.ErrNotFound,
			},
			{
				name: "timeout exceeded",
				out:  "",
				err:  context.DeadlineExceeded,
			},
		}

		for _, tc := range benignCases {
			t.Run(tc.name, func(t *testing.T) {
				controlMasterRunner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
					return []byte(tc.out), tc.err
				}
				if err := CloseControlMaster(context.Background(), "modalbox-api"); err != nil {
					t.Fatalf("CloseControlMaster(%s) returned error %v; want nil", tc.name, err)
				}
			})
		}
	})

	t.Run("rejects invalid host names without invoking ssh", func(t *testing.T) {
		called := false
		controlMasterRunner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			called = true
			return nil, nil
		}

		for _, bad := range []string{"", "   ", "-oProxyCommand=evil", "bad host"} {
			err := CloseControlMaster(context.Background(), bad)
			if !errors.Is(err, types.ErrInvalidConfig) {
				t.Errorf("CloseControlMaster(%q) err = %v; want ErrInvalidConfig", bad, err)
			}
		}
		if called {
			t.Fatal("runner must not be invoked for invalid hosts")
		}
	})
}

func TestRemoveKnownHost(t *testing.T) {
	t.Run("missing file is a clean no-op", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "known_hosts")
		if err := RemoveKnownHost(missing, "modalbox-api"); err != nil {
			t.Fatalf("RemoveKnownHost on missing file returned error: %v", err)
		}
		if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected missing file to remain absent, stat err = %v", err)
		}
	})

	t.Run("removes exact host, bracketed port, comma-separated entries, and markers while preserving comments and 0600 perm", func(t *testing.T) {
		khPath := filepath.Join(t.TempDir(), "known_hosts")
		initial := strings.Join([]string{
			"# Modalbox known hosts",
			"",
			"modalbox-api ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIkey1 dev@api",
			"MODALBOX-API ecdsa-sha2-nistp256 AAAAE2VjZHNhAAAAIkeyUpper",
			"[modalbox-api]:2222 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIkeyPort",
			"modalbox-api,10.0.0.1 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIkeyMulti multi host comment",
			"10.0.0.2,[modalbox-api]:2200,modalbox-other ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIkeyMulti2",
			"modalbox-api,[modalbox-api]:2222 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIkeyAllMatch",
			"@cert-authority modalbox-api ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIcaDrop",
			"@cert-authority modalbox-api,modalbox-keep ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIcaPrune ca comment",
			"@revoked [MODALBOX-API]:22 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIrevDrop",
			"modalbox-api2 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIprefixSafe",
			"[modalbox-api2]:2222 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIprefixPortSafe",
			"github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIgithub",
			"",
		}, "\n")

		// Intentionally seed with looser 0644 permissions to verify atomic rewrite enforces 0600.
		if err := os.WriteFile(khPath, []byte(initial), 0o644); err != nil {
			t.Fatalf("seed known_hosts: %v", err)
		}

		if err := RemoveKnownHost(khPath, "modalbox-api"); err != nil {
			t.Fatalf("RemoveKnownHost failed: %v", err)
		}

		gotBytes, err := os.ReadFile(khPath)
		if err != nil {
			t.Fatalf("read known_hosts: %v", err)
		}

		want := strings.Join([]string{
			"# Modalbox known hosts",
			"",
			"10.0.0.1 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIkeyMulti multi host comment",
			"10.0.0.2,modalbox-other ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIkeyMulti2",
			"@cert-authority modalbox-keep ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIcaPrune ca comment",
			"modalbox-api2 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIprefixSafe",
			"[modalbox-api2]:2222 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIprefixPortSafe",
			"github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIgithub",
			"",
		}, "\n")

		if string(gotBytes) != want {
			t.Fatalf("known_hosts mismatch:\ngot:\n%s\nwant:\n%s", string(gotBytes), want)
		}

		info, err := os.Stat(khPath)
		if err != nil {
			t.Fatalf("stat known_hosts: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("known_hosts perm = %o; want 0600", perm)
		}
	})

	t.Run("no matching host skips rewrite and preserves mtime", func(t *testing.T) {
		khPath := filepath.Join(t.TempDir(), "known_hosts")
		content := "# untouched\nmodalbox-other ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIother\n"
		if err := os.WriteFile(khPath, []byte(content), 0o600); err != nil {
			t.Fatalf("seed known_hosts: %v", err)
		}
		past := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
		if err := os.Chtimes(khPath, past, past); err != nil {
			t.Fatalf("chtimes: %v", err)
		}

		if err := RemoveKnownHost(khPath, "modalbox-missing"); err != nil {
			t.Fatalf("RemoveKnownHost failed: %v", err)
		}

		info, err := os.Stat(khPath)
		if err != nil {
			t.Fatalf("stat known_hosts: %v", err)
		}
		if !info.ModTime().Equal(past) {
			t.Fatalf("file was rewritten unnecessarily: mtime=%v want=%v", info.ModTime(), past)
		}
		got, _ := os.ReadFile(khPath)
		if string(got) != content {
			t.Fatalf("content altered: got %q want %q", string(got), content)
		}
	})

	t.Run("validates empty path and host", func(t *testing.T) {
		khPath := filepath.Join(t.TempDir(), "known_hosts")
		if err := RemoveKnownHost("", "modalbox-api"); !errors.Is(err, types.ErrInvalidConfig) {
			t.Errorf("empty path err = %v; want ErrInvalidConfig", err)
		}
		if err := RemoveKnownHost(khPath, "   "); !errors.Is(err, types.ErrInvalidConfig) {
			t.Errorf("empty host err = %v; want ErrInvalidConfig", err)
		}
	})

	t.Run("removes OpenSSH HashKnownHosts |1| HMAC-SHA1 entries while preserving others", func(t *testing.T) {
		hashHost := func(salt []byte, host string) string {
			mac := hmac.New(sha1.New, salt)
			_, _ = mac.Write([]byte(host))
			return "|1|" + base64.StdEncoding.EncodeToString(salt) + "|" + base64.StdEncoding.EncodeToString(mac.Sum(nil))
		}

		apiHashed1 := hashHost([]byte("0123456789abcdef0123"), "modalbox-api")
		apiHashed2 := hashHost([]byte("fedcba9876543210fedc"), "modalbox-api")
		otherHashed := hashHost([]byte("aaaa1111bbbb2222cccc"), "modalbox-other")
		malformedHashed := "|1|not-valid-base64!!!|short"

		khPath := filepath.Join(t.TempDir(), "known_hosts")
		initial := strings.Join([]string{
			"# Hashed known_hosts test",
			apiHashed1 + " ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIhashedDrop1",
			otherHashed + " ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIhashedKeep",
			apiHashed2 + "," + otherHashed + " ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIhashedMixed",
			malformedHashed + " ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAImalformedKeep",
			"",
		}, "\n")

		if err := os.WriteFile(khPath, []byte(initial), 0o600); err != nil {
			t.Fatalf("seed known_hosts: %v", err)
		}

		if err := RemoveKnownHost(khPath, "MODALBOX-API"); err != nil {
			t.Fatalf("RemoveKnownHost failed: %v", err)
		}

		gotBytes, err := os.ReadFile(khPath)
		if err != nil {
			t.Fatalf("read known_hosts: %v", err)
		}

		want := strings.Join([]string{
			"# Hashed known_hosts test",
			otherHashed + " ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIhashedKeep",
			otherHashed + " ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIhashedMixed",
			malformedHashed + " ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAImalformedKeep",
			"",
		}, "\n")

		if string(gotBytes) != want {
			t.Fatalf("hashed known_hosts mismatch:\ngot:\n%s\nwant:\n%s", string(gotBytes), want)
		}
	})
}

func TestRenderSSHConfigBlockWindows(t *testing.T) {
	block := renderSSHConfigBlockForOS(ConfigBlockOptions{
		BinaryPath:     `C:\Program Files\modalbox\modalbox.exe`,
		IdentityFile:   `C:\Users\alice\.modalbox\id_ed25519`,
		KnownHostsPath: `C:\Users\alice\.modalbox\known_hosts`,
	}, "windows")

	if !strings.Contains(block, `ProxyCommand "C:\Program Files\modalbox\modalbox.exe" ssh-proxy %h`) {
		t.Errorf("unexpected Windows ProxyCommand quoting:\n%s", block)
	}
	for _, forbidden := range []string{"ControlMaster", "ControlPersist", "ControlPath"} {
		if strings.Contains(block, forbidden) {
			t.Errorf("Windows SSH config block must not include %q:\n%s", forbidden, block)
		}
	}
	if !strings.Contains(block, `IdentityFile C:\Users\alice\.modalbox\id_ed25519`) {
		t.Errorf("Windows SSH config block missing IdentityFile:\n%s", block)
	}

	noSpace := renderSSHConfigBlockForOS(ConfigBlockOptions{
		BinaryPath: `C:\Users\alice\bin\modalbox.exe`,
	}, "windows")
	if !strings.Contains(noSpace, `ProxyCommand C:\Users\alice\bin\modalbox.exe ssh-proxy %h`) {
		t.Errorf("unexpected Windows unquoted ProxyCommand:\n%s", noSpace)
	}
	if strings.Contains(noSpace, "ForwardAgent") {
		t.Errorf("Windows block should omit ForwardAgent when false:\n%s", noSpace)
	}
}

func TestRenderSSHConfigBlockForwardAgent(t *testing.T) {
	t.Run("unix omits ForwardAgent when false and emits when true", func(t *testing.T) {
		without := renderSSHConfigBlockForOS(ConfigBlockOptions{
			BinaryPath:   "/opt/homebrew/bin/modalbox",
			ForwardAgent: false,
		}, "darwin")
		if strings.Contains(without, "ForwardAgent") {
			t.Errorf("expected no ForwardAgent directive when false:\n%s", without)
		}

		with := renderSSHConfigBlockForOS(ConfigBlockOptions{
			BinaryPath:   "/opt/homebrew/bin/modalbox",
			IdentityFile: "~/.modalbox/id_ed25519",
			ForwardAgent: true,
		}, "darwin")
		if !strings.Contains(with, "  ForwardAgent yes\n") {
			t.Errorf("expected ForwardAgent yes inside managed block:\n%s", with)
		}
		beginIdx := strings.Index(with, SSHConfigBeginMarker)
		faIdx := strings.Index(with, "  ForwardAgent yes\n")
		endIdx := strings.Index(with, SSHConfigEndMarker)
		if !(beginIdx >= 0 && faIdx > beginIdx && endIdx > faIdx) {
			t.Errorf("ForwardAgent yes must appear between markers:\n%s", with)
		}
	})

	t.Run("windows omits ForwardAgent when false and emits when true", func(t *testing.T) {
		without := renderSSHConfigBlockForOS(ConfigBlockOptions{
			BinaryPath:   `C:\Users\alice\bin\modalbox.exe`,
			ForwardAgent: false,
		}, "windows")
		if strings.Contains(without, "ForwardAgent") {
			t.Errorf("expected no ForwardAgent directive on Windows when false:\n%s", without)
		}

		with := renderSSHConfigBlockForOS(ConfigBlockOptions{
			BinaryPath:   `C:\Users\alice\bin\modalbox.exe`,
			ForwardAgent: true,
		}, "windows")
		if !strings.Contains(with, "  ForwardAgent yes\n") {
			t.Errorf("expected ForwardAgent yes on Windows when true:\n%s", with)
		}
		if strings.Contains(with, "ControlMaster") {
			t.Errorf("Windows block must still omit ControlMaster:\n%s", with)
		}
	})

	t.Run("OpenSSH ssh -G recognizes ForwardAgent yes when enabled", func(t *testing.T) {
		sshBin, err := exec.LookPath("ssh")
		if err != nil {
			t.Skip("ssh binary not found in PATH")
		}
		cfgPath := filepath.Join(t.TempDir(), "ssh_config")
		if err := UpdateSSHConfig(cfgPath, ConfigBlockOptions{
			BinaryPath:   "/usr/local/bin/modalbox",
			ForwardAgent: true,
		}); err != nil {
			t.Fatalf("UpdateSSHConfig failed: %v", err)
		}

		out, err := exec.Command(sshBin, "-G", "-F", cfgPath, "modalbox-api").CombinedOutput()
		if err != nil {
			t.Fatalf("ssh -G failed: %v\noutput:\n%s", err, string(out))
		}
		if !strings.Contains(string(out), "forwardagent yes\n") {
			t.Errorf("ssh -G output missing forwardagent yes:\n%s", string(out))
		}
	})
}
