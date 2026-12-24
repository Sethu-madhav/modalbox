#!/usr/bin/env bash
# Fast, idempotent entrypoint & bootstrap script for Modalbox sandboxes.
#
# Runs in two modes:
#   1. Bootstrap mode (`modalbox-init --bootstrap`):
#      Persists env configuration to /etc/modalbox/config.env, installs SSH
#      authorized keys, starts optional enabled HTTP services, and exits 0.
#   2. Entrypoint mode (`modalbox-init`):
#      Loads persisted /etc/modalbox/config.env (for Persistent Sandbox resumes
#      where env vars are not re-injected), ensures SSH runtime dirs/keys and
#      optional HTTP services are up, then waits cleanly for SIGTERM/SIGINT.
#      With --box-id=ID, a configuration saved for another box starts no services:
#      it came with the snapshot, and this box's own is about to be bootstrapped.
#
# Neither dockerd nor an idle sshd daemon is started eagerly; both are strictly
# on-demand (docker via /usr/local/bin/docker, ssh via `sshd -i -e`).
set -euo pipefail

CONFIG_DIR="/etc/modalbox"
CONFIG_ENV="${CONFIG_DIR}/config.env"
RUN_DIR="/run/modalbox"
# Recipe services: MODALBOX_SERVICES names a service, and
# ${SERVICE_DIR}/<name>.sh (written by `modalbox up --recipe` once setup has
# succeeded) is the script that runs it as the dev user in a login shell.
SERVICE_DIR="/usr/local/lib/modalbox/services"
SERVICE_LOG_DIR="/var/log"
DEV_USER="dev"
DEV_HOME="/home/dev"
BOOTSTRAP_MODE=0
BOX_ID=""

for arg in "$@"; do
    case "$arg" in
        --bootstrap)
            BOOTSTRAP_MODE=1
            ;;
        --box-id=*)
            BOX_ID="${arg#--box-id=}"
            ;;
    esac
done

shell_quote() {
    printf "'%s'" "${1//\'/\'\\\'\'}"
}

# Capture any explicitly provided env overrides before loading persisted config.
ENV_AUTH_TOKEN="${MODALBOX_AUTH_TOKEN:-}"
# An empty MODALBOX_SERVICES means "no services", also if the filesystem this
# sandbox started from has one on record; only an unset one leaves the record alone.
ENV_SERVICES="${MODALBOX_SERVICES:-}"
ENV_SERVICES_SET="${MODALBOX_SERVICES+1}"
ENV_PORT="${MODALBOX_PORT:-}"
ENV_RUNTIME="${MODALBOX_RUNTIME:-}"
ENV_BOX_ID="${MODALBOX_BOX_ID:-}"
ENV_SSH_PUBKEY="${MODALBOX_SSH_PUBKEY:-}"
ENV_USER_ENV_B64="${MODALBOX_USER_ENV_B64:-}"

load_config() {
    if [ -f "$CONFIG_ENV" ]; then
        # shellcheck disable=SC1090
        source "$CONFIG_ENV"
    fi

    MODALBOX_AUTH_TOKEN="${MODALBOX_AUTH_TOKEN:-}"
    MODALBOX_SERVICES="${MODALBOX_SERVICES:-}"
    MODALBOX_PORT="${MODALBOX_PORT:-3773}"
    MODALBOX_RUNTIME="${MODALBOX_RUNTIME:-}"
    MODALBOX_BOX_ID="${MODALBOX_BOX_ID:-}"
}

load_config

[ -n "$ENV_AUTH_TOKEN" ] && MODALBOX_AUTH_TOKEN="$ENV_AUTH_TOKEN"
[ -n "$ENV_SERVICES_SET" ] && MODALBOX_SERVICES="$ENV_SERVICES"
[ -n "$ENV_PORT" ] && MODALBOX_PORT="$ENV_PORT"
[ -n "$ENV_RUNTIME" ] && MODALBOX_RUNTIME="$ENV_RUNTIME"
[ -n "$ENV_BOX_ID" ] && MODALBOX_BOX_ID="$ENV_BOX_ID"

persist_config() {
    mkdir -p "$CONFIG_DIR"
    chmod 0700 "$CONFIG_DIR"
    local tmp="${CONFIG_ENV}.tmp.$$"
    {
        echo "# Persisted modalbox sandbox configuration (managed by modalbox-init)"
        echo "MODALBOX_AUTH_TOKEN=$(shell_quote "$MODALBOX_AUTH_TOKEN")"
        echo "MODALBOX_SERVICES=$(shell_quote "$MODALBOX_SERVICES")"
        echo "MODALBOX_PORT=$(shell_quote "$MODALBOX_PORT")"
        echo "MODALBOX_RUNTIME=$(shell_quote "$MODALBOX_RUNTIME")"
        echo "MODALBOX_BOX_ID=$(shell_quote "$MODALBOX_BOX_ID")"
    } >"$tmp"
    chmod 0600 "$tmp"
    mv -f "$tmp" "$CONFIG_ENV"
}

if [ -n "$ENV_AUTH_TOKEN" ] || [ -n "$ENV_SERVICES_SET" ] || [ -n "$ENV_PORT" ] || [ -n "$ENV_RUNTIME" ] \
    || { [ ! -f "$CONFIG_ENV" ] && [ -n "$MODALBOX_AUTH_TOKEN$MODALBOX_SERVICES" ]; }; then
    persist_config
fi

setup_ssh() {
    mkdir -p /run/sshd
    chmod 0755 /run/sshd

    # Generate host keys only if missing (Dockerfile pre-generates them).
    if [ ! -f /etc/ssh/ssh_host_ed25519_key ] && command -v ssh-keygen >/dev/null 2>&1; then
        ssh-keygen -A >/dev/null 2>&1 || true
    fi

    if [ -n "$ENV_SSH_PUBKEY" ] && id -u "$DEV_USER" >/dev/null 2>&1; then
        local ssh_dir="${DEV_HOME}/.ssh"
        local auth_keys="${ssh_dir}/authorized_keys"
        mkdir -p "$ssh_dir"
        chmod 0700 "$ssh_dir"
        touch "$auth_keys"
        chmod 0600 "$auth_keys"

        local line
        while IFS= read -r line; do
            line="${line#"${line%%[![:space:]]*}"}"
            line="${line%"${line##*[![:space:]]}"}"
            [ -z "$line" ] && continue
            if ! grep -qxF "$line" "$auth_keys" 2>/dev/null; then
                printf '%s\n' "$line" >>"$auth_keys"
            fi
        done <<<"$ENV_SSH_PUBKEY"

        chown -R "${DEV_USER}:${DEV_USER}" "$ssh_dir"
    fi
}

ensure_workspace_dirs() {
    mkdir -p /var/lock/modalbox
    chmod 0775 /var/lock/modalbox
    if id -u "$DEV_USER" >/dev/null 2>&1 && getent group docker >/dev/null 2>&1; then
        chown "${DEV_USER}:docker" /var/lock/modalbox
    elif id -u "$DEV_USER" >/dev/null 2>&1; then
        chown "${DEV_USER}:${DEV_USER}" /var/lock/modalbox
    fi

    if ! id -u "$DEV_USER" >/dev/null 2>&1; then
        return 0
    fi
    local dir
    for dir in "${DEV_HOME}/workspace" "${DEV_HOME}/.claude" "${DEV_HOME}/.codex" "${DEV_HOME}/.t3"; do
        if [ ! -d "$dir" ]; then
            mkdir -p "$dir"
            chown "${DEV_USER}:${DEV_USER}" "$dir"
        fi
    done
}

setup_user_env() {
    if [ -z "$ENV_USER_ENV_B64" ]; then
        return 0
    fi
    local env_file="${DEV_HOME}/.modalbox_env"
    local tmp_file="${env_file}.tmp.$$"
    mkdir -p "$DEV_HOME"
    if ! ( umask 077 && printf '%s' "$ENV_USER_ENV_B64" | base64 -d >"$tmp_file" ); then
        rm -f "$tmp_file"
        echo "modalbox-init: failed to decode MODALBOX_USER_ENV_B64" >&2
        return 1
    fi
    chmod 0600 "$tmp_file"
    if id -u "$DEV_USER" >/dev/null 2>&1; then
        chown "${DEV_USER}:${DEV_USER}" "$tmp_file"
    fi
    mv -f "$tmp_file" "$env_file"

    local env_hook='[ -f /home/dev/.modalbox_env ] && . /home/dev/.modalbox_env'
    local bashrc="${DEV_HOME}/.bashrc"
    if [ -f "$bashrc" ]; then
        if ! grep -qF '.modalbox_env' "$bashrc" 2>/dev/null; then
            local tmp_rc="${bashrc}.tmp.$$"
            { printf '%s\n' "$env_hook"; cat "$bashrc"; } >"$tmp_rc"
            if id -u "$DEV_USER" >/dev/null 2>&1; then
                chown "${DEV_USER}:${DEV_USER}" "$tmp_rc"
            fi
            mv -f "$tmp_rc" "$bashrc"
        fi
    elif [ -d "$DEV_HOME" ]; then
        printf '%s\n' "$env_hook" >"$bashrc"
        if id -u "$DEV_USER" >/dev/null 2>&1; then
            chown "${DEV_USER}:${DEV_USER}" "$bashrc"
        fi
    fi
    if [ -d /etc/profile.d ] && [ -w /etc/profile.d ]; then
        local prof="/etc/profile.d/modalbox.sh"
        if [ ! -f "$prof" ] || ! grep -qF '.modalbox_env' "$prof" 2>/dev/null; then
            printf '%s\n' "$env_hook" >>"$prof"
            chmod 0644 "$prof" 2>/dev/null || true
        fi
    fi

    unset ENV_USER_ENV_B64 MODALBOX_USER_ENV_B64
}

service_enabled() {
    local target="$1"
    local raw="${MODALBOX_SERVICES}"
    [ -z "$raw" ] && return 1

    local target_lc item item_lc
    target_lc="$(printf '%s' "$target" | tr '[:upper:]' '[:lower:]')"
    IFS=',' read -ra items <<<"$raw"
    for item in "${items[@]}"; do
        item="${item#"${item%%[![:space:]]*}"}"
        item="${item%"${item##*[![:space:]]}"}"
        item_lc="$(printf '%s' "$item" | tr '[:upper:]' '[:lower:]')"
        if [ "$item_lc" = "$target_lc" ]; then
            return 0
        fi
    done
    return 1
}

pid_alive() {
    local pid_file="$1"
    [ -f "$pid_file" ] || return 1
    local pid
    pid="$(cat "$pid_file" 2>/dev/null || true)"
    [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null
}

write_node_proxy_script() {
    local script_path="$1"
    cat >"$script_path" <<'EOF'
'use strict';

const http = require('http');
const net = require('net');
const crypto = require('crypto');
const childProcess = require('child_process');

const listenPort = parseInt(process.env.MODALBOX_PORT || '3773', 10);
const upstreamHost = process.env.MODALBOX_UPSTREAM_HOST || '127.0.0.1';
const upstreamPort = parseInt(process.env.MODALBOX_UPSTREAM_PORT || String(listenPort + 1), 10);
const authToken = process.env.MODALBOX_AUTH_TOKEN || '';
const mode = process.env.MODALBOX_PROXY_MODE || 'fallback';
const sshdBin = process.env.MODALBOX_SSHD_BIN || '/usr/sbin/sshd';
const sshdArgs = process.env.MODALBOX_SSHD_ARGS
  ? JSON.parse(process.env.MODALBOX_SSHD_ARGS)
  : ['-i', '-e'];

const WS_GUID = '258EAFA5-E914-47DA-95CA-C5AB0DC85B11';
const WS_MAX_FRAME_BYTES = 64 * 1024 * 1024;
const WS_CLOSE_NORMAL = Buffer.from([0x88, 0x02, 0x03, 0xe8]);

function isAuthorized(req) {
  if (!authToken) return false;
  const header = req.headers['authorization'];
  if (typeof header !== 'string') {
    return false;
  }
  const match = /^Bearer\s+(.+)$/i.exec(header.trim());
  if (!match) {
    return false;
  }
  const given = Buffer.from(match[1]);
  const expected = Buffer.from(authToken);
  if (given.length !== expected.length) {
    return false;
  }
  return crypto.timingSafeEqual(given, expected);
}

function sendJSON(res, status, payload) {
  const body = JSON.stringify(payload);
  res.writeHead(status, {
    'Content-Type': 'application/json',
    'Content-Length': Buffer.byteLength(body),
  });
  res.end(body);
}

function encodeWSFrame(opcode, payload) {
  const data = Buffer.isBuffer(payload) ? payload : Buffer.from(payload || '');
  const len = data.length;
  let header;
  if (len < 126) {
    header = Buffer.allocUnsafe(2);
    header[0] = 0x80 | (opcode & 0x0f);
    header[1] = len;
  } else if (len < 65536) {
    header = Buffer.allocUnsafe(4);
    header[0] = 0x80 | (opcode & 0x0f);
    header[1] = 126;
    header.writeUInt16BE(len, 2);
  } else {
    header = Buffer.allocUnsafe(10);
    header[0] = 0x80 | (opcode & 0x0f);
    header[1] = 127;
    header.writeBigUInt64BE(BigInt(len), 2);
  }
  return len === 0 ? header : Buffer.concat([header, data]);
}

function handleSSHUpgrade(req, socket, head) {
  if (req.method !== 'GET') {
    socket.write(
      'HTTP/1.1 405 Method Not Allowed\r\nContent-Type: text/plain\r\nConnection: close\r\n\r\nMethod Not Allowed\n'
    );
    socket.destroy();
    return;
  }

  const wsKey = req.headers['sec-websocket-key'];
  if (typeof wsKey !== 'string' || !wsKey.trim()) {
    socket.write(
      'HTTP/1.1 400 Bad Request\r\nContent-Type: text/plain\r\nConnection: close\r\n\r\nMissing Sec-WebSocket-Key\n'
    );
    socket.destroy();
    return;
  }

  const accept = crypto
    .createHash('sha1')
    .update(wsKey.trim() + WS_GUID)
    .digest('base64');

  socket.setNoDelay(true);
  socket.write(
    'HTTP/1.1 101 Switching Protocols\r\n' +
      'Upgrade: websocket\r\n' +
      'Connection: Upgrade\r\n' +
      `Sec-WebSocket-Accept: ${accept}\r\n\r\n`
  );

  const sshd = childProcess.spawn(sshdBin, sshdArgs, {
    stdio: ['pipe', 'pipe', 'ignore'],
  });

  let closed = false;
  let closeSent = false;
  let cleanedUp = false;
  let waitingForStdinDrain = false;
  let buf = Buffer.alloc(0);

  const cleanupSSH = () => {
    if (cleanedUp) return;
    cleanedUp = true;
    closed = true;
    buf = Buffer.alloc(0);
    if (sshd.stdin && !sshd.stdin.destroyed && !sshd.stdin.writableEnded) {
      try {
        sshd.stdin.end();
      } catch (_) {}
    }
    if (!sshd.killed && sshd.exitCode === null && sshd.signalCode === null) {
      try {
        sshd.kill('SIGTERM');
      } catch (_) {}
    }
  };

  const sendCloseFrame = (statusBytes) => {
    if (closeSent || !socket.writable || socket.destroyed) {
      return;
    }
    closeSent = true;
    if (statusBytes) {
      socket.end(encodeWSFrame(0x8, statusBytes));
    } else {
      socket.end(WS_CLOSE_NORMAL);
    }
  };

  sshd.stdin.on('error', () => {});
  sshd.stdout.on('error', () => {});

  sshd.stdout.on('data', (chunk) => {
    if (closed || !socket.writable || socket.destroyed) {
      return;
    }
    const frame = encodeWSFrame(0x2, chunk);
    if (!socket.write(frame)) {
      sshd.stdout.pause();
      socket.once('drain', () => {
        if (!closed && sshd.stdout && !sshd.stdout.destroyed) {
          sshd.stdout.resume();
        }
      });
    }
  });

  sshd.on('error', () => {
    sendCloseFrame(Buffer.from([0x03, 0xf3]));
    cleanupSSH();
  });

  sshd.on('close', () => {
    closed = true;
    sendCloseFrame(null);
  });

  const parseFrames = () => {
    if (closed || waitingForStdinDrain) {
      return;
    }

    let offset = 0;
    while (buf.length - offset >= 2) {
      const b0 = buf[offset];
      const b1 = buf[offset + 1];
      const opcode = b0 & 0x0f;
      const masked = (b1 & 0x80) !== 0;
      let payloadLen = b1 & 0x7f;
      let headerLen = 2;

      if (payloadLen === 126) {
        if (buf.length - offset < 4) break;
        payloadLen = buf.readUInt16BE(offset + 2);
        headerLen = 4;
      } else if (payloadLen === 127) {
        if (buf.length - offset < 10) break;
        const bigLen = buf.readBigUInt64BE(offset + 2);
        if (bigLen > BigInt(WS_MAX_FRAME_BYTES)) {
          sendCloseFrame(Buffer.from([0x03, 0xf1]));
          cleanupSSH();
          return;
        }
        payloadLen = Number(bigLen);
        headerLen = 10;
      }

      const maskLen = masked ? 4 : 0;
      const frameLen = headerLen + maskLen + payloadLen;
      if (buf.length - offset < frameLen) {
        break;
      }

      let payload;
      if (masked) {
        const maskOffset = offset + headerLen;
        const dataStart = maskOffset + 4;
        payload = Buffer.allocUnsafe(payloadLen);
        const m0 = buf[maskOffset];
        const m1 = buf[maskOffset + 1];
        const m2 = buf[maskOffset + 2];
        const m3 = buf[maskOffset + 3];
        let i = 0;
        for (; i + 3 < payloadLen; i += 4) {
          payload[i] = buf[dataStart + i] ^ m0;
          payload[i + 1] = buf[dataStart + i + 1] ^ m1;
          payload[i + 2] = buf[dataStart + i + 2] ^ m2;
          payload[i + 3] = buf[dataStart + i + 3] ^ m3;
        }
        for (; i < payloadLen; i++) {
          const m = (i & 3) === 0 ? m0 : (i & 3) === 1 ? m1 : (i & 3) === 2 ? m2 : m3;
          payload[i] = buf[dataStart + i] ^ m;
        }
      } else {
        payload = Buffer.from(buf.subarray(offset + headerLen, offset + frameLen));
      }

      offset += frameLen;

      if (opcode === 0x2 || opcode === 0x0) {
        if (payload.length > 0 && sshd.stdin && !sshd.stdin.destroyed && !sshd.stdin.writableEnded) {
          if (!sshd.stdin.write(payload)) {
            buf = offset < buf.length ? Buffer.from(buf.subarray(offset)) : Buffer.alloc(0);
            waitingForStdinDrain = true;
            socket.pause();
            sshd.stdin.once('drain', () => {
              waitingForStdinDrain = false;
              if (!closed) {
                parseFrames();
                if (!waitingForStdinDrain && !closed) {
                  socket.resume();
                }
              }
            });
            return;
          }
        }
      } else if (opcode === 0x9) {
        if (!closed && socket.writable && !socket.destroyed) {
          socket.write(encodeWSFrame(0xA, payload));
        }
      } else if (opcode === 0xA) {
        // Pong frame: ignore.
      } else if (opcode === 0x8) {
        const replyCode = payload.length >= 2 ? payload.subarray(0, 2) : Buffer.from([0x03, 0xe8]);
        sendCloseFrame(replyCode);
        if (sshd.stdin && !sshd.stdin.destroyed && !sshd.stdin.writableEnded) {
          try {
            sshd.stdin.end();
          } catch (_) {}
        }
        closed = true;
        buf = Buffer.alloc(0);
        return;
      } else {
        sendCloseFrame(Buffer.from([0x03, 0xeb]));
        cleanupSSH();
        return;
      }
    }

    if (offset > 0) {
      buf = offset < buf.length ? Buffer.from(buf.subarray(offset)) : Buffer.alloc(0);
    }
  };

  const onSocketData = (chunk) => {
    if (closed || !chunk || chunk.length === 0) {
      return;
    }
    buf = buf.length === 0 ? Buffer.from(chunk) : Buffer.concat([buf, chunk]);
    if (!waitingForStdinDrain) {
      parseFrames();
    }
  };

  socket.on('data', onSocketData);
  socket.on('close', cleanupSSH);
  socket.on('error', cleanupSSH);

  if (head && head.length > 0) {
    onSocketData(head);
  }
}

const server = http.createServer((req, res) => {
  if (!isAuthorized(req)) {
    return sendJSON(res, 401, { error: 'unauthorized' });
  }

  if (req.url === '/_modalbox/health') {
    return sendJSON(res, 200, { status: 'ok', service: 't3', mode });
  }

  if (mode !== 'proxy') {
    return sendJSON(res, 200, {
      status: 'ok',
      service: 't3',
      ready: false,
      message: 't3 binary is not installed in this image',
    });
  }

  const headers = Object.assign({}, req.headers);
  delete headers['authorization'];
  headers['host'] = `${upstreamHost}:${upstreamPort}`;

  const proxyReq = http.request(
    {
      hostname: upstreamHost,
      port: upstreamPort,
      path: req.url,
      method: req.method,
      headers,
    },
    (proxyRes) => {
      res.writeHead(proxyRes.statusCode || 502, proxyRes.headers);
      proxyRes.pipe(res);
    }
  );

  proxyReq.on('error', (err) => {
    if (!res.headersSent) {
      sendJSON(res, 502, { error: 'upstream_unavailable', detail: err.message });
    } else {
      res.end();
    }
  });

  req.pipe(proxyReq);
});

server.on('upgrade', (req, socket, head) => {
  if (!isAuthorized(req)) {
    socket.write(
      'HTTP/1.1 401 Unauthorized\r\nContent-Type: text/plain\r\nConnection: close\r\n\r\nUnauthorized\n'
    );
    socket.destroy();
    return;
  }

  const pathname = (req.url || '').split('?')[0];
  if (pathname === '/__modalbox/ssh') {
    handleSSHUpgrade(req, socket, head);
    return;
  }

  if (mode !== 'proxy') {
    socket.write(
      'HTTP/1.1 503 Service Unavailable\r\nContent-Type: text/plain\r\nConnection: close\r\n\r\nt3 not installed\n'
    );
    socket.destroy();
    return;
  }

  let upstreamConnected = false;
  const upstream = net.connect(upstreamPort, upstreamHost, () => {
    upstreamConnected = true;
    let raw = `${req.method} ${req.url} HTTP/${req.httpVersion}\r\n`;
    for (let i = 0; i < req.rawHeaders.length; i += 2) {
      const k = req.rawHeaders[i];
      const v = req.rawHeaders[i + 1];
      if (k.toLowerCase() === 'authorization') continue;
      if (k.toLowerCase() === 'host') {
        raw += `Host: ${upstreamHost}:${upstreamPort}\r\n`;
      } else {
        raw += `${k}: ${v}\r\n`;
      }
    }
    raw += '\r\n';
    upstream.write(raw);
    if (head && head.length > 0) {
      upstream.write(head);
    }
    upstream.pipe(socket);
    socket.pipe(upstream);
  });

  const cleanup = () => {
    if (!upstream.destroyed) upstream.destroy();
    if (!socket.destroyed) socket.destroy();
  };
  upstream.on('error', () => {
    if (!upstreamConnected && socket.writable && !socket.destroyed) {
      if (!upstream.destroyed) upstream.destroy();
      socket.write(
        'HTTP/1.1 502 Bad Gateway\r\nContent-Type: text/plain\r\nConnection: close\r\n\r\nBad Gateway\n',
        () => {
          if (!socket.destroyed) socket.destroy();
        }
      );
      return;
    }
    cleanup();
  });
  socket.on('error', cleanup);
});

const shutdown = () => {
  server.close(() => process.exit(0));
  setTimeout(() => process.exit(0), 2000).unref();
};
process.on('SIGTERM', shutdown);
process.on('SIGINT', shutdown);

// Nothing starts this proxy again if it exits, so a port that is still taken, for
// example by the proxy it replaces, is tried for a while.
const listenDeadline = Date.now() + 30000;
server.on('error', (err) => {
  if (err.code !== 'EADDRINUSE' || Date.now() > listenDeadline) {
    console.error(`auth proxy: ${err.message}`);
    process.exit(1);
  }
  setTimeout(() => server.listen(listenPort, '0.0.0.0'), 200);
});
server.listen(listenPort, '0.0.0.0');
EOF
}

write_python_fallback_script() {
    local script_path="$1"
    cat >"$script_path" <<'EOF'
import hmac
import json
import os
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PORT = int(os.environ.get("MODALBOX_PORT", "3773"))
AUTH_TOKEN = os.environ.get("MODALBOX_AUTH_TOKEN", "")


class Handler(BaseHTTPRequestHandler):
    def _authorized(self):
        if not AUTH_TOKEN:
            return False
        hdr = self.headers.get("Authorization", "")
        if not hdr.startswith("Bearer "):
            return False
        return hmac.compare_digest(hdr[len("Bearer "):], AUTH_TOKEN)

    def _send_json(self, code, payload):
        body = json.dumps(payload).encode("utf-8")
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if not self._authorized():
            return self._send_json(401, {"error": "unauthorized"})
        return self._send_json(200, {
            "status": "ok",
            "service": "t3",
            "ready": False,
            "message": "t3 binary is not installed in this image",
        })

    def log_message(self, format, *args):
        return


ThreadingHTTPServer(("0.0.0.0", PORT), Handler).serve_forever()
EOF
}

# Reports whether service $1 runs and was started with configuration $2.
runs_with() {
    pid_alive "${RUN_DIR}/$1.pid" && [ "$(cat "${RUN_DIR}/$1.conf" 2>/dev/null || true)" = "$2" ]
}

# Records configuration $2 for service $1. It can hold the auth token.
save_conf() {
    rm -f "${RUN_DIR}/$1.conf"
    ( umask 077 && printf '%s\n' "$2" >"${RUN_DIR}/$1.conf" )
}

start_t3_service() {
    mkdir -p "$RUN_DIR"
    local proxy_pid_file="${RUN_DIR}/service-proxy.pid"
    local t3_pid_file="${RUN_DIR}/t3.pid"
    local internal_port=$((MODALBOX_PORT + 1))
    local proxy_mode="fallback"
    local proxy_conf="${MODALBOX_PORT} ${MODALBOX_AUTH_TOKEN}"

    # Restarting the proxy ends the sessions that go through it, so it is only
    # done if its token or port has changed. In a clone that has no --box-id, PID 1
    # starts it with the token of the source box, which must not open the clone.
    if runs_with service-proxy "$proxy_conf"; then
        return 0
    fi
    stop_services "$proxy_pid_file"
    if ! runs_with t3 "$internal_port"; then
        stop_services "$t3_pid_file"
    fi

    if command -v t3 >/dev/null 2>&1; then
        proxy_mode="proxy"
        if ! pid_alive "$t3_pid_file"; then
            if id -u "$DEV_USER" >/dev/null 2>&1 && command -v su >/dev/null 2>&1; then
                nohup su -s /bin/bash "$DEV_USER" -c \
                    "if [ -f '${DEV_HOME}/.modalbox_env' ]; then . '${DEV_HOME}/.modalbox_env'; fi; cd '${DEV_HOME}/workspace' && HOST=127.0.0.1 PORT='${internal_port}' exec t3 serve --host 127.0.0.1 --port '${internal_port}'" \
                    </dev/null >>/var/log/modalbox-t3.log 2>&1 &
            else
                HOST=127.0.0.1 PORT="${internal_port}" \
                    nohup t3 serve --host 127.0.0.1 --port "${internal_port}" \
                    </dev/null >>/var/log/modalbox-t3.log 2>&1 &
            fi
            echo $! >"$t3_pid_file"
            save_conf t3 "$internal_port"
        fi
    fi

    save_conf service-proxy "$proxy_conf"
    if command -v node >/dev/null 2>&1; then
        local script_path="${RUN_DIR}/auth-proxy.js"
        write_node_proxy_script "$script_path"
        chmod 0600 "$script_path"
        MODALBOX_PORT="${MODALBOX_PORT}" \
        MODALBOX_UPSTREAM_HOST="127.0.0.1" \
        MODALBOX_UPSTREAM_PORT="${internal_port}" \
        MODALBOX_AUTH_TOKEN="${MODALBOX_AUTH_TOKEN}" \
        MODALBOX_PROXY_MODE="${proxy_mode}" \
            nohup node "$script_path" </dev/null >>/var/log/modalbox-service-proxy.log 2>&1 &
        echo $! >"$proxy_pid_file"
    elif command -v python3 >/dev/null 2>&1; then
        local script_path="${RUN_DIR}/auth-fallback.py"
        write_python_fallback_script "$script_path"
        chmod 0600 "$script_path"
        MODALBOX_PORT="${MODALBOX_PORT}" \
        MODALBOX_AUTH_TOKEN="${MODALBOX_AUTH_TOKEN}" \
            nohup python3 "$script_path" </dev/null >>/var/log/modalbox-service-proxy.log 2>&1 &
        echo $! >"$proxy_pid_file"
    fi
}

start_recipe_service() {
    local name="$1"
    case "$name" in
        "" | *[!a-z0-9-]*) return 0 ;;
    esac
    local script="${SERVICE_DIR}/${name}.sh"
    [ -f "$script" ] || return 0
    mkdir -p "$RUN_DIR"
    local pid_file="${RUN_DIR}/svc-${name}.pid"
    if pid_alive "$pid_file"; then
        return 0
    fi
    if ! id -u "$DEV_USER" >/dev/null 2>&1 || ! command -v su >/dev/null 2>&1; then
        echo "modalbox-init: cannot start service ${name}: no ${DEV_USER} user or su" >&2
        return 0
    fi
    # A login shell, so the service sees the same environment as an SSH login
    # (/etc/profile.d, including the image ENV and ~/.modalbox_env).
    nohup su -l -s /bin/bash -c "exec /bin/bash $(shell_quote "$script")" "$DEV_USER" \
        </dev/null >>"${SERVICE_LOG_DIR}/modalbox-svc-${name}.log" 2>&1 &
    echo $! >"$pid_file"
}

start_enabled_services() {
    if [ -n "${BOX_ID:-}" ] && [ "$BOX_ID" != "$MODALBOX_BOX_ID" ]; then
        return 0
    fi
    if service_enabled "t3"; then
        start_t3_service
    fi
    local raw="${MODALBOX_SERVICES}" item
    [ -z "$raw" ] && return 0
    local -a names
    IFS=',' read -ra names <<<"$raw"
    for item in "${names[@]}"; do
        item="${item#"${item%%[![:space:]]*}"}"
        item="${item%"${item##*[![:space:]]}"}"
        item="$(printf '%s' "$item" | tr '[:upper:]' '[:lower:]')"
        [ "$item" = "t3" ] && continue
        start_recipe_service "$item"
    done
}

# Prints pid $1 and the pids of everything it started, directly or not.
process_tree() {
    local child
    echo "$1"
    for child in $(pgrep -P "$1" 2>/dev/null || true); do
        process_tree "$child"
    done
}

# Stops the services with the given pid files and everything they have started,
# and waits until that is gone, so that a new one can take over their port.
stop_services() {
    local pid_file pid _i
    local pids=()
    for pid_file in "$@"; do
        pid_alive "$pid_file" || continue
        for pid in $(process_tree "$(cat "$pid_file")"); do
            pids+=("$pid")
        done
        rm -f "$pid_file"
    done
    [ "${#pids[@]}" -eq 0 ] && return 0

    kill -TERM "${pids[@]}" 2>/dev/null || true
    for _i in 1 2 3 4 5 6 7 8 9 10; do
        kill -0 "${pids[@]}" 2>/dev/null || break
        sleep 0.2
    done
    for pid in "${pids[@]}"; do
        kill -KILL "$pid" 2>/dev/null || true
    done
    for _i in 1 2 3 4 5; do
        kill -0 "${pids[@]}" 2>/dev/null || break
        sleep 0.1
    done
}

# Stops services that run but are not enabled any more. A persistent sandbox gets
# its configuration only after PID 1 has started. Without a --box-id, PID 1 has by
# then started the services on record in the snapshot it was created from.
stop_disabled_services() {
    local pid_file name
    local unwanted=()
    for pid_file in "${RUN_DIR}"/svc-*.pid "${RUN_DIR}/t3.pid" "${RUN_DIR}/service-proxy.pid"; do
        case "$pid_file" in
            */svc-*) name="${pid_file##*/svc-}"; name="${name%.pid}" ;;
            *) name="t3" ;;
        esac
        service_enabled "$name" || unwanted+=("$pid_file")
    done
    [ "${#unwanted[@]}" -eq 0 ] || stop_services "${unwanted[@]}"
}

setup_ssh
ensure_workspace_dirs
setup_user_env

if [ "$BOOTSTRAP_MODE" -eq 1 ]; then
    init_pid=""
    if [ -f "${RUN_DIR}/init.pid" ]; then
        init_pid="$(cat "${RUN_DIR}/init.pid" 2>/dev/null || true)"
    fi
    if [ -n "$init_pid" ] && [ "$init_pid" != "$$" ] && kill -0 "$init_pid" 2>/dev/null; then
        kill -USR1 "$init_pid" 2>/dev/null || true
    else
        start_enabled_services
    fi
    exit 0
fi

mkdir -p "$RUN_DIR"
# PID 1 has just started, so no service from this boot is running yet. Pid
# files here are left over from the filesystem this sandbox was created from
# (a GPU wake recreates the box from a snapshot); their pids could now belong
# to unrelated processes and make pid_alive skip a service.
rm -f "${RUN_DIR}"/*.pid "${RUN_DIR}"/*.conf

SLEEP_PID=""
SHOULD_EXIT=0

# A SIGUSR1 can arrive while services are being started or stopped. Handling it
# there and then could leave a process that no pid file knows, such as a proxy
# with an old token, so it is handled right after.
BUSY=1
RELOAD_PENDING=0

handle_reload() {
    RELOAD_PENDING=1
    [ "$BUSY" -eq 0 ] || return 0
    while [ "$RELOAD_PENDING" -eq 1 ]; do
        BUSY=1
        RELOAD_PENDING=0
        MODALBOX_AUTH_TOKEN=""
        MODALBOX_SERVICES=""
        MODALBOX_PORT=""
        MODALBOX_RUNTIME=""
        MODALBOX_BOX_ID=""
        load_config
        stop_disabled_services || true
        start_enabled_services || true
        BUSY=0
    done
}

handle_term() {
    SHOULD_EXIT=1
    local pid_file pid
    local pids=()
    if [ -d "$RUN_DIR" ]; then
        for pid_file in "${RUN_DIR}"/*.pid; do
            [ -f "$pid_file" ] || continue
            [ "$pid_file" = "${RUN_DIR}/init.pid" ] && continue
            pid="$(cat "$pid_file" 2>/dev/null || true)"
            if [ -n "$pid" ] && [ "$pid" != "$$" ] && kill -0 "$pid" 2>/dev/null; then
                kill -TERM "$pid" 2>/dev/null || true
                pids+=("$pid")
            fi
        done
    fi
    if [ "${#pids[@]}" -gt 0 ]; then
        local _i still_alive
        for _i in 1 2 3 4 5; do
            still_alive=0
            for pid in "${pids[@]}"; do
                if kill -0 "$pid" 2>/dev/null; then
                    still_alive=1
                    break
                fi
            done
            [ "$still_alive" -eq 0 ] && break
            sleep 0.2
        done
    fi
    if [ -n "$SLEEP_PID" ] && kill -0 "$SLEEP_PID" 2>/dev/null; then
        kill -TERM "$SLEEP_PID" 2>/dev/null || true
    fi
    rm -f "${RUN_DIR}/init.pid" 2>/dev/null || true
    sync || true
    exit 0
}

trap 'handle_reload' SIGUSR1
trap 'handle_term' SIGTERM SIGINT

echo $$ >"${RUN_DIR}/init.pid"

load_config
start_enabled_services
BUSY=0
if [ "$RELOAD_PENDING" -eq 1 ]; then
    handle_reload
fi

while [ "$SHOULD_EXIT" -eq 0 ]; do
    if [ -z "$SLEEP_PID" ] || ! kill -0 "$SLEEP_PID" 2>/dev/null; then
        sleep infinity &
        SLEEP_PID=$!
    fi
    wait "$SLEEP_PID" || true
done
