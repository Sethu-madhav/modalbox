package core

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestDefaultImageCommandsUnchangedByRecipeLayer(t *testing.T) {
	cmds := DefaultImageCommands("", "")
	joined := strings.Join(cmds, "\n")
	for _, want := range []string{
		"https://download.docker.com/linux/ubuntu noble stable",
		"ENV LANG=en_US.UTF-8 LC_ALL=en_US.UTF-8 PATH=/usr/local/bin:/usr/local/go/bin:/home/dev/.local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("default image commands lost %q", want)
		}
	}
	for _, unwanted := range []string{"ENTRYPOINT", "VERSION_CODENAME", imageEnvCapturePath, "os-release"} {
		if strings.Contains(joined, unwanted) {
			t.Errorf("default image commands must not contain recipe-only %q", unwanted)
		}
	}
	if cmds[0] != "ENV DEBIAN_FRONTEND=noninteractive" || cmds[len(cmds)-1] != "WORKDIR /home/dev/workspace" {
		t.Errorf("default image commands start/end changed: %q ... %q", cmds[0], cmds[len(cmds)-1])
	}
}

func TestRecipeImageLayers(t *testing.T) {
	layers := RecipeImageLayers("init", "docker", []string{"RUN echo a", "ENV B=1"})
	if len(layers) != 4 {
		t.Fatalf("layers = %d, want modalbox + 2 commands + capture", len(layers))
	}
	base := layers[0]
	if !strings.HasPrefix(base[0], "RUN . /etc/os-release") || !strings.Contains(base[0], "ubuntu:22.04|ubuntu:24.04") {
		t.Errorf("first command must check the base OS, got %q", base[0])
	}
	if base[1] != "ENTRYPOINT []" {
		t.Errorf("second command = %q, want ENTRYPOINT []", base[1])
	}
	joined := strings.Join(base, "\n")
	for _, want := range []string{
		`https://download.docker.com/linux/ubuntu $(. /etc/os-release && echo "$VERSION_CODENAME") stable`,
		"PATH=/usr/local/bin:/usr/local/go/bin:/home/dev/.local/bin:$PATH",
		"/usr/local/bin/modalbox-init",
		"useradd -m -s /bin/bash -G sudo,docker dev",
		imageEnvCapturePath,
		"/usr/local/lib/modalbox/services",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("recipe modalbox layer missing %q", want)
		}
	}
	if strings.Contains(joined, "ubuntu noble stable") {
		t.Error("recipe modalbox layer still hardcodes noble")
	}
	if layers[1][0] != "RUN echo a" || layers[2][0] != "ENV B=1" {
		t.Errorf("recipe commands not one per layer in order: %q", layers[1:3])
	}
	if layers[3][0] != "RUN "+imageEnvCapturePath {
		t.Errorf("last layer = %q, want the image env capture", layers[3])
	}
}

func TestBuildImageSpecPrefersImageBuild(t *testing.T) {
	opts := types.CreateOpts{Image: "ghcr.io/org/dev:latest", ImageBuild: types.ImageBuild{Commands: []string{"RUN true"}}}
	spec := buildImageSpec(opts)
	if spec.RegistryTag != defaultBaseRegistryImage || len(spec.DockerfileCommands) != 0 || len(spec.Layers) != 3 {
		t.Fatalf("spec = %+v, want default base with 3 layers", spec)
	}
	opts.ImageBuild.Base = "nvidia/cuda:12.4.1-devel-ubuntu22.04"
	if spec := buildImageSpec(opts); spec.RegistryTag != opts.ImageBuild.Base {
		t.Fatalf("RegistryTag = %q, want recipe base", spec.RegistryTag)
	}
	// Without ImageBuild the old behaviour is unchanged.
	if spec := buildImageSpec(types.CreateOpts{Image: "im-abc"}); spec.ImageID != "im-abc" || len(spec.Layers) != 0 {
		t.Fatalf("im- spec = %+v", spec)
	}
	if spec := buildImageSpec(types.CreateOpts{}); spec.RegistryTag != defaultBaseRegistryImage || len(spec.DockerfileCommands) == 0 || len(spec.Layers) != 0 {
		t.Fatalf("default spec = %+v", spec)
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
	if req.Image.RegistryTag != "ubuntu:24.04" || len(req.Image.Layers) != 3 || req.Image.Layers[1][0] != "RUN echo hi" {
		t.Fatalf("image = %+v, want recipe build", req.Image)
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
