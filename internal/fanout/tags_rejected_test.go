package fanout

import (
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestBilledCostNoteNamesRejectedTags(t *testing.T) {
	tagged, rejected := &Member{SandboxID: "sb-1"}, &Member{SandboxID: "sb-2"}
	tagged.markStarted(&types.Box{Profile: types.ProfileGPU, GPU: "L4"}, time.Now())
	rejected.markStarted(&types.Box{Profile: types.ProfileGPU, GPU: "L4", TagsRejected: true}, time.Now())
	if note := BilledCostNote([]*Member{tagged}); strings.Contains(note, "rejected") {
		t.Errorf("note = %q", note)
	}
	note := BilledCostNote([]*Member{tagged, rejected, {SandboxID: "sx-1"}})
	if !strings.Contains(note, "Modal rejected the tags of 1 sandbox,") || !strings.Contains(note, "1 persistent") {
		t.Errorf("note = %q", note)
	}
}
