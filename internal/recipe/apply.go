package recipe

import (
	"strings"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// PrecedenceHelp says how command-line flags combine with a recipe. Apply
// implements it for both `up --recipe` and `run --recipe`.
const PrecedenceHelp = `With --recipe, the recipe supplies the defaults and flags given on the command
line win:
  --profile, --idle, --gpu              replace the recipe's value (--gpu replaces
                                        the whole GPU preference list; a --profile
                                        other than gpu drops the recipe's GPUs);
                                        so does --runtime, which only up has
  --port, --secret                      are added to the recipe's lists (run opens
                                        only the ports given with --port)
  --volume                              is added; a --volume at the same mount
                                        path replaces the recipe's volume there
  --env-file                            keys override the recipe's [env] keys
  --image, --from                       replace the recipe's image build
                                        (setup still runs; add --skip-setup to
                                        skip it, e.g. for a snapshot of a box
                                        that was already set up)`

// GPUSpec returns the recipe's GPU preference list as one comma-separated
// spec, the form types.CreateOpts.GPU passes to Modal as a ranked list.
func (r *Recipe) GPUSpec() string { return strings.Join(r.Box.GPU, ",") }

// Apply fills opts from r wherever the corresponding option was not given
// (changed reports, by flag name, whether it was), following PrecedenceHelp.
func (r *Recipe) Apply(opts *types.CreateOpts, changed func(flag string) bool) {
	switch {
	case changed("profile"):
	case changed("gpu"): // --gpu implies the gpu profile, as it does without a recipe
		opts.Profile = types.ProfileGPU
	default:
		opts.Profile = types.ProfileName(r.Box.Profile)
	}
	if !changed("runtime") && r.Box.Runtime != "" {
		opts.Runtime = types.Runtime(r.Box.Runtime)
	}
	if !changed("idle") && r.IdleSecs > 0 {
		opts.IdleSecs = r.IdleSecs
	}

	otherProfile := changed("profile") && !strings.EqualFold(strings.TrimSpace(string(opts.Profile)), string(types.ProfileGPU))
	if !changed("gpu") && !otherProfile && len(r.Box.GPU) > 0 {
		opts.GPU = r.GPUSpec()
	}

	opts.ExtraPorts = unionInts(r.Box.Ports, opts.ExtraPorts)
	opts.Secrets = unionStrings(r.Box.Secrets, opts.Secrets)
	opts.Volumes = mergeVolumes(r.VolumeMounts, opts.Volumes)

	if len(r.Env) > 0 {
		env := make(map[string]string, len(r.Env)+len(opts.EnvVars))
		for k, v := range r.Env {
			env[k] = v
		}
		for k, v := range opts.EnvVars {
			env[k] = v
		}
		opts.EnvVars = env
	}

	if r.Service != nil {
		opts.Services = unionStrings(opts.Services, []string{r.Name})
	}

	if !changed("image") && !changed("from") && (r.Image.Base != "" || len(r.Image.Commands) > 0) {
		opts.ImageBuild = types.ImageBuild{Base: r.Image.Base, Commands: append([]string(nil), r.Image.Commands...)}
	}
}

func unionInts(a, b []int) []int {
	seen := map[int]bool{}
	var out []int
	for _, v := range append(append([]int(nil), a...), b...) {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func unionStrings(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range append(append([]string(nil), a...), b...) {
		if v = strings.TrimSpace(v); v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// mergeVolumes returns base with overrides applied: an override at a mount
// path base already uses replaces that entry; others are appended.
func mergeVolumes(base, overrides []types.VolumeMount) []types.VolumeMount {
	out := append([]types.VolumeMount(nil), base...)
	for _, o := range overrides {
		replaced := false
		for i := range out {
			if out[i].MountPath == o.MountPath {
				out[i] = o
				replaced = true
			}
		}
		if !replaced {
			out = append(out, o)
		}
	}
	return out
}
