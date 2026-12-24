package bench

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/timing"
)

func sampleReport() *Report {
	c := newCollector()
	// Top-level phases are always shown, even under 1ms; sub-phases under 1ms
	// (auth.init, create.tunnels, ensure.get_sandbox) are hidden in the table.
	c.addWithSubs("auth", 400*time.Microsecond, phasesOf([]phaseSpec{{"auth.init", 0.2}}))
	c.addWithSubs("create", 8210*time.Millisecond, phasesOf([]phaseSpec{{"create.sandbox", 434}, {"create.tunnels", 0.01}}))
	c.addWithSubs("wake.ssh", 4500*time.Millisecond, sessionAppend(4500*time.Millisecond, []phaseSpec{
		{"proxy.init", 80}, {"ensure.get_sandbox", 0.03}, {"ensure.resume", 3000}, {"proxy.wake", 3500},
		{"proxy.exec_start", 120}, {"proxy.first_byte", 300},
	}))
	c.addTransfer("sftp.upload", 2*time.Second, 16<<20)
	c.addTransfer("sftp.download", 500*time.Millisecond, 16<<20)
	return &Report{
		SchemaVersion:   SchemaVersion,
		StartedAt:       time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC),
		ModalboxVersion: "v1.2.3",
		Options:         ReportOptions{Profile: "lite", Runtime: "gvisor", IdleSecs: 300, Runs: 3, PayloadBytes: 16 << 20},
		Mode:            ReportMode{Sandbox: SandboxPersistent, Multiplexed: true},
		RunsRequested:   3,
		RunsCompleted:   1,
		Phases:          c.stats(),
		Error:           "run 2/3: wake.ssh: boom",
	}
}

type phaseSpec struct {
	name string
	ms   float64
}

func phasesOf(specs []phaseSpec) []timing.Phase {
	var out []timing.Phase
	for _, s := range specs {
		out = append(out, timing.Phase{Name: s.name, MS: s.ms})
	}
	return out
}

func sessionAppend(wall time.Duration, specs []phaseSpec) []timing.Phase {
	out := phasesOf(specs)
	return append(out, sessionRemainder(wall, out)...)
}

func TestRenderTable(t *testing.T) {
	var buf bytes.Buffer
	if err := RenderTable(&buf, sampleReport()); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{
		"modalbox-bench  2026-12-12T10:00:00Z  (modalbox v1.2.3)",
		"profile:      lite",
		"runtime:      gvisor",
		"native persistent sandbox (sx-)",
		"runs:         1/3 completed",
		"payload:      16 MiB",
		"multiplexing: yes",
		"stopped early: run 2/3: wake.ssh: boom",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("table missing %q:\n%s", want, out)
		}
	}

	rows := map[string]string{}
	var order []string
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		rows[fields[0]] = line
		order = append(order, fields[0])
	}
	header := rows["PHASE"]
	for _, col := range []string{"N", "MEDIAN", "P90", "MIN", "MAX", "MIB/S"} {
		if !strings.Contains(header, col) {
			t.Errorf("header %q lacks %s", header, col)
		}
	}
	if r := rows["create"]; !strings.HasPrefix(r, "create ") || !strings.Contains(r, "8.21s") {
		t.Errorf("create row = %q", r)
	}
	if r := rows["proxy.wake"]; !strings.HasPrefix(r, "  proxy.wake ") || !strings.Contains(r, "3.50s") {
		t.Errorf("proxy.wake row not indented one level: %q", r)
	}
	if r := rows["ensure.resume"]; !strings.HasPrefix(r, "    ensure.resume ") {
		t.Errorf("ensure.resume row not indented two levels: %q", r)
	}
	// 4500 - (80 + 3500 + 120 + 300) = 500ms
	if r := rows["ssh.session"]; !strings.HasPrefix(r, "  ssh.session ") || !strings.Contains(r, "500ms") {
		t.Errorf("ssh.session row = %q", r)
	}
	if r := rows["sftp.upload"]; !strings.Contains(r, "2.00s") || !strings.HasSuffix(r, "  8.00") {
		t.Errorf("sftp.upload row lacks MiB/s: %q", r)
	}
	if r := rows["sftp.download"]; !strings.Contains(r, "500ms") || !strings.HasSuffix(r, "  32.0") {
		t.Errorf("sftp.download row lacks one-decimal MiB/s: %q", r)
	}
	if r := rows["auth"]; !strings.HasPrefix(r, "auth ") || !strings.Contains(r, "0.40ms") {
		t.Errorf("top-level phase under 1ms must still show: %q", r)
	}
	if r := rows["create.sandbox"]; !strings.HasPrefix(r, "  create.sandbox ") {
		t.Errorf("create.sandbox row = %q", r)
	}
	for _, hidden := range []string{"auth.init", "create.tunnels", "ensure.get_sandbox"} {
		if r, ok := rows[hidden]; ok {
			t.Errorf("sub-ms sub-phase %s shown: %q", hidden, r)
		}
	}
	if !strings.Contains(out, "\n3 sub-phases under 1ms omitted (shown with --json)\n") {
		t.Errorf("table lacks omitted footer:\n%s", out)
	}
	if strings.Index(out, "omitted") > strings.Index(out, "stopped early") {
		t.Errorf("footer must come right after the table, before the error line:\n%s", out)
	}
	for i, line := range strings.Split(out, "\n") {
		if strings.TrimRight(line, " \t") != line {
			t.Errorf("line %d ends in whitespace: %q", i+1, line)
		}
	}
	pos := func(name string) int {
		for i, n := range order {
			if n == name {
				return i
			}
		}
		return -1
	}
	if !(pos("wake.ssh") < pos("proxy.init") && pos("proxy.wake") < pos("ensure.resume") && pos("ensure.resume") < pos("proxy.exec_start")) {
		t.Errorf("unexpected row order: %v", order)
	}
}

func TestRenderTableModes(t *testing.T) {
	r := sampleReport()
	r.Mode = ReportMode{Sandbox: SandboxSnapshot, Multiplexed: false}
	r.Options.PayloadBytes = 0
	r.Error = ""
	var buf bytes.Buffer
	if err := RenderTable(&buf, r); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"snapshot-backed", "payload:      skipped", "multiplexing: no"} {
		if !strings.Contains(out, want) {
			t.Errorf("table missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "stopped early") {
		t.Errorf("unexpected error line:\n%s", out)
	}
}

func TestRenderJSONShape(t *testing.T) {
	var buf bytes.Buffer
	if err := RenderJSON(&buf, sampleReport()); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, buf.String())
	}
	for _, key := range []string{"schema_version", "started_at", "modalbox_version", "options", "mode", "runs_requested", "runs_completed", "phases", "error"} {
		if _, ok := doc[key]; !ok {
			t.Errorf("JSON lacks %q", key)
		}
	}
	if doc["schema_version"].(float64) != SchemaVersion || doc["started_at"] != "2026-12-12T10:00:00Z" {
		t.Errorf("header = %v %v", doc["schema_version"], doc["started_at"])
	}
	mode := doc["mode"].(map[string]any)
	if mode["sandbox"] != "persistent" || mode["multiplexed"] != true {
		t.Errorf("mode = %v", mode)
	}
	opts := doc["options"].(map[string]any)
	if opts["profile"] != "lite" || opts["payload_bytes"].(float64) != 16<<20 {
		t.Errorf("options = %v", opts)
	}

	phases := doc["phases"].([]any)
	byKey := map[string]map[string]any{}
	for _, p := range phases {
		m := p.(map[string]any)
		byKey[m["parent"].(string)+"/"+m["name"].(string)] = m
		for _, key := range []string{"name", "parent", "depth", "n", "min_ms", "median_ms", "p90_ms", "max_ms", "mean_ms", "samples_ms"} {
			if _, ok := m[key]; !ok {
				t.Errorf("phase %v lacks %q", m["name"], key)
			}
		}
	}
	create := byKey["/create"]
	if create == nil || create["median_ms"].(float64) != 8210 || len(create["samples_ms"].([]any)) != 1 {
		t.Errorf("create = %v", create)
	}
	if _, ok := create["mib_per_sec"]; ok {
		t.Errorf("non-transfer phase has mib_per_sec")
	}
	for _, k := range []string{"auth/auth.init", "create/create.tunnels", "wake.ssh/ensure.get_sandbox"} {
		if byKey[k] == nil {
			t.Errorf("JSON must keep sub-ms sub-phase %s", k)
		}
	}
	if w := byKey["wake.ssh/proxy.wake"]; w == nil || w["depth"].(float64) != 1 {
		t.Errorf("wake.ssh/proxy.wake = %v", w)
	}
	if up := byKey["/sftp.upload"]; up == nil || up["mib_per_sec"].(float64) != 8 || up["bytes"].(float64) != 16<<20 {
		t.Errorf("sftp.upload = %v", up)
	}

	// A clean report omits "error".
	r := sampleReport()
	r.Error = ""
	buf.Reset()
	_ = RenderJSON(&buf, r)
	if strings.Contains(buf.String(), `"error"`) {
		t.Errorf("clean report has an error key")
	}
}

func TestRenderTableNoFooterWhenNothingHidden(t *testing.T) {
	c := newCollector()
	c.addWithSubs("create", time.Second, phasesOf([]phaseSpec{{"create.sandbox", 900}}))
	var buf bytes.Buffer
	if err := RenderTable(&buf, &Report{Phases: c.stats()}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "omitted") {
		t.Errorf("unexpected footer:\n%s", buf.String())
	}
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.HasSuffix(line, " ") {
			t.Errorf("line ends in a space: %q", line)
		}
	}
}

func TestTableRowsKeepsParentOfShownChild(t *testing.T) {
	phases := []PhaseStats{
		{Name: "wake.ssh", Depth: 0, MaxMS: 0.1},
		{Name: "proxy.wake", Parent: "wake.ssh", Depth: 1, MaxMS: 0.5},
		{Name: "ensure.resume", Parent: "wake.ssh", Depth: 2, MaxMS: 40},
		{Name: "proxy.init", Parent: "wake.ssh", Depth: 1, MaxMS: 0.5},
		{Name: "ensure.get_sandbox", Parent: "wake.ssh", Depth: 2, MaxMS: 0.03},
		{Name: "proxy.exec_start", Parent: "wake.ssh", Depth: 1, MaxMS: 1},
	}
	rows, hidden := tableRows(phases)
	var names []string
	for _, r := range rows {
		names = append(names, r.Name)
	}
	if got := strings.Join(names, ","); got != "wake.ssh,proxy.wake,ensure.resume,proxy.exec_start" || hidden != 2 {
		t.Errorf("rows = %s hidden = %d", got, hidden)
	}
}

func TestFormatRate(t *testing.T) {
	tests := []struct {
		in   float64
		want string
	}{
		{0.2186, "0.22"},
		{1.1, "1.10"},
		{9.994, "9.99"},
		{10, "10.0"},
		{112.44, "112.4"},
	}
	for _, tt := range tests {
		if got := FormatRate(tt.in); got != tt.want {
			t.Errorf("FormatRate(%v) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
