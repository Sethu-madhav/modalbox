package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// runInnerWithFiles runs the inner script with the two files it sources
// redirected to profile and userEnv (either may not exist).
func runInnerWithFiles(t *testing.T, profile, userEnv, script string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("wrapper scripts need a POSIX /bin/bash")
	}
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skip("/bin/bash not available")
	}
	inner := DevArgv("/", nil)[4]
	inner = strings.ReplaceAll(inner, ImageEnvProfilePath, profile)
	inner = strings.ReplaceAll(inner, "/home/dev/.modalbox_env", userEnv)
	cmd := exec.Command("/bin/bash", "-c", inner, devExecLabel, "/", "/bin/bash", "-c", script)
	cmd.Env = []string{"PATH=/usr/bin:/bin"} // what sudo's secure_path leaves
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("inner script: %v\n%s", err, out)
	}
	return string(out)
}

func TestDevInnerScriptLoadsRecipeImageEnv(t *testing.T) {
	dir := t.TempDir()
	profile := filepath.Join(dir, "image-env.sh")
	userEnv := filepath.Join(dir, "user-env.sh")
	// The shape imageEnvCaptureScript generates.
	if err := os.WriteFile(profile, []byte(`# Generated at image build by modalbox: the image ENV, for login shells.
export PATH='/usr/local/cuda/bin:/usr/bin'"${PATH:+:$PATH}"
export LD_LIBRARY_PATH='/usr/local/cuda/lib64'"${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"
[ -n "${CUDA_HOME+x}" ] || export CUDA_HOME='/usr/local/cuda'
[ -n "${SHARED+x}" ] || export SHARED='image'
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(userEnv, []byte("export SHARED='box'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const show = `printf '%s\n' "$PATH" "${CUDA_HOME:-}" "${SHARED:-}" "${LD_LIBRARY_PATH:-}"`
	lines := strings.Split(runInnerWithFiles(t, profile, userEnv, show), "\n")
	// modalbox's own directories stay in front, as in an SSH session.
	if !strings.HasPrefix(lines[0], "/usr/local/bin:/usr/local/go/bin:/home/dev/.local/bin:/usr/local/cuda/bin:") {
		t.Errorf("PATH = %q, want modalbox's directories and then the image's", lines[0])
	}
	if lines[1] != "/usr/local/cuda" || lines[2] != "box" {
		t.Errorf("CUDA_HOME=%q SHARED=%q, want the image's value and the box's override", lines[1], lines[2])
	}
	if lines[3] != "/usr/local/cuda/lib64" {
		t.Errorf("LD_LIBRARY_PATH = %q", lines[3])
	}

	// Images without the file (the default image, --image) are unaffected.
	missing := filepath.Join(dir, "missing.sh")
	lines = strings.Split(runInnerWithFiles(t, missing, missing, show), "\n")
	if lines[0] != "/usr/local/bin:/usr/local/go/bin:/home/dev/.local/bin:/usr/bin:/bin" || lines[1] != "" {
		t.Errorf("without the profile: PATH=%q CUDA_HOME=%q", lines[0], lines[1])
	}
}

// TestDevInnerScriptMatchesImageShellOrder ties DevArgv to the hooks the image
// puts in ~/.bashrc for SSH sessions: image ENV first, ~/.modalbox_env after.
func TestDevInnerScriptMatchesImageShellOrder(t *testing.T) {
	img := strings.Index(devExecInnerScript, ". "+ImageEnvProfilePath)
	path := strings.Index(devExecInnerScript, "export PATH=")
	user := strings.Index(devExecInnerScript, ". /home/dev/.modalbox_env")
	if img < 0 || !(img < path && path < user) {
		t.Fatalf("order in the inner script: image env %d, PATH %d, user env %d", img, path, user)
	}
	if !strings.Contains(imageEnvCaptureScript, `printf '%s
' "$hook"; cat "$rc"`) {
		t.Error("the image no longer prepends its ENV hook to ~/.bashrc; recheck the order in devExecInnerScript")
	}
}
