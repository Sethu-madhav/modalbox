package core

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestDefaultImageLayersSlimForLiteAndGPU(t *testing.T) {
	for _, profile := range []types.ProfileName{types.ProfileLite, types.ProfileGPU} {
		t.Run(string(profile), func(t *testing.T) {
			layers := DefaultImageLayers(profile, types.RuntimeGVisor, "init-v1", "docker-v1")
			if len(layers) != 2 {
				t.Fatalf("layers = %d, want 2 ([slimBase, scripts])", len(layers))
			}

			base := strings.Join(layers[0], "\n")
			scripts := strings.Join(layers[1], "\n")

			for _, want := range []string{
				"openssh-server",
				"python3",
				"python3-venv",
				"procps",
				"rm -f /etc/ssh/ssh_host_*_key /etc/ssh/ssh_host_*_key.pub",
				"/usr/sbin/sshd -t -h /tmp/modalbox-sshd-test",
				"rm -f /tmp/modalbox-sshd-test /tmp/modalbox-sshd-test.pub",
				"ENV LANG=en_US.UTF-8 LC_ALL=en_US.UTF-8 PATH=/usr/local/bin:/usr/local/go/bin:/home/dev/.local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
				"WORKDIR /home/dev/workspace",
			} {
				if !strings.Contains(base, want) {
					t.Errorf("slim base layer missing %q", want)
				}
			}

			all := base + "\n" + scripts
			for _, unwanted := range []string{
				"docker-ce",
				"docker.real",
				"/usr/local/bin/docker",
				"nodesource",
				"nodejs",
				"go.dev/dl/",
				"go.dev/VERSION",
				"github-cli",
				"@anthropic-ai/claude-code",
				"@openai/codex",
				"npm install",
				"t3",
				".t3",
				"ssh-keygen -A",
				"ENTRYPOINT",
				imageEnvCapturePath,
				"os-release",
			} {
				if strings.Contains(all, unwanted) {
					t.Errorf("%s image must not contain %q", profile, unwanted)
				}
			}

			if strings.Contains(base, "/usr/local/bin/modalbox-init") {
				t.Error("modalbox-init must be in the final scripts layer, not base")
			}
			if !strings.Contains(scripts, "/usr/local/bin/modalbox-init") {
				t.Error("final scripts layer missing modalbox-init")
			}

			// Changing initScript must leave layer 0 byte-for-byte identical.
			layers2 := DefaultImageLayers(profile, types.RuntimeGVisor, "init-v2", "docker-v2")
			if !reflect.DeepEqual(layers[0], layers2[0]) {
				t.Error("editing initScript changed slimBase layer")
			}
		})
	}
}

func TestDefaultImageLayersDevVMAndDevGVisor(t *testing.T) {
	t.Run("dev-vm", func(t *testing.T) {
		layers := DefaultImageLayers(types.ProfileDev, types.RuntimeVM, "init-v1", "docker-v1")
		if len(layers) != 3 {
			t.Fatalf("layers = %d, want 3 ([slimBase, devbox, scripts])", len(layers))
		}
		base := strings.Join(layers[0], "\n")
		devbox := strings.Join(layers[1], "\n")
		scripts := strings.Join(layers[2], "\n")

		for _, want := range []string{
			"tmux",
			"ripgrep",
			"fd-find",
			"github-cli",
			"node_22.x",
			"https://go.dev/dl/" + defaultGoVersion + ".linux-${ARCH}.tar.gz",
			"@anthropic-ai/claude-code @openai/codex",
			"docker-ce",
			"https://download.docker.com/linux/ubuntu noble stable",
			"usermod -aG docker dev",
			"chown dev:docker /var/lock/modalbox",
			"mv /usr/bin/docker /usr/local/bin/docker.real",
		} {
			if !strings.Contains(devbox, want) {
				t.Errorf("devbox VM layer missing %q", want)
			}
		}

		all := base + "\n" + devbox + "\n" + scripts
		for _, unwanted := range []string{
			"go.dev/VERSION",
			"ssh-keygen -A",
			"npm install -g --prefix /usr/local t3",
			"/home/dev/.t3",
		} {
			if strings.Contains(all, unwanted) {
				t.Errorf("dev VM image must not contain %q", unwanted)
			}
		}

		if strings.Contains(base+"\n"+devbox, "/usr/local/bin/modalbox-init") {
			t.Error("modalbox-init must be in the final scripts layer")
		}
		if !strings.Contains(scripts, "/usr/local/bin/modalbox-init") {
			t.Error("final scripts layer missing modalbox-init")
		}
		if !strings.Contains(scripts, "/usr/local/bin/docker") || !strings.Contains(scripts, "ln -sf /usr/local/bin/docker /usr/bin/docker") {
			t.Error("final scripts layer missing docker-lazy.sh install")
		}

		// Changing initScript or dockerLazyScript must leave layers 0 and 1 byte-for-byte identical.
		layers2 := DefaultImageLayers(types.ProfileDev, types.RuntimeVM, "init-v2", "docker-v2")
		if !reflect.DeepEqual(layers[0], layers2[0]) || !reflect.DeepEqual(layers[1], layers2[1]) {
			t.Error("editing scripts must not change slimBase or devbox layers")
		}
	})

	t.Run("dev-gvisor", func(t *testing.T) {
		layers := DefaultImageLayers(types.ProfileDev, types.RuntimeGVisor, "init-v1", "docker-v1")
		if len(layers) != 3 {
			t.Fatalf("layers = %d, want 3 ([slimBase, devbox, scripts])", len(layers))
		}
		devbox := strings.Join(layers[1], "\n")
		scripts := strings.Join(layers[2], "\n")

		for _, want := range []string{
			"node_22.x",
			"https://go.dev/dl/" + defaultGoVersion + ".linux-${ARCH}.tar.gz",
			"@anthropic-ai/claude-code @openai/codex",
			"github-cli",
		} {
			if !strings.Contains(devbox, want) {
				t.Errorf("dev gVisor layer missing %q", want)
			}
		}
		for _, unwanted := range []string{
			"docker-ce",
			"docker.real",
			"/usr/local/bin/docker",
		} {
			if strings.Contains(devbox+"\n"+scripts, unwanted) {
				t.Errorf("dev gVisor image must not contain Docker %q", unwanted)
			}
		}
		if !strings.Contains(scripts, "/usr/local/bin/modalbox-init") {
			t.Error("final scripts layer missing modalbox-init")
		}
	})
}

func TestRecipeImageLayers(t *testing.T) {
	layers := RecipeImageLayers("init-v1", []string{"RUN echo a", "ENV B=1"})
	if len(layers) != 5 {
		t.Fatalf("layers = %d, want 5 (portableSlimBase + 2 commands + envCapture + scripts)", len(layers))
	}
	base := layers[0]
	if !strings.HasPrefix(base[0], "RUN . /etc/os-release") || !strings.Contains(base[0], "ubuntu:22.04|ubuntu:24.04") {
		t.Errorf("first command must check the base OS, got %q", base[0])
	}
	if base[1] != "ENTRYPOINT []" {
		t.Errorf("second command = %q, want ENTRYPOINT []", base[1])
	}
	joinedBase := strings.Join(base, "\n")
	for _, want := range []string{
		"PATH=/usr/local/bin:/usr/local/go/bin:/home/dev/.local/bin:$PATH",
		"useradd -m -s /bin/bash -G sudo dev",
		"/usr/sbin/sshd -t -h /tmp/modalbox-sshd-test",
		"rm -f /etc/ssh/ssh_host_*_key /etc/ssh/ssh_host_*_key.pub",
		imageEnvCapturePath,
		"/usr/local/lib/modalbox/services",
	} {
		if !strings.Contains(joinedBase, want) {
			t.Errorf("recipe slim base layer missing %q", want)
		}
	}
	for _, unwanted := range []string{
		"docker-ce",
		"docker.real",
		"/usr/local/bin/docker",
		"nodesource",
		"nodejs",
		"go.dev/dl/",
		"github-cli",
		"@anthropic-ai/claude-code",
		"@openai/codex",
		"t3",
		"ssh-keygen -A",
		"/usr/local/bin/modalbox-init",
	} {
		if strings.Contains(joinedBase, unwanted) {
			t.Errorf("recipe slim base layer must not contain %q", unwanted)
		}
	}

	if layers[1][0] != "RUN echo a" || layers[2][0] != "ENV B=1" {
		t.Errorf("recipe commands not one per layer in order: %q", layers[1:3])
	}
	if layers[3][0] != "RUN "+imageEnvCapturePath {
		t.Errorf("env capture layer = %q, want %q", layers[3], "RUN "+imageEnvCapturePath)
	}
	scripts := strings.Join(layers[4], "\n")
	if !strings.Contains(scripts, "/usr/local/bin/modalbox-init") {
		t.Errorf("final scripts layer missing modalbox-init: %q", scripts)
	}
	if strings.Contains(scripts, "/usr/local/bin/docker") {
		t.Errorf("recipe final scripts layer must not install docker-lazy.sh: %q", scripts)
	}

	// Editing initScript must leave every preceding layer byte-for-byte identical.
	layers2 := RecipeImageLayers("init-v2", []string{"RUN echo a", "ENV B=1"})
	for i := range 4 {
		if !reflect.DeepEqual(layers[i], layers2[i]) {
			t.Errorf("editing initScript mutated recipe layer %d", i)
		}
	}
	if reflect.DeepEqual(layers[4], layers2[4]) {
		t.Error("expected final scripts layer to reflect updated initScript")
	}
}

func TestFallbackInitScriptNoDefault3773AndGeneratesHostKeys(t *testing.T) {
	if strings.Contains(fallbackInitScript, "3773") {
		t.Error("fallbackInitScript must not default MODALBOX_PORT to 3773")
	}
	if !strings.Contains(fallbackInitScript, "ssh-keygen -A") {
		t.Error("fallbackInitScript must generate SSH host keys when missing")
	}
}

func TestBuildImageSpecPrefersImageBuild(t *testing.T) {
	opts := types.CreateOpts{Image: "ghcr.io/org/dev:latest", ImageBuild: types.ImageBuild{Commands: []string{"RUN true"}}}
	spec := buildImageSpec(opts)
	if spec.RegistryTag != defaultBaseRegistryImage || len(spec.DockerfileCommands) != 0 || len(spec.Layers) != 4 {
		t.Fatalf("spec = %+v, want default base with 4 layers", spec)
	}
	opts.ImageBuild.Base = "nvidia/cuda:12.4.1-devel-ubuntu22.04"
	if spec := buildImageSpec(opts); spec.RegistryTag != opts.ImageBuild.Base {
		t.Fatalf("RegistryTag = %q, want recipe base", spec.RegistryTag)
	}
	// Without ImageBuild: im- ID, custom registry tag, and tiered defaults.
	if spec := buildImageSpec(types.CreateOpts{Image: "im-abc"}); spec.ImageID != "im-abc" || len(spec.Layers) != 0 {
		t.Fatalf("im- spec = %+v", spec)
	}
	if spec := buildImageSpec(types.CreateOpts{Image: "ghcr.io/org/dev:latest"}); spec.RegistryTag != "ghcr.io/org/dev:latest" || len(spec.Layers) != 0 || len(spec.DockerfileCommands) != 0 {
		t.Fatalf("registry spec = %+v", spec)
	}
	if spec := buildImageSpec(types.CreateOpts{Profile: types.ProfileDev, Runtime: types.RuntimeVM}); spec.RegistryTag != defaultBaseRegistryImage || len(spec.DockerfileCommands) != 0 || len(spec.Layers) != 3 {
		t.Fatalf("dev vm spec = %+v, want 3 layers", spec)
	}
	if spec := buildImageSpec(types.CreateOpts{Profile: types.ProfileLite, Runtime: types.RuntimeGVisor}); spec.RegistryTag != defaultBaseRegistryImage || len(spec.DockerfileCommands) != 0 || len(spec.Layers) != 2 {
		t.Fatalf("lite spec = %+v, want 2 layers", spec)
	}
	if spec := buildImageSpec(types.CreateOpts{Profile: types.ProfileGPU, Runtime: types.RuntimeGVisor}); spec.RegistryTag != defaultBaseRegistryImage || len(spec.DockerfileCommands) != 0 || len(spec.Layers) != 2 {
		t.Fatalf("gpu spec = %+v, want 2 layers", spec)
	}
}

func TestCreateWithImageBuildIgnoresConfigDefaultImage(t *testing.T) {
	fb := newFakeBackend()
	client, err := NewModalClient(
		&types.Config{DefaultImage: "ghcr.io/org/prebuilt:1"},
		WithCredentials(&Credentials{TokenID: "ak-test", TokenSecret: "as-test", Source: "env"}),
		WithLockDir(t.TempDir()),
		withBackend(fb),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	opts := types.CreateOpts{
		Name: "gpu1", Profile: types.ProfileGPU, GPU: "L4", Services: []string{"comfyui"},
		ImageBuild: types.ImageBuild{Base: "ubuntu:24.04", Commands: []string{"RUN echo hi"}},
	}
	if _, err := client.Create(context.Background(), opts); err != nil {
		t.Fatalf("Create: %v", err)
	}
	req := fb.createReqs[0]
	if req.Image.RegistryTag != "ubuntu:24.04" || len(req.Image.Layers) != 4 || req.Image.Layers[1][0] != "RUN echo hi" {
		t.Fatalf("image = %+v, want recipe build with 4 layers", req.Image)
	}
	if req.Params.Env["MODALBOX_SERVICES"] != "comfyui" {
		t.Fatalf("MODALBOX_SERVICES = %q", req.Params.Env["MODALBOX_SERVICES"])
	}
}

func TestImageEnvCaptureScript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs bash")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found")
	}
	dir := t.TempDir()
	profile := filepath.Join(dir, "image-env.sh")
	rc := filepath.Join(dir, ".bashrc")
	if err := os.WriteFile(rc, []byte("echo original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := strings.ReplaceAll(imageEnvCaptureScript, ImageEnvProfilePath, profile)
	script = strings.ReplaceAll(script, "/home/dev/.bashrc", rc)
	// macOS env has no -0 for printing; emulate the GNU behaviour the image has.
	script = strings.ReplaceAll(script, "< <(env -0)", `< <(for k in $(compgen -e); do printf '%s=%s\0' "$k" "${!k}"; done)`)
	path := filepath.Join(dir, "capture")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bash, path)
	cmd.Env = []string{
		"PATH=/usr/local/cuda/bin:/usr/bin:/bin",
		"LD_LIBRARY_PATH=/usr/local/nvidia/lib64",
		"CUDA_VERSION=12.4.1",
		"QUOTED=it's \"x\" $HOME",
		"HOME=/root",
		"MODAL_TASK_ID=ta-1",
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("capture: %v\n%s", err, out)
	}
	data, err := os.ReadFile(profile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "export HOME") || strings.Contains(string(data), "MODAL_TASK_ID") {
		t.Fatalf("profile must skip login/session variables:\n%s", data)
	}
	// Source it with sh the way /etc/profile does, with a login PATH and a
	// CUDA_VERSION the login environment already set.
	check := exec.Command("/bin/sh", "-c", `. "$1"; printf '%s\n' "$PATH" "$LD_LIBRARY_PATH" "$CUDA_VERSION" "$QUOTED"`, "sh", profile)
	check.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "CUDA_VERSION=keep"}
	out, err := check.CombinedOutput()
	if err != nil {
		t.Fatalf("source profile: %v\n%s\n%s", err, out, data)
	}
	got := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	want := []string{
		"/usr/local/cuda/bin:/usr/bin:/bin:/usr/local/bin:/usr/bin:/bin",
		"/usr/local/nvidia/lib64",
		"keep",
		`it's "x" $HOME`,
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("sourced values = %q, want %q\nprofile:\n%s", got, want, data)
	}
	rcData, _ := os.ReadFile(rc)
	if !strings.HasPrefix(string(rcData), "[ -f "+profile+" ] && . "+profile+"\n") || !strings.Contains(string(rcData), "echo original") {
		t.Fatalf(".bashrc hook not prepended:\n%s", rcData)
	}
	// Idempotent: a second run does not add a second hook.
	if out, err := exec.Command(bash, path).CombinedOutput(); err != nil {
		t.Fatalf("second capture: %v\n%s", err, out)
	}
	rcData, _ = os.ReadFile(rc)
	if strings.Count(string(rcData), profile) != 2 { // "[ -f P ] && . P" once
		t.Fatalf(".bashrc hook duplicated:\n%s", rcData)
	}
}

// image/Dockerfile is the dev image for a local build. Its packages, versions and
// sshd settings have to be those of the image that is built on Modal.
func TestDockerfileMatchesDevImage(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "image", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	dockerfile := string(raw)
	if want := `ARG GO_VERSION="` + defaultGoVersion + `"`; !strings.Contains(dockerfile, want) {
		t.Errorf("Dockerfile has no %s", want)
	}

	packages := func(text string) map[string]bool {
		text = strings.ReplaceAll(text, "\\\n", " ")
		set := map[string]bool{}
		for _, part := range strings.Split(text, "apt-get install -y --no-install-recommends ")[1:] {
			for _, word := range strings.Fields(part) {
				name := strings.TrimSuffix(word, ")")
				if name == "&&" || name == "||" {
					break
				}
				set[name] = true
				if name != word {
					break
				}
			}
		}
		return set
	}
	var cmds []string
	for _, layer := range DefaultImageLayers(types.ProfileDev, types.RuntimeVM, "", "") {
		cmds = append(cmds, layer...)
	}
	onModal := strings.Join(cmds, "\n")
	got, want := packages(dockerfile), packages(onModal)
	if len(want) < 20 || !reflect.DeepEqual(got, want) {
		t.Errorf("packages differ:\nDockerfile %v\nModal      %v", got, want)
	}

	sshd := regexp.MustCompile(`'(\w+ [^']+)'`)
	for _, m := range sshd.FindAllString(onModal[strings.Index(onModal, "'PubkeyAuthentication"):strings.Index(onModal, "> /etc/ssh/sshd_config.d")], -1) {
		if !strings.Contains(dockerfile, m) {
			t.Errorf("Dockerfile has no sshd setting %s", m)
		}
	}
}
