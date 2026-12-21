package core

// devExecLabel is $0 for the wrapper scripts (shows up in ps and in bash's own
// error messages).
const devExecLabel = "modalbox-exec"

// devExecOuterScript runs as whatever user Modal execs as (root in the
// modalbox image) and re-execs the inner script as the dev user, the same way
// cloneRepoExec does: sudo when available, else su; as the current user when
// it is not root or there is no dev user. Positional args: $1 inner script,
// $2 workdir, $3... argv. argv is passed through "$@" untouched: never joined
// or re-split.
const devExecOuterScript = `set -eu
inner="$1"
shift
if [ "$(id -u)" = "0" ] && id -u dev >/dev/null 2>&1; then
  if command -v sudo >/dev/null 2>&1; then
    exec sudo -E -u dev -H -- /bin/bash -c "$inner" ` + devExecLabel + ` "$@"
  fi
  exec su -s /bin/bash -c "$inner" -- dev ` + devExecLabel + ` "$@"
fi
exec /bin/bash -c "$inner" ` + devExecLabel + ` "$@"`

// devExecInnerScript runs as dev: the environment sshd's non-interactive
// shells get from ~/.bashrc, in the same order, then cd to $1 and exec $2....
//
//   - The image ENV a recipe image recorded (ImageEnvProfilePath: CUDA's PATH
//     and LD_LIBRARY_PATH, for example). It has to be sourced here because
//     sudo resets PATH to its secure_path and drops LD_* even with -E. Other
//     images do not have the file.
//   - modalbox's PATH prefix and ~/.modalbox_env, as /etc/profile.d/modalbox.sh
//     does. They come second so a box's own variables win over the image's.
//
// Only these files are sourced, not all of /etc/profile: callers stream tar
// archives and patches over stdout, and a base image's profile scripts could
// print into them.
const devExecInnerScript = `if [ -f ` + ImageEnvProfilePath + ` ]; then . ` + ImageEnvProfilePath + `; fi
export PATH="/usr/local/bin:/usr/local/go/bin:/home/dev/.local/bin:${PATH:-/usr/bin:/bin}"
if [ -f /home/dev/.modalbox_env ]; then . /home/dev/.modalbox_env; fi
cd -- "$1" || { echo "modalbox: cannot change directory to $1" >&2; exit 127; }
shift
exec "$@"`

// DevArgv wraps argv so that, when exec'd in a box, it runs the way an SSH
// login would: as user dev (re-exec'd with sudo, else su, when Modal execs as
// root; as the current user when not root or when there is no dev user), with
// the ENV of a recipe image, the login PATH, /home/dev/.modalbox_env sourced,
// and in workdir. If
// workdir cannot be entered the command is not run and the wrapper exits 127
// with "modalbox: cannot change directory to <workdir>" on stderr. Otherwise
// argv[0] is exec'd, so its exit status is the wrapper's.
//
// The result is /bin/bash -c <outer script> modalbox-exec <inner script>
// <workdir> argv.... argv is appended verbatim and reaches the command through
// "$@": it is never joined into a string or re-split, so elements with spaces,
// quotes, $, newlines or a leading - arrive unchanged. To run a shell command
// string, pass argv such as {"sh", "-c", script}.
func DevArgv(workdir string, argv []string) []string {
	out := make([]string, 0, 6+len(argv))
	out = append(out, "/bin/bash", "-c", devExecOuterScript, devExecLabel, devExecInnerScript, workdir)
	return append(out, argv...)
}
