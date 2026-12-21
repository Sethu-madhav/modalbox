package main

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sethu-madhav/modalbox/internal/store"
	"github.com/Sethu-madhav/modalbox/internal/types"
)

type fakeImageDeleter struct {
	deleted []string
	err     error
}

func (f *fakeImageDeleter) DeleteImage(_ context.Context, id string) error {
	if f.err != nil {
		return f.err
	}
	f.deleted = append(f.deleted, id)
	return nil
}

func TestRemoveSnapshot(t *testing.T) {
	const image = "im-base"
	for _, tc := range []struct {
		name         string
		box          *types.Box
		otherSnap    bool
		defaultImage string
		keepImage    bool
		deleteErr    error
		wantErr      string // "" means the record is removed
	}{
		{name: "unused image is deleted"},
		{name: "unrelated box", box: &types.Box{Name: "ml", SandboxID: "sb-1", SnapshotImageID: "im-other", SourceImageID: "im-older"}},
		{name: "current snapshot of a box", box: &types.Box{Name: "ml", SandboxID: "sb-1", SnapshotImageID: image}, wantErr: `box "ml" (its current snapshot)`},
		{name: "box started from it", box: &types.Box{Name: "ml", SandboxID: "sb-1", SourceImageID: image}, wantErr: `box "ml" (started from it)`},
		{name: "another saved snapshot", otherSnap: true, wantErr: `saved snapshot "copy"`},
		{name: "default image", defaultImage: image, wantErr: "default_image"},
		{name: "keep image ignores users", box: &types.Box{Name: "ml", SandboxID: "sb-1", SnapshotImageID: image}, otherSnap: true, keepImage: true},
		{name: "failed delete keeps the record", deleteErr: errors.New("unavailable"), wantErr: "--keep-image"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st, err := store.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if tc.box != nil {
				if err := st.CreateBox(ctx, tc.box); err != nil {
					t.Fatal(err)
				}
			}
			ids := []string{"base"}
			if tc.otherSnap {
				ids = append(ids, "copy")
			}
			for _, id := range ids {
				if err := st.CreateSnapshot(ctx, &types.Snapshot{ID: id, ImageID: image}); err != nil {
					t.Fatal(err)
				}
			}

			fake := &fakeImageDeleter{err: tc.deleteErr}
			var images types.ImageDeleter
			if !tc.keepImage {
				images = fake
			}
			var out bytes.Buffer
			err = removeSnapshot(ctx, "base", st, images, tc.defaultImage, &out)

			_, getErr := st.GetSnapshot(ctx, "base")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want it to mention %q", err, tc.wantErr)
				}
				if getErr != nil || len(fake.deleted) != 0 {
					t.Fatalf("refused removal changed something: record err=%v deleted=%v", getErr, fake.deleted)
				}
				return
			}
			if err != nil {
				t.Fatalf("removeSnapshot: %v", err)
			}
			if !errors.Is(getErr, types.ErrSnapshotNotFound) {
				t.Errorf("record still there (err=%v)", getErr)
			}
			if deleted := len(fake.deleted) == 1; deleted == tc.keepImage {
				t.Errorf("deleted images = %v with keepImage=%v", fake.deleted, tc.keepImage)
			}
			if tc.otherSnap {
				if _, err := st.GetSnapshot(ctx, "copy"); err != nil {
					t.Errorf("other snapshot of the image was removed too: %v", err)
				}
			}
		})
	}
}

func TestParseSnapshotTTL(t *testing.T) {
	for raw, want := range map[string]time.Duration{"": 0, "14d": 14 * 24 * time.Hour, "72h": 72 * time.Hour, " 90s ": 90 * time.Second} {
		if got, err := parseSnapshotTTL(raw); err != nil || got != want {
			t.Errorf("parseSnapshotTTL(%q) = (%v, %v), want %v", raw, got, err, want)
		}
	}
	for _, raw := range []string{"0", "0d", "-1h", "-3d", "1.5d", "1500ms", "soon", "999999999999d", "99999999d"} {
		if got, err := parseSnapshotTTL(raw); !errors.Is(err, types.ErrInvalidConfig) {
			t.Errorf("parseSnapshotTTL(%q) = (%v, %v), want ErrInvalidConfig", raw, got, err)
		}
	}
}

func TestExpiryWarningsInCommands(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	t.Setenv("MODALBOX_DIR", dir)
	t.Setenv("MODALBOX_HUB", "")
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	// Rows as an older modalbox left them: nothing recorded about the images.
	box := &types.Box{Name: "ml", SandboxID: "sb-1", Profile: types.ProfileGPU, GPU: "L4", Status: types.StatusPaused, SnapshotImageID: "im-1", LastActiveAt: now.AddDate(0, 0, -26)}
	if err := st.CreateBox(ctx, box); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSnapshot(ctx, &types.Snapshot{ID: "base", ImageID: "im-2", CreatedAt: now.AddDate(0, 0, -40)}); err != nil {
		t.Fatal(err)
	}
	if box, err = st.GetBox(ctx, "ml"); err != nil {
		t.Fatal(err)
	}
	snaps, err := st.ListSnapshots(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	st.Close()

	run := func(args ...string) (stdout, stderr string) {
		t.Helper()
		var out, errOut bytes.Buffer
		cmd := newRootCmd()
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("modalbox %v: %v", args, err)
		}
		return out.String(), errOut.String()
	}
	for _, args := range [][]string{{"ls"}, {"ls", "--json"}} {
		out, errOut := run(args...)
		if strings.Contains(out, "Warning") {
			t.Errorf("%v: warnings on stdout:\n%s", args, out)
		}
		for _, want := range []string{`box "ml": its pause snapshot im-1 may expire`, "`modalbox wake ml` and then `modalbox pause ml`", `saved snapshot "base" has probably expired`} {
			if !strings.Contains(errOut, want) {
				t.Errorf("%v: stderr misses %q:\n%s", args, want, errOut)
			}
		}
	}
	out, errOut := run("snapshot", "ls")
	if !strings.Contains(out, "EXPIRES") || !strings.Contains(out, "unknown") || !strings.Contains(errOut, `"base"`) {
		t.Errorf("snapshot ls:\n%s%s", out, errOut)
	}

	var status bytes.Buffer
	if err := renderBoxStatus(&status, box, nil, &types.Config{}, false, now); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(status.String(), "im-1 (expires: unknown)") {
		t.Errorf("status misses the expiry:\n%s", status.String())
	}

	check := checkSnapshotExpiry([]*types.Box{box}, snaps, now)
	if check == nil || check.Status != severityWarn || !strings.Contains(check.Detail, `box "ml"`) || !strings.Contains(check.Detail, `"base"`) {
		t.Errorf("doctor check = %+v, want a warning for both", check)
	}
	box.SnapshotInfo = &types.ImageInfo{ImageID: "im-1", Kind: types.ImageKindPause, SandboxID: "sb-1", NoExpiry: true}
	if check := checkSnapshotExpiry([]*types.Box{box}, nil, now); check == nil || check.Status != severityPass {
		t.Errorf("doctor check = %+v, want pass", check)
	}
	if check := checkSnapshotExpiry(nil, nil, now); check != nil {
		t.Errorf("doctor check without snapshots = %+v, want none", check)
	}
}
