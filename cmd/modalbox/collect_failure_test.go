package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

// editStdout lets edit change everything an exec writes to stdout. An error
// from edit is what reading it ends with.
func editStdout(p *types.ExecPipes, edit func([]byte) ([]byte, error)) {
	orig := p.Stdout
	r, w := io.Pipe()
	p.Stdout = r
	go func() {
		data, _ := io.ReadAll(orig)
		_ = orig.Close()
		data, err := edit(data)
		_, _ = w.Write(data)
		_ = w.CloseWithError(err)
	}()
}

// tarWithoutEnd cuts a tar stream right before its end marker.
func tarWithoutEnd(data []byte) []byte {
	return data[:(len(bytes.TrimRight(data, "\x00"))+511)/512*512]
}

func TestRunCollectNoticesBrokenStream(t *testing.T) {
	for name, streamErr := range map[string]error{"looks finished": nil, "fails": errors.New("stream reset")} {
		t.Run(name, func(t *testing.T) {
			h := newRunHarness(t)
			h.lc.wrapPipes = func(_ *types.Box, argv []string, p *types.ExecPipes) {
				if slices.Contains(argv, "modalbox-run-collect") {
					editStdout(p, func(data []byte) ([]byte, error) { return tarWithoutEnd(data), streamErr })
				}
			}
			collect := filepath.Join(t.TempDir(), "c")
			err := runRun(context.Background(), h.deps(), runOptions{Count: 1, CollectDir: collect, Command: []string{"/bin/sh", "-c", `echo hi > "$MODALBOX_OUTPUT/f.txt"`}})
			if err == nil || !strings.Contains(err.Error(), "run-abc123-0: collect failed") {
				t.Errorf("err = %v, want a failed collect", err)
			}
			if _, err := os.Stat(filepath.Join(collect, "abc123", "run-abc123-0")); err == nil {
				t.Error("an incomplete copy was saved as if it were complete")
			}
		})
	}
}

func TestForkCollectNoticesBrokenStream(t *testing.T) {
	requireGit(t)
	for name, tc := range map[string]struct {
		keep int // bytes of the patch that arrive
		err  error
	}{
		"cut":                     {60, nil},
		"cut before anything":     {0, nil},
		"fails":                   {60, errors.New("stream reset")},
		"fails before first byte": {0, errors.New("stream reset")},
	} {
		t.Run(name, func(t *testing.T) {
			src := forkSourceBox("dev1")
			src.RepoURL = "git@github.com:acme/webapp.git"
			h := newForkHarness(t, src)
			h.lc.template = makeRepoTemplate(t)
			h.lc.wrapPipes = func(_ *types.Box, argv []string, p *types.ExecPipes) {
				if slices.Contains(argv, "modalbox-fork-collect") && argv[len(argv)-1] == "patch" {
					editStdout(p, func(data []byte) ([]byte, error) { return data[:tc.keep], tc.err })
				}
			}
			dir := filepath.Join(t.TempDir(), "forks")
			err := runFork(context.Background(), h.deps(), forkOptions{Source: "dev1", Count: 1, Parallel: 1, CollectDir: dir, Command: []string{"/bin/sh", "-c", "echo two >> a.txt"}})
			if err == nil || !strings.Contains(err.Error(), "dev1-f1: collect failed") {
				t.Errorf("err = %v, want a failed collect", err)
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Errorf("a patch that did not arrive was saved: %v", entries)
			}
			if strings.Contains(h.out.String()+h.errOut.String(), "changed nothing") {
				t.Errorf("a lost patch was reported as no changes:\n%s", h.errOut.String())
			}
		})
	}
}

func TestForkPrepareNoticesMissingLines(t *testing.T) {
	requireGit(t)
	src := forkSourceBox("dev1")
	src.RepoURL = "git@github.com:acme/webapp.git"
	h := newForkHarness(t, src)
	h.lc.template = makeRepoTemplate(t)
	h.lc.wrapPipes = func(_ *types.Box, argv []string, p *types.ExecPipes) {
		if slices.Contains(argv, "modalbox-fork-prepare") {
			editStdout(p, func(data []byte) ([]byte, error) { return data[:bytes.IndexByte(data, '\n')+1], nil })
		}
	}
	err := runFork(context.Background(), h.deps(), forkOptions{Source: "dev1", Count: 1, Parallel: 1, CollectDir: t.TempDir(), Command: []string{"true"}})
	if err == nil || !strings.Contains(fmt.Sprint(err), "incomplete") {
		t.Errorf("err = %v, want the incomplete answer reported instead of \"not a git repository\"", err)
	}
}
