package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	modal "github.com/modal-labs/modal-client/go"

	"github.com/Sethu-madhav/modalbox/internal/timing"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

// gpuProbeTimeout bounds the nvidia-smi exec that discovers which GPU type a
// sandbox created from a preference list was granted.
const gpuProbeTimeout = 20 * time.Second

// gpuParams maps a normalized GPU spec onto SandboxCreateParams.GPU / GPUs.
// A single type is sent as GPU exactly as before preference lists existed; a
// list of two or more is sent as GPUs ("in order of preference. Cannot be used
// with GPU" in Modal Go SDK v0.12.1).
func gpuParams(spec string) (gpu string, gpus []string) {
	prefs := types.SplitGPUList(spec)
	switch len(prefs) {
	case 0:
		return "", nil
	case 1:
		return prefs[0], nil
	default:
		return "", prefs
	}
}

func isGPUPreferenceList(spec string) bool {
	return len(types.SplitGPUList(spec)) > 1
}

// capacityHint is what to add to the error of a wake that failed because Modal
// has no GPU of the types in spec free. It is empty for other errors.
func capacityHint(err error, boxName, spec string) string {
	var full modal.ResourceExhaustedError
	if spec == "" || !errors.As(err, &full) {
		return ""
	}
	return fmt.Sprintf(" Modal has no %s free right now. The files of the box are safe in its snapshot; `modalbox wake %s --gpu %s,<other types>` also accepts other GPUs, and `modalbox run --help` lists them",
		strings.Join(types.SplitGPUList(spec), " or "), boxName, spec)
}

// probeGrantedGPU asks nvidia-smi inside the sandbox which GPU it has. Modal
// Go SDK v0.12.1 does not expose the granted type: the control plane's
// TaskInfo.gpu_type is dropped by the SDK, so reading it from inside the
// container is the only way. Returns "" with an error when the type cannot be
// determined; callers treat that as "unknown", never as fatal.
func probeGrantedGPU(ctx context.Context, sb sandboxHandle, phase string) (string, error) {
	probeCtx, cancel := context.WithTimeout(ctx, gpuProbeTimeout)
	defer cancel()
	defer timing.Start(ctx, phase)()

	pipes, err := sb.Exec(probeCtx, []string{"nvidia-smi", "--query-gpu=name", "--format=csv,noheader"}, &modal.SandboxExecParams{
		Stdout:  modal.Pipe,
		Stderr:  modal.Pipe,
		Timeout: gpuProbeTimeout,
	})
	if err != nil {
		return "", fmt.Errorf("run nvidia-smi: %w", err)
	}
	var out []byte
	var readErr error
	if pipes.Stdout != nil {
		out, readErr = io.ReadAll(io.LimitReader(pipes.Stdout, 8192))
		_ = pipes.Stdout.Close()
	}
	if pipes.Stderr != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(pipes.Stderr, 8192))
		_ = pipes.Stderr.Close()
	}
	code, err := pipes.WaitContext(probeCtx)
	if err != nil {
		return "", fmt.Errorf("wait for nvidia-smi: %w", err)
	}
	if code != 0 {
		return "", fmt.Errorf("nvidia-smi exited with code %d", code)
	}
	if readErr != nil {
		// There is one line per GPU, so a part of them would pass for fewer GPUs.
		return "", fmt.Errorf("read the output of nvidia-smi: %w", readErr)
	}
	granted := grantedGPUFromNvidiaSMI(string(out))
	if granted == "" {
		return "", fmt.Errorf("unrecognized nvidia-smi output %q", strings.TrimSpace(string(out)))
	}
	return granted, nil
}

// grantedGPUFromNvidiaSMI turns `nvidia-smi --query-gpu=name
// --format=csv,noheader` output (one line per GPU) into a Modal GPU spec such
// as "L4", "A100-80GB", or "H100:2". Returns "" when any line is not a
// recognized Modal GPU or the lines disagree.
func grantedGPUFromNvidiaSMI(output string) string {
	var family string
	count := 0
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		f := modalGPUFamilyFromName(line)
		if f == "" {
			return ""
		}
		if family != "" && f != family {
			return ""
		}
		family = f
		count++
	}
	if family == "" {
		return ""
	}
	if count > 1 {
		return fmt.Sprintf("%s:%d", family, count)
	}
	return family
}

// modalGPUFamilyFromName maps an NVIDIA product name ("NVIDIA A100-SXM4-80GB",
// "Tesla T4", "NVIDIA H100 80GB HBM3") to the Modal GPU type string.
func modalGPUFamilyFromName(name string) string {
	n := strings.ToUpper(strings.TrimSpace(name))
	n = strings.TrimPrefix(n, "NVIDIA ")
	n = strings.TrimPrefix(n, "TESLA ")
	fields := strings.FieldsFunc(n, func(r rune) bool { return r == ' ' || r == '-' })
	if len(fields) == 0 {
		return ""
	}
	has := func(s string) bool {
		for _, f := range fields {
			if f == s {
				return true
			}
		}
		return false
	}
	switch fields[0] {
	case "T4":
		return "T4"
	case "L4":
		return "L4"
	case "A10", "A10G":
		return fields[0]
	case "L40S":
		return "L40S"
	case "A100":
		switch {
		case has("80GB"):
			return "A100-80GB"
		case has("40GB"):
			return "A100-40GB"
		default:
			return "A100"
		}
	case "H100":
		return "H100"
	case "H200":
		return "H200"
	case "B200", "B300":
		return fields[0]
	case "RTX":
		// "NVIDIA RTX PRO 6000 Blackwell Server Edition"
		if len(fields) >= 3 && fields[1] == "PRO" && fields[2] == "6000" {
			return "RTX-PRO-6000"
		}
	}
	return ""
}
