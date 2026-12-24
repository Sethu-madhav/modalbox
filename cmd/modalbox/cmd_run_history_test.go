package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// runCLI runs modalbox as main does, but without its signal handling.
func runCLI(args ...string) (string, error) {
	c := newRootCmd()
	stopOwnersOnHangup(c)
	var b bytes.Buffer
	c.SetOut(&b)
	c.SetErr(&b)
	c.SetArgs(args)
	err := c.Execute()
	return b.String(), err
}

func isolateState(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("MODALBOX_DIR", filepath.Join(dir, "state"))
	t.Setenv("MODALBOX_HUB", "")
}

// historyHarness does runs whose history is where the command line looks for it.
func historyHarness(t *testing.T) (*runHarness, func(id string) runDeps) {
	t.Helper()
	h := newRunHarness(t)
	isolateState(t)
	st, err := openLocalStore()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h.st = st
	return h, func(id string) runDeps {
		d := h.deps()
		d.NewRunID = func() (string, error) { return id, nil }
		if d.RunsDir, err = types.RunsDir(); err != nil {
			t.Fatal(err)
		}
		return d
	}
}

func requireOutput(t *testing.T, text string, patterns ...string) {
	t.Helper()
	for _, p := range patterns {
		if !regexp.MustCompile(p).MatchString(text) {
			t.Errorf("no match for %q in:\n%s", p, text)
		}
	}
}

func TestRunHistoryCommands(t *testing.T) {
	h, deps := historyHarness(t)
	collect := t.TempDir()
	if out, err := runCLI("run", "ls"); err != nil || !strings.Contains(out, "No runs found") {
		t.Errorf("run ls without runs: %q, %v", out, err)
	}
	ctx := context.Background()
	if err := runRun(ctx, deps("aaa111"), runOptions{Count: 2, Command: []string{"sh", "-c", "echo from $MODALBOX_RUN_INDEX; echo oops >&2"}}); err != nil {
		t.Fatal(err)
	}
	h.out.Reset()
	opts := runOptions{Count: 1, Items: []string{"good", "bad"}, CollectDir: collect, JSON: true,
		Command: []string{"sh", "-c", `echo "item {}"; echo x > "$MODALBOX_OUTPUT/x"; test {} = good`}}
	if err := runRun(ctx, deps("bbb222"), opts); err == nil {
		t.Fatal("the bad item did not fail")
	}
	var printed map[string]any
	if err := json.Unmarshal(h.out.Bytes(), &printed); err != nil {
		t.Errorf("--json printed something else as well: %v\n%s", err, h.out.String())
	}

	out, err := runCLI("run", "ls")
	if err != nil {
		t.Fatal(err)
	}
	requireOutput(t, out, `(?s)RUN ID +STATUS +MODE +ITEMS +PROFILE +EST COST +STARTED +DURATION +COMMAND\nbbb222.*\naaa111`,
		`bbb222 +failed +items +1/2 done \(1 failed\) +dev +~\$\S+ +just now +\S+ +sh -c echo "item`,
		`aaa111 +ok +per-sandbox +- +dev`)
	if out, err := runCLI("run", "ls", "--limit", "1"); err != nil || strings.Contains(out, "aaa111") || !strings.Contains(out, "bbb222") {
		t.Errorf("--limit 1: %v\n%s", err, out)
	}
	var list []map[string]any
	if out, err := runCLI("run", "ls", "--limit", "0", "--json"); err != nil || json.Unmarshal([]byte(out), &list) != nil || len(list) != 2 || list[1]["run_id"] != "aaa111" || list[0]["items_failed"] != 1.0 {
		t.Errorf("--json: %v\n%s", err, out)
	}

	if out, err = runCLI("run", "show", "bbb222"); err != nil {
		t.Fatal(err)
	}
	requireOutput(t, out, `Status: +failed`, `Collected in: +`+regexp.QuoteMeta(filepath.Join(collect, "bbb222")), `Logs: +\S+bbb222`, `Finished: .*\(after`,
		`run-bbb222-0 +sx-\S+ +removed +1 done, 1 failed`, `0 +good +done +0 +1 +run-bbb222-0 +\S+ +\S+item-0-good`, `1 +bad +failed +1 +1 +run-bbb222-0`,
		`Problems:\n +item #1 "bad": exit 1`, `Cost estimate: ~\$`, `modalbox cost --filter modalbox_run=bbb222`)
	if out, err = runCLI("run", "show", "aaa111"); err != nil {
		t.Fatal(err)
	}
	requireOutput(t, out, `Status: +ok`, `run-aaa111-1 +sx-\S+ +removed +0 +\S+ +-`)

	for _, tc := range []struct {
		args string
		want string // what is printed, or the error
		fail bool
	}{
		{args: "bbb222 --item 0", want: "^=== attempt 1 on run-bbb222-0 ===\nitem good\n$"},
		{args: "bbb222 --logs", want: "(?s)^==> run.log <==\nPlan: run bbb222.*\n==> items/item-0-good.log <==\n.*item good\n.*\n==> items/item-1-bad.log <==\n.*item bad\n$"},
		{args: "aaa111 --logs", want: "(?s)==> sandboxes/run-aaa111-0.log <==\n.*from 0\n.*==> sandboxes/run-aaa111-1.log <==\n.*from 1\n"},
		{args: "aaa111 --sandbox run-aaa111-1", want: "from 1\n"},
		{args: "aaa111 --sandbox run-aaa111-1", want: "oops\n"},
		{args: "bbb222 --item 2", want: "its items are 0 to 1", fail: true},
		{args: "bbb222 --item -1", want: "its items are 0 to 1", fail: true},
		{args: "aaa111 --item 0", want: "has no items; use --sandbox", fail: true},
		{args: "bbb222 --sandbox run-bbb222-0", want: "use --item N", fail: true},
		{args: "aaa111 --sandbox ../run", want: "it has run-aaa111-0, run-aaa111-1", fail: true},
		{args: "bbb222 --logs --json", want: "none of the others can be", fail: true},
		{args: "zzz999", want: "run not found: zzz999.*run ls", fail: true},
	} {
		out, err := runCLI(append([]string{"run", "show"}, strings.Fields(tc.args)...)...)
		if tc.fail != (err != nil) {
			t.Errorf("%s: err = %v", tc.args, err)
			continue
		}
		if tc.fail {
			out = err.Error()
		}
		requireOutput(t, out, tc.want)
	}

	var doc struct {
		Run    types.RunRecord
		Result map[string]any
		Items  []struct {
			Item     string
			LogFile  string `json:"log_file"`
			Attempts []map[string]any
		}
	}
	if out, err = runCLI("run", "show", "--json", "bbb222"); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc.Run.ID != "bbb222" || doc.Run.Spec == nil || doc.Result["run_id"] != "bbb222" || len(doc.Items) != 2 || doc.Items[1].Attempts[0]["exit_code"] != 1.0 || doc.Items[1].LogFile == "" {
		t.Errorf("--json: %v\n%s", err, out)
	}

	if err := os.RemoveAll(doc.Run.LogDir); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"--logs", "--item=0"} {
		if _, err := runCLI("run", "show", "bbb222", flag); err == nil || !strings.Contains(err.Error(), "not in "+doc.Run.LogDir+" any more") {
			t.Errorf("%s without the logs: %v", flag, err)
		}
	}
}

// preempting is a Modal that takes the first sandbox of each run away.
type preempting struct{ *runFakeLifecycle }

func (preempting) InspectTermination(_ context.Context, b *types.Box) (*types.TerminationInfo, error) {
	if strings.HasSuffix(b.Name, "1-0") {
		return &types.TerminationInfo{Terminated: true, Reason: types.TerminationPreempted, RawReason: "preempted"}, nil
	}
	return &types.TerminationInfo{}, nil
}

func TestRunHistoryShowsReplacements(t *testing.T) {
	h, deps := historyHarness(t)
	killed := `echo "from $MODALBOX_RUN_NAME"; case $MODALBOX_RUN_NAME in *1-0) exit 137;; esac`
	for id, opts := range map[string]runOptions{"aaa111": {Count: 2}, "bbb111": {Count: 1, Items: []string{"x"}}} {
		d := deps(id)
		d.Lifecycle = preempting{h.lc}
		opts.Command = []string{"sh", "-c", killed}
		if err := runRun(context.Background(), d, opts); err != nil {
			t.Fatal(err)
		}
	}
	const ended = "=== the sandbox has ended: preempted ===\n"
	for _, tc := range []struct{ args, want string }{
		{"aaa111", `(?s)run-aaa111-0 +\S+ +removed +preempted; replaced by run-aaa111-0-r1 .*\nrun-aaa111-0-r1 +\S+ +removed +0 .*\nrun-aaa111-1 +\S+ +removed +0 `},
		{"aaa111 --logs", "(?s)==> sandboxes/run-aaa111-0.log <==\nfrom run-aaa111-0\n" + ended + "\n==> sandboxes/run-aaa111-0-r1.log <==\nfrom run-aaa111-0-r1\n\n==> sandboxes/run-aaa111-1.log <=="},
		{"aaa111 --sandbox run-aaa111-0", "^from run-aaa111-0\n" + ended + "$"},
		{"aaa111 --sandbox run-aaa111-0-r1", "^from run-aaa111-0-r1\n$"},
		{"aaa111 --json", `(?s)"termination_reason": "preempted",\s+"replaced_by": "run-aaa111-0-r1".*"replaces": "run-aaa111-0"`},
		{"bbb111", `(?s)run-bbb111-0 +\S+ +removed +0 done, 0 failed \(preempted; replaced by run-bbb111-0-r1\).*0 +x +done +0 +2 +run-bbb111-0-r1`},
		{"bbb111 --item 0", "^=== attempt 1 on run-bbb111-0 ===\nfrom run-bbb111-0\n" + ended + "=== attempt 2 on run-bbb111-0-r1 ===\nfrom run-bbb111-0-r1\n$"},
	} {
		out, err := runCLI(append([]string{"run", "show"}, strings.Fields(tc.args)...)...)
		if err != nil {
			t.Errorf("%s: %v", tc.args, err)
		}
		requireOutput(t, out, tc.want)
	}
	if _, err := runCLI("run", "show", "aaa111", "--sandbox", "run-aaa111-0-r2"); err == nil || !strings.Contains(err.Error(), "it has run-aaa111-0, run-aaa111-0-r1, run-aaa111-1") {
		t.Errorf("a sandbox that was not created: %v", err)
	}
}

// A run that was killed has no result, and its items tell how far it got.
func TestShowARunWithoutAnEnd(t *testing.T) {
	isolateState(t)
	st, err := openLocalStore()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if err := st.CreateRun(ctx, &types.RunRecord{ID: "aaa111", Mode: "items", Status: types.RunStatusRunning, Profile: "gpu", GPU: "L4", SandboxesCount: 2, ItemsTotal: 3,
		Command: []string{"work"}, Spec: &types.RunSpec{BaseName: "job"}, StartedAt: time.Now().Add(-2 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	for i, it := range []types.RunItemRecord{{Status: "done", AttemptsJSON: `[{"sandbox":"job-aaa111-0","exit_code":0,"duration_ms":1500}]`}, {Status: "done", CollectError: "stream reset"}, {Status: types.RunItemCollecting}} {
		it.RunID, it.Index, it.Value = "aaa111", i, string(rune('a'+i))
		if err := st.UpsertRunItem(ctx, &it); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.CreateBox(ctx, &types.Box{Name: "job-aaa111-1", SandboxID: "sb-left", Status: types.StatusRunning}); err != nil {
		t.Fatal(err)
	}
	// It was killed while a replacement worked, which is still billed.
	if err := st.CreateBox(ctx, &types.Box{Name: "job-aaa111-0-r1", SandboxID: "sb-new", Status: types.StatusRunning}); err != nil {
		t.Fatal(err)
	}
	out, err := runCLI("run", "ls")
	if err != nil {
		t.Fatal(err)
	}
	requireOutput(t, out, `aaa111 +running +items +1/3 done \(1 failed\) +gpu \(L4\) +- +2h ago +- +work`)
	if out, err = runCLI("run", "show", "aaa111"); err != nil {
		t.Fatal(err)
	}
	requireOutput(t, out, `Status: +running \(modalbox is still working on it, or was ended`, `job-aaa111-0 +- +no box`, `job-aaa111-0-r1 +sb-new +running`, `job-aaa111-1 +sb-left +running`,
		`0 +a +done +0 +1 +job-aaa111-0 +1.5s`, `2 +c +collecting`, `item #1: collect failed \(stream reset\)`)
	if strings.Contains(out, "-r2") {
		t.Errorf("a replacement that was never created is shown:\n%s", out)
	}
	if _, err := runCLI("run", "show", "aaa111", "--logs"); err == nil || !strings.Contains(err.Error(), "no logs of run aaa111 were saved") {
		t.Errorf("--logs: %v", err)
	}
}

func TestRunHistoryIsOnTheHubHost(t *testing.T) {
	isolateState(t)
	t.Setenv("MODALBOX_HUB", "https://hub.example.ts.net")
	for _, args := range [][]string{{"run", "ls"}, {"run", "show", "abc123"}} {
		if _, err := runCLI(args...); err == nil || !strings.Contains(err.Error(), "stored on the hub host") {
			t.Errorf("%v: %v", args, err)
		}
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("MODALBOX_DIR"), "state.db")); !os.IsNotExist(err) {
		t.Errorf("a local state.db was created (%v)", err)
	}
}

// Everything after "--" is the command, also if it is called like a subcommand.
func TestRunRouting(t *testing.T) {
	isolateState(t)
	for _, tc := range []struct{ args, cmd, command string }{
		{"run -- echo hi", "run", "echo hi"},
		{"run -- ls -la", "run", "ls -la"},
		{"run -n 2 --json --item show -- show me", "run", "show me"},
		{"run --gpu L4 -- ls", "run", "ls"},
		{"run ls", "ls", ""},
		{"run ls --limit 5", "ls", ""},
		{"run show abc123", "show", ""},
	} {
		root := newRootCmd()
		var got string
		var command []string
		run, _, err := root.Find([]string{"run"})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range append(run.Commands(), run) {
			c.RunE = func(cmd *cobra.Command, args []string) error {
				if got = cmd.Name(); cmd.ArgsLenAtDash() >= 0 {
					command = args[cmd.ArgsLenAtDash():]
				}
				return nil
			}
		}
		stopOwnersOnHangup(root)
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		root.SetArgs(strings.Fields(tc.args))
		if err := root.Execute(); err != nil || got != tc.cmd || strings.Join(command, " ") != tc.command {
			t.Errorf("%s: ran %q with command %q (%v), want %q with %q", tc.args, got, command, err, tc.cmd, tc.command)
		}
	}
	for args, want := range map[string]string{
		"run echo hi":            "after `--` (modalbox run [flags] -- echo hi)",
		"run lst":                "after `--`",
		"run":                    "needs a command",
		"run show":               "accepts 1 arg",
		"run ls extra":           "unknown command",
		"run ls --limit -1":      "--limit must not be negative",
		"run --recipe x show me": "unknown flag",
	} {
		if _, err := runCLI(strings.Fields(args)...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", args, err, want)
		}
	}
}
