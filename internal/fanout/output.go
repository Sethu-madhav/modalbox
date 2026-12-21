package fanout

import (
	"fmt"
	"path"
	"strings"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// DefaultOutputDir is where a run's commands leave their results unless told
// otherwise.
const DefaultOutputDir = "/home/dev/outputs"

// protectedOutputPaths may never be an output directory, which is emptied.
var protectedOutputPaths = map[string]bool{
	"/": true, "/home": true, "/home/dev": true, "/root": true, "/tmp": true, "/etc": true, "/usr": true,
	"/var": true, "/opt": true, "/bin": true, "/sbin": true, "/lib": true, "/lib64": true, "/srv": true,
	"/mnt": true, "/media": true, "/proc": true, "/sys": true, "/dev": true, "/run": true, "/boot": true,
	"/home/dev/.ssh": true, "/home/dev/.local": true, "/home/dev/.cache": true, "/home/dev/.config": true,
}

// ValidateOutputDir is the one rule for output directories, applied to
// `run --output` and to a recipe's batch.output_dir (field names which): the
// directory belongs to modalbox, which empties it before work starts and
// before each item. It must therefore be a directory of its own on the
// sandbox's disk: not a system or home directory, not one containing the work
// directory, and not on or above a Modal Volume, which every sandbox shares,
// so one sandbox emptying it would delete the others' results.
func ValidateOutputDir(field, out, workdir string, volumes []types.VolumeMount) error {
	if !path.IsAbs(out) {
		return fmt.Errorf("%w: %s must be an absolute path inside the sandbox (got %q)", types.ErrInvalidConfig, field, out)
	}
	clean := path.Clean(out)
	within := func(p, dir string) bool { return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/") }
	if protectedOutputPaths[clean] {
		return fmt.Errorf("%w: %s %s cannot be used: modalbox empties the output directory, so it must be a directory of its own (e.g. %s)", types.ErrInvalidConfig, field, clean, DefaultOutputDir)
	}
	if within(workdir, clean) {
		return fmt.Errorf("%w: %s %s contains the work directory %s, and modalbox empties the output directory", types.ErrInvalidConfig, field, clean, workdir)
	}
	for _, v := range volumes {
		mount := path.Clean(v.MountPath)
		if within(clean, mount) || within(mount, clean) {
			return fmt.Errorf("%w: %s %s is on Modal Volume %s (%s); a volume is shared by every sandbox, so emptying it per sandbox would delete other sandboxes' results. Use a local directory such as %s", types.ErrInvalidConfig, field, clean, v.Name, mount, DefaultOutputDir)
		}
	}
	return nil
}
