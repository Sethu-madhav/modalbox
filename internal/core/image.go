package core

import (
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

const (
	defaultBaseRegistryImage = "ubuntu:24.04"
	defaultGoVersion         = "go1.27.5"
)

const fallbackInitScript = `#!/usr/bin/env bash
set -euo pipefail

mkdir -p /home/dev/.ssh /etc/modalbox /run/sshd
chmod 700 /home/dev/.ssh

if [ ! -f /etc/ssh/ssh_host_ed25519_key ] && command -v ssh-keygen >/dev/null 2>&1; then
  ssh-keygen -A >/dev/null 2>&1 || true
fi

if [ -n "${MODALBOX_USER_ENV_B64:-}" ]; then
  ( umask 077 && printf '%s' "$MODALBOX_USER_ENV_B64" | base64 -d > /home/dev/.modalbox_env )
  chmod 600 /home/dev/.modalbox_env
  chown dev:dev /home/dev/.modalbox_env || true
  unset MODALBOX_USER_ENV_B64
fi

if [ "${1:-}" = "--bootstrap" ]; then
  if [ -n "${MODALBOX_SSH_PUBKEY:-}" ]; then
    printf '%s\n' "$MODALBOX_SSH_PUBKEY" > /home/dev/.ssh/authorized_keys
    chmod 600 /home/dev/.ssh/authorized_keys
    chown -R dev:dev /home/dev/.ssh
  fi
  umask 077
  {
    printf 'MODALBOX_AUTH_TOKEN=%q\n' "${MODALBOX_AUTH_TOKEN:-}"
    printf 'MODALBOX_SERVICES=%q\n' "${MODALBOX_SERVICES:-}"
    printf 'MODALBOX_PORT=%q\n' "${MODALBOX_PORT:-}"
  } > /etc/modalbox/config.env
  chmod 600 /etc/modalbox/config.env
  exit 0
fi

if [ -f /etc/modalbox/config.env ]; then
  # shellcheck disable=SC1091
  . /etc/modalbox/config.env
fi

if [ -n "${MODALBOX_SSH_PUBKEY:-}" ] && [ ! -f /home/dev/.ssh/authorized_keys ]; then
  printf '%s\n' "$MODALBOX_SSH_PUBKEY" > /home/dev/.ssh/authorized_keys
  chmod 600 /home/dev/.ssh/authorized_keys
  chown -R dev:dev /home/dev/.ssh
fi

exec sleep infinity
`

const fallbackDockerLazyScript = `#!/usr/bin/env bash
set -euo pipefail
REAL_DOCKER="/usr/bin/docker"
if [ ! -x "$REAL_DOCKER" ]; then
  echo "docker binary not installed" >&2
  exit 127
fi
if [ ! -S /var/run/docker.sock ] && command -v dockerd >/dev/null 2>&1; then
  nohup sudo dockerd >/var/log/dockerd.log 2>&1 &
  for _ in $(seq 1 30); do
    [ -S /var/run/docker.sock ] && break
    sleep 0.2
  done
fi
exec "$REAL_DOCKER" "$@"
`

// DefaultImageLayers returns tiered, cache-friendly DockerfileCommands layers
// applied on top of ubuntu:24.04 for default modalbox images:
//   - lite / gpu (gVisor): [slimBase, scripts]
//   - dev (gVisor):        [slimBase, devboxWithoutDocker, scripts]
//   - dev (VM):            [slimBase, devboxWithDocker, scripts]
//
// Because Modal caches each DockerfileCommands call as its own layer, keeping
// init.sh (and docker-lazy.sh) in the final layer ensures script changes never
// invalidate apt or toolchain caches.
func DefaultImageLayers(profile types.ProfileName, runtime types.Runtime, initScript, dockerLazyScript string) [][]string {
	includeDevbox := profile == types.ProfileDev || runtime == types.RuntimeVM
	includeDocker := runtime == types.RuntimeVM

	layers := make([][]string, 0, 3)
	layers = append(layers, slimBaseLayerCommands(false))
	if includeDevbox {
		layers = append(layers, devboxLayerCommands(includeDocker))
	}
	layers = append(layers, scriptsLayerCommands(initScript, dockerLazyScript, includeDocker))
	return layers
}

// slimBaseLayerCommands renders the slim modalbox base layer shared by lite,
// gpu, dev, and recipe images. It installs OpenSSH, Python, Git, procps, and
// the dev user without baking shared SSH host keys (modalbox-init generates
// unique host keys on first boot).
//
// With portable=true (recipe images), it also works on other Ubuntu
// 22.04/24.04 bases such as nvidia/cuda images: it checks /etc/os-release,
// clears the base image's ENTRYPOINT (Modal replaces only CMD, so a base
// ENTRYPOINT would otherwise wrap modalbox-init), preserves the base image's
// PATH, and installs imageEnvCaptureScript and /usr/local/lib/modalbox/services.
func slimBaseLayerCommands(portable bool) []string {
	pathEnv := "/usr/local/bin:/usr/local/go/bin:/home/dev/.local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	if portable {
		pathEnv = "/usr/local/bin:/usr/local/go/bin:/home/dev/.local/bin:$PATH"
	}

	cmds := []string{
		"ENV DEBIAN_FRONTEND=noninteractive",
		"RUN apt-get update && apt-get install -y --no-install-recommends " +
			"openssh-server openssh-client git curl ca-certificates sudo python3 python3-venv procps locales " +
			"&& locale-gen en_US.UTF-8 " +
			"&& rm -f /etc/ssh/ssh_host_*_key /etc/ssh/ssh_host_*_key.pub " +
			"&& rm -rf /var/lib/apt/lists/*",
		"RUN if id -u ubuntu >/dev/null 2>&1; then userdel -r ubuntu || true; fi " +
			"&& if getent group ubuntu >/dev/null 2>&1; then groupdel ubuntu || true; fi " +
			"&& (id -u dev >/dev/null 2>&1 || useradd -m -s /bin/bash -G sudo dev) " +
			"&& usermod -p '*' dev " +
			"&& echo 'dev ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/dev " +
			"&& chmod 0440 /etc/sudoers.d/dev",
		"RUN mkdir -p /run/sshd /etc/ssh/sshd_config.d " +
			"&& chmod 0755 /run/sshd " +
			"&& sed -i 's/^[[:space:]]*Subsystem[[:space:]]\\+sftp/# &/' /etc/ssh/sshd_config " +
			"&& printf '%s\\n' " +
			"'PubkeyAuthentication yes' " +
			"'PasswordAuthentication no' " +
			"'KbdInteractiveAuthentication no' " +
			"'PermitRootLogin no' " +
			"'AllowUsers dev' " +
			"'Subsystem sftp internal-sftp' " +
			"'PrintMotd no' " +
			"'ClientAliveInterval 30' " +
			"'ClientAliveCountMax 3' " +
			"'AcceptEnv LANG LC_*' " +
			"> /etc/ssh/sshd_config.d/modalbox.conf " +
			"&& ssh-keygen -t ed25519 -f /tmp/modalbox-sshd-test -N \"\" -q " +
			"&& /usr/sbin/sshd -t -h /tmp/modalbox-sshd-test " +
			"&& rm -f /tmp/modalbox-sshd-test /tmp/modalbox-sshd-test.pub",
		"RUN printf '%s\\n' 'export PATH=\"/usr/local/bin:/usr/local/go/bin:/home/dev/.local/bin:${PATH}\"' '[ -f /home/dev/.modalbox_env ] && . /home/dev/.modalbox_env' > /etc/profile.d/modalbox.sh " +
			"&& chmod 0644 /etc/profile.d/modalbox.sh " +
			"&& { printf '%s\\n' 'export PATH=\"/usr/local/bin:/usr/local/go/bin:/home/dev/.local/bin:${PATH}\"' '[ -f /home/dev/.modalbox_env ] && . /home/dev/.modalbox_env'; [ -f /home/dev/.bashrc ] && cat /home/dev/.bashrc || true; } > /home/dev/.bashrc.tmp " +
			"&& mv /home/dev/.bashrc.tmp /home/dev/.bashrc " +
			"&& mkdir -p /home/dev/.ssh /home/dev/.local/bin /home/dev/workspace /etc/modalbox /var/lock/modalbox " +
			"&& chmod 0700 /home/dev/.ssh " +
			"&& chown -R dev:dev /home/dev " +
			"&& chown dev:dev /var/lock/modalbox " +
			"&& chmod 0775 /var/lock/modalbox",
		"ENV LANG=en_US.UTF-8 LC_ALL=en_US.UTF-8 PATH=" + pathEnv,
		"WORKDIR /home/dev/workspace",
	}

	if !portable {
		return cmds
	}
	captureB64 := base64.StdEncoding.EncodeToString([]byte(imageEnvCaptureScript))
	head := []string{
		"RUN " + recipeBaseCheck,
		"ENTRYPOINT []",
	}
	cmds = append(head, cmds...)
	return append(cmds,
		fmt.Sprintf("RUN mkdir -p /usr/local/lib/modalbox/services && chmod 0755 /usr/local/lib/modalbox /usr/local/lib/modalbox/services && printf '%%s' '%s' | base64 -d > %s && chmod 0755 %s", captureB64, imageEnvCapturePath, imageEnvCapturePath),
	)
}

// devboxLayerCommands returns the developer toolchain layer added only for dev
// and VM boxes (kept in step with image/Dockerfile). Docker CE is installed
// only when includeDocker is true (VM runtime).
func devboxLayerCommands(includeDocker bool) []string {
	cmds := []string{
		"RUN apt-get update && apt-get install -y --no-install-recommends " +
			"tmux ripgrep fd-find jq gnupg build-essential python3-pip unzip wget iproute2 netcat-openbsd " +
			"&& ln -sf /usr/bin/fdfind /usr/local/bin/fd " +
			"&& rm -rf /var/lib/apt/lists/*",
		"RUN install -m 0755 -d /etc/apt/keyrings " +
			"&& (curl -fsSL https://cli.github.com/packages/githubcli-archive-keyring.gpg -o /etc/apt/keyrings/githubcli-archive-keyring.gpg " +
			"&& chmod go+r /etc/apt/keyrings/githubcli-archive-keyring.gpg " +
			"&& echo \"deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main\" > /etc/apt/sources.list.d/github-cli.list " +
			"&& apt-get update && apt-get install -y --no-install-recommends gh) " +
			"|| (rm -f /etc/apt/sources.list.d/github-cli.list && apt-get update && apt-get install -y --no-install-recommends gh || true) " +
			"&& rm -rf /var/lib/apt/lists/*",
		"RUN install -m 0755 -d /etc/apt/keyrings " +
			"&& curl -fsSL https://deb.nodesource.com/gpgkey/nodesource-repo.gpg.key | gpg --dearmor -o /etc/apt/keyrings/nodesource.gpg " +
			"&& chmod a+r /etc/apt/keyrings/nodesource.gpg " +
			"&& echo \"deb [signed-by=/etc/apt/keyrings/nodesource.gpg] https://deb.nodesource.com/node_22.x nodistro main\" > /etc/apt/sources.list.d/nodesource.list " +
			"&& apt-get update && apt-get install -y --no-install-recommends nodejs " +
			"&& rm -rf /var/lib/apt/lists/*",
		"RUN ARCH=\"$(dpkg --print-architecture)\" " +
			"&& curl -fsSL \"https://go.dev/dl/" + defaultGoVersion + ".linux-${ARCH}.tar.gz\" | tar -C /usr/local -xz",
		"RUN npm install -g --prefix /usr/local @anthropic-ai/claude-code @openai/codex " +
			"&& (npm cache clean --force || true) " +
			"&& mkdir -p /home/dev/.claude /home/dev/.codex " +
			"&& chown -R dev:dev /home/dev",
	}
	if includeDocker {
		cmds = append(cmds,
			"RUN install -m 0755 -d /etc/apt/keyrings "+
				"&& curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc "+
				"&& chmod a+r /etc/apt/keyrings/docker.asc "+
				"&& echo \"deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable\" > /etc/apt/sources.list.d/docker.list "+
				"&& apt-get update && apt-get install -y --no-install-recommends docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin "+
				"&& rm -rf /var/lib/apt/lists/*",
			"RUN (getent group docker >/dev/null 2>&1 || groupadd docker) "+
				"&& usermod -aG docker dev "+
				"&& chown dev:docker /var/lock/modalbox "+
				"&& chmod 0775 /var/lock/modalbox "+
				"&& mv /usr/bin/docker /usr/local/bin/docker.real",
		)
	}
	return cmds
}

// scriptsLayerCommands returns the final layer that installs modalbox-init
// (and the lazy docker wrapper when includeDocker is true). Keeping scripts
// in their own last layer ensures editing init.sh or docker-lazy.sh never
// busts Modal's cache for base, toolchain, or recipe layers.
func scriptsLayerCommands(initScript, dockerLazyScript string, includeDocker bool) []string {
	if strings.TrimSpace(initScript) == "" {
		initScript = fallbackInitScript
	}
	initB64 := base64.StdEncoding.EncodeToString([]byte(initScript))

	cmds := []string{
		fmt.Sprintf("RUN printf '%%s' '%s' | base64 -d > /usr/local/bin/modalbox-init && chmod 0755 /usr/local/bin/modalbox-init", initB64),
	}
	if includeDocker {
		if strings.TrimSpace(dockerLazyScript) == "" {
			dockerLazyScript = fallbackDockerLazyScript
		}
		dockerB64 := base64.StdEncoding.EncodeToString([]byte(dockerLazyScript))
		cmds = append(cmds,
			fmt.Sprintf("RUN printf '%%s' '%s' | base64 -d > /usr/local/bin/docker && chmod 0755 /usr/local/bin/docker && ln -sf /usr/local/bin/docker /usr/bin/docker", dockerB64),
		)
	}
	return cmds
}

// recipeBaseCheck fails the image build early, with a clear message, when a
// recipe's base image is not one the modalbox layer is known to install on.
// Ubuntu 22.04 and 24.04 cover the CUDA images these workloads use.
const recipeBaseCheck = `. /etc/os-release 2>/dev/null || { echo "modalbox: recipe base image has no /etc/os-release; use an Ubuntu 22.04 or 24.04 based image" >&2; exit 1; }; ` +
	`case "${ID:-}:${VERSION_ID:-}" in ubuntu:22.04|ubuntu:24.04) ;; *) echo "modalbox: recipe base image must be Ubuntu 22.04 or 24.04 based (found ${ID:-unknown} ${VERSION_ID:-unknown})" >&2; exit 1 ;; esac`

// imageEnvCapturePath is where the portable modalbox layer installs
// imageEnvCaptureScript.
const imageEnvCapturePath = "/usr/local/lib/modalbox/capture-image-env"

// ImageEnvProfilePath is the login-shell profile that records the image's ENV.
const ImageEnvProfilePath = "/etc/profile.d/00-modalbox-image-env.sh"

// imageEnvCaptureScript records the environment that the image's ENV
// instructions set (the base image's, such as CUDA's PATH and
// LD_LIBRARY_PATH, and the recipe's) in ImageEnvProfilePath. SSH sessions,
// `su -l` and sudo do not inherit a container's ENV, so without this a CUDA
// base image's nvcc and libraries would be missing in every login shell.
// *PATH variables are prepended to the login value; other variables are set
// only when the login environment does not already set them. The output is
// POSIX sh (single-quoted values) because /etc/profile is read by sh too.
const imageEnvCaptureScript = `#!/usr/bin/env bash
set -euo pipefail
out="` + ImageEnvProfilePath + `"
tmp="${out}.tmp.$$"
# Single-quote $1 for sh. sed rather than ${1//...} because bash versions
# disagree on backslashes in a double-quoted replacement.
sq() { printf "'%s'" "$(printf '%s' "$1" | sed "s/'/'\\\\''/g")"; }
{
  echo '# Generated at image build by modalbox: the image ENV, for login shells.'
  while IFS= read -r -d '' kv; do
    k="${kv%%=*}"
    v="${kv#*=}"
    [[ "$k" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] || continue
    case "$k" in
      HOME|HOSTNAME|PWD|OLDPWD|SHLVL|_|TERM|USER|LOGNAME|SHELL|MAIL|DEBIAN_FRONTEND|MODAL_*|MODALBOX_*) continue ;;
    esac
    if [[ "$k" == *PATH ]]; then
      printf 'export %s=%s"${%s:+:$%s}"
' "$k" "$(sq "$v")" "$k" "$k"
    else
      printf '[ -n "${%s+x}" ] || export %s=%s
' "$k" "$k" "$(sq "$v")"
    fi
  done < <(env -0)
} >"$tmp"
chmod 0644 "$tmp"
mv -f "$tmp" "$out"
hook='[ -f ` + ImageEnvProfilePath + ` ] && . ` + ImageEnvProfilePath + `'
rc=/home/dev/.bashrc
if [ -f "$rc" ] && ! grep -qF '` + ImageEnvProfilePath + `' "$rc"; then
  { printf '%s
' "$hook"; cat "$rc"; } >"${rc}.tmp.$$"
  chown dev:dev "${rc}.tmp.$$" 2>/dev/null || true
  mv -f "${rc}.tmp.$$" "$rc"
fi
`

// RecipeImageLayers returns the image layers for a recipe build, in order:
// the portable slim modalbox base layer, one layer per recipe command (so
// editing one command reuses the cached layers before it), a layer that
// records the resulting image ENV for login shells, and a final layer that
// installs modalbox-init (so editing init.sh never busts recipe build caches).
// Modal caches per DockerfileCommands call, so each element is built and
// cached separately.
func RecipeImageLayers(initScript string, commands []string) [][]string {
	layers := make([][]string, 0, len(commands)+3)
	layers = append(layers, slimBaseLayerCommands(true))
	for _, c := range commands {
		layers = append(layers, []string{c})
	}
	layers = append(layers, []string{"RUN " + imageEnvCapturePath})
	return append(layers, scriptsLayerCommands(initScript, "", false))
}
