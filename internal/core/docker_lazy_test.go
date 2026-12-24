package core

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/image"
)

// installedScript returns the script that cmds write to path.
func installedScript(t *testing.T, cmds []string, path string) string {
	t.Helper()
	m := regexp.MustCompile(`printf '%s' '([A-Za-z0-9+/=]+)' \| base64 -d > ` + regexp.QuoteMeta(path) + ` `).FindStringSubmatch(strings.Join(cmds, "\n"))
	if m == nil {
		t.Fatalf("nothing is installed at %s", path)
	}
	script, err := base64.StdEncoding.DecodeString(m[1])
	if err != nil {
		t.Fatal(err)
	}
	return string(script)
}

func TestDefaultImageHasTheEmbeddedScripts(t *testing.T) {
	for name, cmds := range map[string][]string{
		"default": DefaultImageCommands("", ""),
		"recipe":  modalboxLayerCommands("", "", true),
	} {
		if installedScript(t, cmds, "/usr/local/bin/docker") != image.DockerLazyScript {
			t.Errorf("%s image: docker is not image/docker-lazy.sh", name)
		}
		if installedScript(t, cmds, "/usr/local/bin/modalbox-init") != image.InitScript {
			t.Errorf("%s image: modalbox-init is not image/init.sh", name)
		}
	}
}

// The image has the wrapper at /usr/local/bin/docker, a link to it at
// /usr/bin/docker, and the real CLI at docker.real. The wrapper must run the last
// one, and give up when it is missing, instead of running itself for ever.
func TestInstalledDockerWrapperDoesNotRunItself(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs bash")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("needs bash")
	}
	root := t.TempDir()
	script := installedScript(t, DefaultImageCommands("", ""), "/usr/local/bin/docker")
	if !strings.Contains(script, `="/usr/local/bin/docker.real"`) {
		t.Error("the wrapper does not know /usr/local/bin/docker.real")
	}
	script = strings.NewReplacer("/usr/local/bin/docker", root+"/local/docker", "/usr/bin/docker", root+"/bin/docker").Replace(script)
	for _, dir := range []string{"local", "bin"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	wrapper := filepath.Join(root, "local", "docker")
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(wrapper, filepath.Join(root, "bin", "docker")); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bash, wrapper, "version").CombinedOutput()
	var exit *exec.ExitError
	if ctx.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() != 127 {
		t.Errorf("without docker.real: %v (%v), output %q", err, ctx.Err(), out)
	}
}
