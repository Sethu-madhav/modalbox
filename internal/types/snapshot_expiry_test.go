package types

import (
	"strings"
	"testing"
	"time"
)

func TestBoxSnapshotWarning(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	exact := func(left time.Duration) *ImageInfo {
		return &ImageInfo{ImageID: "im-1", Kind: ImageKindPause, SandboxID: "sb-1", ExpiresAt: now.Add(left)}
	}
	forever := &ImageInfo{ImageID: "im-1", Kind: ImageKindPause, SandboxID: "sb-1", NoExpiry: true}
	otherSandbox := &ImageInfo{ImageID: "im-1", Kind: ImageKindPause, SandboxID: "sb-0", NoExpiry: true}
	exit := &ImageInfo{ImageID: "im-1", Kind: ImageKindExit, SandboxID: "sb-1", ExpiresAt: now.Add(3 * day)}

	for _, tc := range []struct {
		name    string
		status  BoxStatus
		sandbox string
		info    *ImageInfo
		idle    time.Duration
		want    string // "" for no warning
	}{
		{"no expiry", StatusPaused, "sb-1", forever, 400 * day, ""},
		{"8 days left", StatusPaused, "sb-1", exact(8 * day), day, ""},
		{"7 days left", StatusPaused, "sb-1", exact(7 * day), day, "expires on 2026-12-27"},
		{"past", StatusPaused, "sb-1", exact(-day), day, "expired on 2026-12-19. Try `modalbox wake ml`"},
		{"exit snapshot", StatusPaused, "sb-1", exit, 27 * day, "may expire around 2026-12-23"},
		{"no record, recent", StatusPaused, "sb-1", nil, 10 * day, ""},
		{"no record, old", StatusPaused, "sb-1", nil, 25 * day, "may expire around"},
		{"no record, very old", StatusPaused, "sb-1", nil, 40 * day, "has probably expired"},
		{"exited by itself after the recorded image", StatusPaused, "sb-1", otherSandbox, 25 * day, "may expire around"},
		{"running", StatusRunning, "sb-1", exact(day), 0, ""},
		{"native persistent", StatusPaused, "sx-1", nil, 90 * day, ""},
	} {
		box := &Box{Name: "ml", SandboxID: tc.sandbox, Status: tc.status, SnapshotImageID: "im-1", SnapshotInfo: tc.info, LastActiveAt: now.Add(-tc.idle)}
		got := BoxSnapshotWarning(box, now)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: warning = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestSavedSnapshotWarning(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	old := &Snapshot{ID: "base", ImageID: "im-1", CreatedAt: now.AddDate(0, 0, -26)}
	if got := SavedSnapshotWarning(old, now); !strings.Contains(got, "may expire around 2026-12-24") || !strings.Contains(got, "--from base") {
		t.Errorf("old record: %q", got)
	}
	if got := FormatImageExpiry(old.ImageInfo); got != "unknown" {
		t.Errorf("expiry of an unrecorded image = %q, want unknown", got)
	}
	old.ImageInfo = &ImageInfo{ImageID: "im-1", Kind: ImageKindSaved, NoExpiry: true}
	if got := SnapshotWarnings(nil, []*Snapshot{old, nil}, now); len(got) != 0 {
		t.Errorf("permanent snapshot warned: %v", got)
	}
	if got := FormatImageExpiry(old.ImageInfo); got != "never" {
		t.Errorf("expiry = %q, want never", got)
	}
}
