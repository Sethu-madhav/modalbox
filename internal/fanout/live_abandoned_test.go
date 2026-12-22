package fanout

import (
	"strings"
	"testing"
)

func TestAbandonedAdviceFitsWhatWasGoingOn(t *testing.T) {
	l := &Live{}
	l.set("creating", doingCreate)
	l.set("pausing", doingPause)
	l.set("pause-failed", doingPauseError)
	l.set("working", doingWork)

	for _, line := range strings.Split(strings.TrimSpace(l.Abandoned()), "\n") {
		name, _, _ := strings.Cut(strings.TrimSpace(line), ":")
		var want []string
		switch name {
		case "creating":
			want = []string{"Modal dashboard", "unless it is persistent"}
		case "pausing", "pause-failed": // the user asked to keep these
			want = []string{"modalbox pause " + name, "modalbox rm " + name}
		case "working":
			want = []string{"modalbox rm " + name}
		default:
			t.Fatalf("unexpected line %q", line)
		}
		for _, w := range want {
			if !strings.Contains(line, w) {
				t.Errorf("%q does not mention %q", line, w)
			}
		}
	}
}
