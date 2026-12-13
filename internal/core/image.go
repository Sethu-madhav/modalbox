package core

import (
	"encoding/base64"
	"fmt"
	"strings"
)

const defaultBaseRegistryImage = "ubuntu:24.04"

const fallbackInitScript = `#!/usr/bin/env bash
set -euo pipefail

mkdir -p /home/dev/.ssh /etc/modalbox /run/sshd
chmod 700 /home/dev/.ssh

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
    printf 'MODALBOX_PORT=%q\n' "${MODALBOX_PORT:-3773}"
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

// DefaultImageCommands returns Dockerfile instructions applied on top of
// ubuntu:24.04 to construct the universal modalbox devbox image directly on Modal.
func DefaultImageCommands(initScript, dockerLazyScript string) []string {
	return modalboxLayerCommands(initScript, dockerLazyScript, false)
}

// modalboxLayerCommands renders the modalbox layer. With portable=false it is
// the default image's layer for ubuntu:24.04, kept in step with
// image/Dockerfile. With portable=true (recipe images) it also works on other
// Ubuntu 22.04/24.04 bases such as nvidia/cuda images: it checks the base OS,
// clears the base image's ENTRYPOINT (Modal replaces only CMD, so a base
// ENTRYPOINT would otherwise wrap modalbox-init), picks the Docker apt suite
// from /etc/os-release instead of assuming noble, keeps the base image's PATH,
// and installs the script RecipeImageEnvCaptureCommand runs.
func modalboxLayerCommands(initScript, dockerLazyScript string, portable bool) []string {
	if strings.TrimSpace(initScript) == "" {
		initScript = fallbackInitScript
	}
	if strings.TrimSpace(dockerLazyScript) == "" {
		dockerLazyScript = fallbackDockerLazyScript
	}

	initB64 := base64.StdEncoding.EncodeToString([]byte(initScript))
	dockerB64 := base64.StdEncoding.EncodeToString([]byte(dockerLazyScript))

	dockerSuite := "noble"
	pathEnv := "/usr/local/bin:/usr/local/go/bin:/home/dev/.local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	if portable {
		dockerSuite = "$(. /etc/os-release && echo \"$VERSION_CODENAME\")"
		pathEnv = "/usr/local/bin:/usr/local/go/bin:/home/dev/.local/bin:$PATH"
	}

	cmds := []string{
		"ENV DEBIAN_FRONTEND=noninteractive",
		"RUN apt-get update && apt-get install -y --no-install-recommends " +
			"openssh-server openssh-client tmux git ripgrep fd-find jq curl ca-certificates gnupg " +
			"build-essential sudo python3 python3-pip python3-venv unzip wget iproute2 netcat-openbsd procps locales " +
			"&& ln -sf /usr/bin/fdfind /usr/local/bin/fd " +
			"&& locale-gen en_US.UTF-8 " +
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
			"&& { GO_VER=\"$(curl -fsSL 'https://go.dev/VERSION?m=text' | head -n1 || true)\" && [ -n \"${GO_VER}\" ] || GO_VER=\"go1.24.2\"; } " +
			"&& curl -fsSL \"https://go.dev/dl/${GO_VER}.linux-${ARCH}.tar.gz\" | tar -C /usr/local -xz",
		"RUN install -m 0755 -d /etc/apt/keyrings " +
			"&& curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc " +
			"&& chmod a+r /etc/apt/keyrings/docker.asc " +
			"&& echo \"deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu " + dockerSuite + " stable\" > /etc/apt/sources.list.d/docker.list " +
			"&& apt-get update && apt-get install -y --no-install-recommends docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin " +
			"&& rm -rf /var/lib/apt/lists/*",
		"RUN if id -u ubuntu >/dev/null 2>&1; then userdel -r ubuntu || true; fi " +
			"&& if getent group ubuntu >/dev/null 2>&1; then groupdel ubuntu || true; fi " +
			"&& (getent group docker >/dev/null 2>&1 || groupadd docker) " +
			"&& (id -u dev >/dev/null 2>&1 || useradd -m -s /bin/bash -G sudo,docker dev) " +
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
			"&& ssh-keygen -A && /usr/sbin/sshd -t",
		"RUN printf '%s\\n' 'export PATH=\"/usr/local/bin:/usr/local/go/bin:/home/dev/.local/bin:${PATH}\"' '[ -f /home/dev/.modalbox_env ] && . /home/dev/.modalbox_env' > /etc/profile.d/modalbox.sh " +
			"&& chmod 0644 /etc/profile.d/modalbox.sh " +
			"&& { printf '%s\\n' 'export PATH=\"/usr/local/bin:/usr/local/go/bin:/home/dev/.local/bin:${PATH}\"' '[ -f /home/dev/.modalbox_env ] && . /home/dev/.modalbox_env'; [ -f /home/dev/.bashrc ] && cat /home/dev/.bashrc || true; } > /home/dev/.bashrc.tmp " +
			"&& mv /home/dev/.bashrc.tmp /home/dev/.bashrc " +
			"&& chown dev:dev /home/dev/.bashrc",
		"RUN npm install -g --prefix /usr/local @anthropic-ai/claude-code @openai/codex " +
			"&& (npm install -g --prefix /usr/local t3 || true) " +
			"&& (npm cache clean --force || true) " +
			"&& mkdir -p /home/dev/.claude /home/dev/.codex /home/dev/.t3 /home/dev/.ssh /home/dev/.local/bin /home/dev/workspace /etc/modalbox /var/lock/modalbox " +
			"&& chmod 0700 /home/dev/.ssh " +
			"&& chown -R dev:dev /home/dev " +
			"&& chown dev:docker /var/lock/modalbox " +
			"&& chmod 0775 /var/lock/modalbox",
		"RUN mv /usr/bin/docker /usr/local/bin/docker.real",
		fmt.Sprintf("RUN printf '%%s' '%s' | base64 -d > /usr/local/bin/docker && chmod 0755 /usr/local/bin/docker && ln -sf /usr/local/bin/docker /usr/bin/docker", dockerB64),
		fmt.Sprintf("RUN printf '%%s' '%s' | base64 -d > /usr/local/bin/modalbox-init && chmod 0755 /usr/local/bin/modalbox-init", initB64),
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

// recipeBaseCheck fails the image build early, with a clear message, when a
// recipe's base image is not one the modalbox layer is known to install on.
// The layer uses apt, Ubuntu package names (fd-find, ripgrep from universe),
// the Ubuntu Docker CE repository, and NodeSource; Ubuntu 22.04 and 24.04
// cover the CUDA images these workloads use.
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
// the portable modalbox layer, one layer per recipe command (so editing one
// command reuses the cached layers before it), and a final layer that records
// the resulting image ENV for login shells. Modal caches per
// DockerfileCommands call, so each element is built and cached separately.
func RecipeImageLayers(initScript, dockerLazyScript string, commands []string) [][]string {
	layers := make([][]string, 0, len(commands)+2)
	layers = append(layers, modalboxLayerCommands(initScript, dockerLazyScript, true))
	for _, c := range commands {
		layers = append(layers, []string{c})
	}
	return append(layers, []string{"RUN " + imageEnvCapturePath})
}
