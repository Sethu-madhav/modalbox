# Universal Modalbox devbox image.
# Build from the image/ directory:
#   docker build -t modalbox-devbox:latest image/
FROM ubuntu:24.04

ARG DEBIAN_FRONTEND=noninteractive
ARG TARGETARCH
ARG GO_VERSION=""

# Core developer toolchain, SSH server, and utilities.
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        openssh-server \
        openssh-client \
        tmux \
        git \
        ripgrep \
        fd-find \
        jq \
        curl \
        ca-certificates \
        gnupg \
        build-essential \
        sudo \
        python3 \
        python3-pip \
        python3-venv \
        unzip \
        wget \
        iproute2 \
        netcat-openbsd \
        procps \
        locales \
    && ln -sf /usr/bin/fdfind /usr/local/bin/fd \
    && locale-gen en_US.UTF-8 \
    && rm -rf /var/lib/apt/lists/*

# GitHub CLI (gh) from official apt repository with fallback to Ubuntu archive.
RUN install -m 0755 -d /etc/apt/keyrings \
    && (curl -fsSL https://cli.github.com/packages/githubcli-archive-keyring.gpg \
            -o /etc/apt/keyrings/githubcli-archive-keyring.gpg \
        && chmod go+r /etc/apt/keyrings/githubcli-archive-keyring.gpg \
        && echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main" \
            > /etc/apt/sources.list.d/github-cli.list \
        && apt-get update \
        && apt-get install -y --no-install-recommends gh) \
    || (rm -f /etc/apt/sources.list.d/github-cli.list \
        && apt-get update \
        && apt-get install -y --no-install-recommends gh || true) \
    && rm -rf /var/lib/apt/lists/*

# Node.js 22 LTS from NodeSource apt repository.
RUN install -m 0755 -d /etc/apt/keyrings \
    && curl -fsSL https://deb.nodesource.com/gpgkey/nodesource-repo.gpg.key \
        | gpg --dearmor -o /etc/apt/keyrings/nodesource.gpg \
    && chmod a+r /etc/apt/keyrings/nodesource.gpg \
    && echo "deb [signed-by=/etc/apt/keyrings/nodesource.gpg] https://deb.nodesource.com/node_22.x nodistro main" \
        > /etc/apt/sources.list.d/nodesource.list \
    && apt-get update \
    && apt-get install -y --no-install-recommends nodejs \
    && rm -rf /var/lib/apt/lists/*

# Go toolchain (latest stable for TARGETARCH amd64/arm64) installed to /usr/local/go.
RUN ARCH="${TARGETARCH:-$(dpkg --print-architecture)}" \
    && GO_VER="${GO_VERSION}" \
    && if [ -z "${GO_VER}" ]; then \
        GO_VER="$(curl -fsSL 'https://go.dev/VERSION?m=text' | head -n1 || true)"; \
    fi \
    && [ -n "${GO_VER}" ] || GO_VER="go1.24.2" \
    && curl -fsSL "https://go.dev/dl/${GO_VER}.linux-${ARCH}.tar.gz" \
        | tar -C /usr/local -xz

# Docker CE (installed without starting dockerd eagerly; lazy-started by /usr/local/bin/docker).
RUN install -m 0755 -d /etc/apt/keyrings \
    && curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc \
    && chmod a+r /etc/apt/keyrings/docker.asc \
    && echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable" \
        > /etc/apt/sources.list.d/docker.list \
    && apt-get update \
    && apt-get install -y --no-install-recommends \
        docker-ce \
        docker-ce-cli \
        containerd.io \
        docker-buildx-plugin \
        docker-compose-plugin \
    && rm -rf /var/lib/apt/lists/*

# Create dev user (reclaiming UID/GID 1000 from Ubuntu 24.04's default ubuntu user cleanly),
# unlock for SSH pubkey authentication (password login remains disabled), and grant passwordless sudo.
RUN if id -u ubuntu >/dev/null 2>&1; then userdel -r ubuntu || true; fi \
    && if getent group ubuntu >/dev/null 2>&1; then groupdel ubuntu || true; fi \
    && (getent group docker >/dev/null 2>&1 || groupadd docker) \
    && useradd -m -s /bin/bash -G sudo,docker dev \
    && usermod -p '*' dev \
    && echo "dev ALL=(ALL) NOPASSWD:ALL" > /etc/sudoers.d/dev \
    && chmod 0440 /etc/sudoers.d/dev

# Configure OpenSSH for on-demand inetd stdio mode (`sshd -i -e`) with SFTP support and zero idle RAM.
RUN mkdir -p /run/sshd /etc/ssh/sshd_config.d \
    && chmod 0755 /run/sshd \
    && sed -i 's/^[[:space:]]*Subsystem[[:space:]]\+sftp/# &/' /etc/ssh/sshd_config \
    && printf '%s\n' \
        'PubkeyAuthentication yes' \
        'PasswordAuthentication no' \
        'KbdInteractiveAuthentication no' \
        'PermitRootLogin no' \
        'AllowUsers dev' \
        'Subsystem sftp internal-sftp' \
        'PrintMotd no' \
        'ClientAliveInterval 30' \
        'ClientAliveCountMax 3' \
        'AcceptEnv LANG LC_*' \
        > /etc/ssh/sshd_config.d/modalbox.conf \
    && ssh-keygen -A \
    && /usr/sbin/sshd -t

# Ensure SSH login shells and non-login SSH commands inherit PATH and injected .env variables.
RUN printf '%s\n' \
    'export PATH="/usr/local/bin:/usr/local/go/bin:/home/dev/.local/bin:${PATH}"' \
    '[ -f /home/dev/.modalbox_env ] && . /home/dev/.modalbox_env' \
    > /etc/profile.d/modalbox.sh \
    && chmod 0644 /etc/profile.d/modalbox.sh \
    && { printf '%s\n' \
        'export PATH="/usr/local/bin:/usr/local/go/bin:/home/dev/.local/bin:${PATH}"' \
        '[ -f /home/dev/.modalbox_env ] && . /home/dev/.modalbox_env'; \
        [ -f /home/dev/.bashrc ] && cat /home/dev/.bashrc || true; } > /home/dev/.bashrc.tmp \
    && mv /home/dev/.bashrc.tmp /home/dev/.bashrc \
    && chown dev:dev /home/dev/.bashrc

# Install coding agent CLIs into /usr/local/bin and prepare persistent home config directories.
RUN npm install -g --prefix /usr/local @anthropic-ai/claude-code @openai/codex \
    && (npm install -g --prefix /usr/local t3 || true) \
    && (npm cache clean --force || true) \
    && mkdir -p \
        /home/dev/.claude \
        /home/dev/.codex \
        /home/dev/.t3 \
        /home/dev/.ssh \
        /home/dev/.local/bin \
        /home/dev/workspace \
    && chmod 0700 /home/dev/.ssh \
    && chown -R dev:dev /home/dev

# Wrap real docker CLI with lazy dockerd launcher (0 MB idle RAM until docker is actually invoked).
RUN mv /usr/bin/docker /usr/local/bin/docker.real \
    && mkdir -p /var/lock/modalbox \
    && chown dev:docker /var/lock/modalbox \
    && chmod 0775 /var/lock/modalbox
COPY docker-lazy.sh /usr/local/bin/docker
RUN chmod 0755 /usr/local/bin/docker \
    && ln -sf /usr/local/bin/docker /usr/bin/docker

# Install fast, idempotent entrypoint/bootstrap script.
COPY init.sh /usr/local/bin/modalbox-init
RUN chmod 0755 /usr/local/bin/modalbox-init

ENV LANG=en_US.UTF-8 \
    LC_ALL=en_US.UTF-8 \
    PATH="/usr/local/bin:/usr/local/go/bin:/home/dev/.local/bin:${PATH}"

WORKDIR /home/dev/workspace
ENTRYPOINT ["/usr/local/bin/modalbox-init"]
