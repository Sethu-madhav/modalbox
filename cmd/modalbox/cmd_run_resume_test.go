package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/batch"
	"github.com/Sethu-madhav/modalbox/internal/core"
	"github.com/Sethu-madhav/modalbox/internal/fanout"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestResumeFlags(t *testing.T) {
	isolateState(t)
	for flags, want := range map[string]string{
		"--recipe blender": "--recipe", "--rebuild": "--rebuild", "--skip-setup": "--skip-setup", "--from box": "--from", "--image ubuntu": "--image",
		"--profile gpu": "--profile", "-p dev": "--profile", "--items f": "--items", "--item x": "--item", "--input f": "--input", "--collect d": "--collect",
		"--output /o": "--output", "--workdir /w": "--workdir", "--secret s": "--secret", "--volume v:/v": "--volume", "--env-file .env": "--env-file",
		"--port 80": "--port", "--tag a=b": "--tag", "-n 2 --item x --from b": "--from, --item",
	} {
		_, err := runCLI(append([]string{"run", "--resume", "abc123"}, strings.Fields(flags)...)...)
		if err == nil || !strings.Contains(err.Error(), "cannot combine --resume with "+want+":") {
			t.Errorf("%s: %v", flags, err)
		}
	}
	for args, want := range map[string]string{
		"--resume abc123 -- echo hi": "cannot combine --resume with a command",
		"--resume abc123 --":         "cannot combine --resume with a command",
		"--resume abc123 extra":      "cannot combine --resume with a command",
		"--resume=":                  "--resume needs a run id",
	} {
		if _, err := runCLI(append([]string{"run"}, strings.Fields(args)...)...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", args, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("MODALBOX_DIR"), "state.db")); !os.IsNotExist(err) {
		t.Errorf("a refused command opened the local state (%v)", err)
	}
}

func TestResumeFromTheCommandLine(t *testing.T) {
	_, deps := historyHarness(t)
	id := ""
	var stdout, stderr *bytes.Buffer
	open := openRunDeps
	t.Cleanup(func() { openRunDeps = open })
	openRunDeps = func(cmd *cobra.Command, _ string) (batch.Deps, func(), error) {
		d := deps(id)
		var err error
		d.LockDir, err = core.LockDir()
		d.Out, d.ErrOut = cmd.OutOrStdout(), cmd.ErrOrStderr()
		return d, func() {}, err
	}
	run := func(newID string, args ...string) error {
		id, stdout, stderr = newID, &bytes.Buffer{}, &bytes.Buffer{}
		c := newRootCmd()
		stopOwnersOnHangup(c)
		c.SetOut(stdout)
		c.SetErr(stderr)
		c.SetArgs(append([]string{"run"}, args...))
		return c.Execute()
	}

	collect, gate := t.TempDir(), filepath.Join(t.TempDir(), "open")
	script := `echo "$MODALBOX_ITEM_INDEX $MODALBOX_RUN_ID" > "$MODALBOX_OUTPUT/x"; test {} != bad || test -e ` + gate
	if err := run("aaa111", "-n", "1", "--parallel", "2", "--max-runtime", "2h", "--retries", "1", "--timeout", "1m", "--after", "pause", "--name", "job",
		"--item", "good", "--item", "bad", "--collect", collect, "--", "sh", "-c", script); err == nil {
		t.Fatal("the bad item did not fail")
	}

	lockDir, err := core.LockDir()
	if err != nil {
		t.Fatal(err)
	}
	release, err := core.LockRun(lockDir, "aaa111")
	if err != nil {
		t.Fatal(err)
	}
	if err := run("bbb222", "--resume", "aaa111"); err == nil || !strings.Contains(err.Error(), "run aaa111 is still running (or already being resumed) in another process") {
		t.Errorf("err = %v", err)
	}
	release()

	// The defaults of the flags must not hide the settings of the first run, and a
	// zero that was given must.
	if err := run("bbb222", "--resume", "aaa111", "--retries", "0", "--json"); err == nil {
		t.Fatal("the bad item did not fail")
	}
	var res map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("stdout is not only JSON: %v\n%s", err, stdout)
	}
	if res["run_id"] != "bbb222" || res["parent_run_id"] != "aaa111" || res["skipped"] != 1.0 || res["after"] != "pause" || res["max_runtime_secs"] != 7200.0 || res["timeout_secs"] != 60.0 || res["retries"] != nil {
		t.Errorf("result = %v", res)
	}
	if !strings.Contains(stderr.String(), "job-bbb222-0") || !strings.Contains(stderr.String(), "parallel=2") {
		t.Errorf("progress:\n%s", stderr)
	}

	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run("ccc333", "--resume", "bbb222", "--after", "rm"); err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	requireOutput(t, stdout.String(), `Run ccc333: 1 sandbox from .*\(after=rm\)\nContinues run bbb222: 1 item already complete and not run again\n`, `0 +good +done +0 +1 +job-aaa111-0`, `1 +bad +done +0 +1 +job-ccc333-0`)
	if got := readFile(t, filepath.Join(collect, "aaa111", "item-0-good", "x")) + readFile(t, filepath.Join(collect, "aaa111", "item-1-bad", "x")); got != "0 aaa111\n1 ccc333\n" {
		t.Errorf("outputs = %q", got)
	}

	out, err := runCLI("run", "ls")
	if err != nil {
		t.Fatal(err)
	}
	requireOutput(t, out, `ccc333 +ok +items +2/2 done `, `bbb222 +failed +items +1/2 done \(1 failed\)`)
	if out, err = runCLI("run", "show", "ccc333"); err != nil {
		t.Fatal(err)
	}
	requireOutput(t, out, `Status: +ok`, `Items: +2/2 done`, `Continues run: +bbb222`, `0 +good +done`, `Collected in: +\S+aaa111`)
	if out, err = runCLI("run", "show", "ccc333", "--item", "0"); err != nil || !strings.Contains(out, "attempt 1 on job-aaa111-0") {
		t.Errorf("log of an item from the first run: %q, %v", out, err)
	}

	if err := run("ddd444", "--resume", "ccc333"); err != nil {
		t.Fatal(err)
	}
	requireOutput(t, stdout.String(), `^Nothing was run: run ccc333 is already complete \(2 items\).\nIts outputs are under \S+aaa111\n$`)
	if err := run("ddd444", "--resume", "ccc333", "--json"); err != nil {
		t.Fatal(err)
	}
	res = nil
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil || res["ok"] != true || res["run_id"] != "" || res["count"] != 0.0 || res["skipped"] != 2.0 {
		t.Errorf("result = %v, %v", res, err)
	}
	if err := run("ddd444", "--resume", "aaa111"); err == nil || !strings.Contains(err.Error(), "use --resume ccc333") {
		t.Errorf("err = %v", err)
	}
	if out, err := runCLI("run", "show", "ddd444"); err == nil {
		t.Errorf("a run without work is on record:\n%s", out)
	}
}

func TestSummaryCountsOnlyItsOwnReplacements(t *testing.T) {
	sandbox := func(index int, name, replaces, from string) *batch.Sandbox {
		return &batch.Sandbox{Member: fanout.NewMember(index, name, types.CreateOpts{}), Replaces: replaces, FromRun: from}
	}
	res := &batch.Result{RunID: "r2", ParentRunID: "r1", Mode: batch.ModePerSandbox, Count: 1, Skipped: 2, After: "rm", Sandboxes: []*batch.Sandbox{
		sandbox(0, "run-r1-0-r1", "run-r1-0", "r1"), sandbox(1, "run-r1-1", "", "r1"), sandbox(2, "run-r2-2", "", "")}}
	var out bytes.Buffer
	renderRunSummary(&out, res)
	requireOutput(t, out.String(), `^Run r2: 1 sandbox from the default image \(after=rm\)\nContinues run r1: 2 sandboxes already complete`)
	res.Sandboxes = append(res.Sandboxes, sandbox(2, "run-r2-2-r1", "run-r2-2", ""))
	out.Reset()
	renderRunSummary(&out, res)
	requireOutput(t, out.String(), `^Run r2: 1 sandbox and 1 replacement for lost ones from`)
}
