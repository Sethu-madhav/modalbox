package fanout

import (
	"archive/tar"
	"bytes"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type tarEntry struct {
	name, body, link string
	typ              byte
	mode             int64
}

func buildTar(t *testing.T, entries ...tarEntry) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		hdr := &tar.Header{Name: e.name, Typeflag: typ, Mode: mode, Linkname: e.link, Size: int64(len(e.body)), Format: tar.FormatPAX}
		if typ != tar.TypeReg {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("WriteHeader %q: %v", e.name, err)
		}
		if typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

// extractInto extracts into <tmp>/out and returns out plus a sibling file
// that must never be touched.
func extractInto(t *testing.T, buf *bytes.Buffer) (string, string, TarResult, error) {
	t.Helper()
	tmp := t.TempDir()
	out := filepath.Join(tmp, "out")
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(tmp, "sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("untouched"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := ExtractTar(buf, out)
	return out, sentinel, res, err
}

func requireSentinel(t *testing.T, sentinel string) {
	t.Helper()
	data, err := os.ReadFile(sentinel)
	if err != nil || string(data) != "untouched" {
		t.Fatalf("file outside the destination was modified: %q %v", data, err)
	}
	entries, _ := os.ReadDir(filepath.Dir(sentinel))
	if len(entries) != 2 {
		names := []string{}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("something was created next to the destination: %v", names)
	}
}

func TestExtractTarRejectsTraversalAndAbsoluteNames(t *testing.T) {
	for _, name := range []string{"../evil.txt", "/abs.txt", "a/../../evil.txt", "a/b/../../../evil.txt", "./../evil.txt"} {
		t.Run(name, func(t *testing.T) {
			_, sentinel, _, err := extractInto(t, buildTar(t, tarEntry{name: name, body: "x"}))
			if err == nil || !strings.Contains(err.Error(), "unsafe archive entry") {
				t.Fatalf("err = %v, want unsafe archive entry", err)
			}
			requireSentinel(t, sentinel)
		})
	}
}

func TestExtractTarSymlinks(t *testing.T) {
	requireSymlinks(t)
	out, sentinel, res, err := extractInto(t, buildTar(t,
		tarEntry{name: "./", typ: tar.TypeDir, mode: 0o755},
		tarEntry{name: "./sub/", typ: tar.TypeDir, mode: 0o755},
		tarEntry{name: "./sub/real.txt", body: "real"},
		tarEntry{name: "./ok-link", typ: tar.TypeSymlink, link: "sub/real.txt"},
		tarEntry{name: "./sub/up-link", typ: tar.TypeSymlink, link: "../sub/real.txt"},
		tarEntry{name: "./escape", typ: tar.TypeSymlink, link: "../sentinel.txt"},
		tarEntry{name: "./deep-escape", typ: tar.TypeSymlink, link: "sub/../../sentinel.txt"},
		tarEntry{name: "./abs", typ: tar.TypeSymlink, link: "/etc/passwd"},
		// A file "under" a skipped escaping link becomes a real directory
		// inside the destination, never a write through the link.
		tarEntry{name: "./escape-dir", typ: tar.TypeSymlink, link: ".."},
		tarEntry{name: "./escape-dir/sentinel.txt", body: "overwritten!"},
	))
	if err != nil {
		t.Fatalf("ExtractTar: %v", err)
	}
	requireSentinel(t, sentinel)
	if target, err := os.Readlink(filepath.Join(out, "ok-link")); err != nil || target != "sub/real.txt" {
		t.Errorf("safe symlink not recreated: %q %v", target, err)
	}
	if _, err := os.Readlink(filepath.Join(out, "sub", "up-link")); err != nil {
		t.Errorf("safe ../ symlink inside the tree should be kept: %v", err)
	}
	for _, name := range []string{"escape", "deep-escape", "abs"} {
		if _, err := os.Lstat(filepath.Join(out, name)); !os.IsNotExist(err) {
			t.Errorf("unsafe symlink %s was created (err=%v)", name, err)
		}
	}
	fi, err := os.Lstat(filepath.Join(out, "escape-dir"))
	if err != nil || !fi.IsDir() {
		t.Fatalf("escape-dir should be a real directory: %v %v", fi, err)
	}
	if res.Skipped != 4 || len(res.Notes) != 4 {
		t.Errorf("skipped = %d notes = %v, want 4", res.Skipped, res.Notes)
	}
}

func TestExtractTarSymlinkChains(t *testing.T) {
	requireSymlinks(t)
	link := func(name, target string) tarEntry { return tarEntry{name: name, typ: tar.TypeSymlink, link: target} }
	file := tarEntry{name: "a/b/file.txt", body: "x"}
	for name, tc := range map[string]struct {
		entries []tarEntry
		gone    []string
		kept    []string
	}{
		"through a link to .":        {[]tarEntry{link("s", "."), link("l", "s/s/s/../../../sentinel.txt")}, []string{"l"}, []string{"s"}},
		"the other link comes later": {[]tarEntry{link("l", "s/s/s/../../../sentinel.txt"), link("s", ".")}, []string{"l"}, []string{"s"}},
		"through a link upwards":     {[]tarEntry{file, link("a/b/up", "../.."), link("l", "a/b/up/../sentinel.txt")}, []string{"l"}, []string{"a/b/up"}},
		"through two escaping links": {[]tarEntry{link("s", "."), link("one", "s/../sentinel.txt"), link("two", "one")}, []string{"one", "two"}, []string{"s"}},
		"never ends":                 {[]tarEntry{link("x", "y"), link("y", "x")}, []string{"x", "y"}, nil},
		"stays inside":               {[]tarEntry{file, link("s", "a/b"), link("l", "s/../b/file.txt"), link("dangling", "none/file")}, nil, []string{"s", "l", "dangling"}},
	} {
		t.Run(name, func(t *testing.T) {
			out, sentinel, res, err := extractInto(t, buildTar(t, tc.entries...))
			if err != nil {
				t.Fatal(err)
			}
			requireSentinel(t, sentinel)
			for _, n := range tc.gone {
				if data, err := os.ReadFile(filepath.Join(out, n)); err == nil {
					t.Errorf("%s leads out of the directory to %q", n, data)
				}
				if _, err := os.Lstat(filepath.Join(out, n)); !os.IsNotExist(err) {
					t.Errorf("%s was kept", n)
				}
			}
			for _, n := range tc.kept {
				if _, err := os.Lstat(filepath.Join(out, n)); err != nil {
					t.Errorf("%s was not kept: %v", n, err)
				}
			}
			if res.Skipped != len(tc.gone) || res.Links != len(tc.kept) {
				t.Errorf("result = %+v", res)
			}
		})
	}
}

// What an interrupted transfer left behind is kept as well.
func TestExtractTarChecksSymlinksOfPartialArchives(t *testing.T) {
	requireSymlinks(t)
	buf := buildTar(t, tarEntry{name: "s", typ: tar.TypeSymlink, link: "."}, tarEntry{name: "l", typ: tar.TypeSymlink, link: "s/../sentinel.txt"})
	buf.Truncate(buf.Len() - 1024)
	out, _, _, err := extractInto(t, buf)
	if err == nil {
		t.Fatal("the archive is incomplete")
	}
	if _, err := os.Lstat(filepath.Join(out, "l")); !os.IsNotExist(err) {
		t.Error("the escaping link was kept")
	}
}

// On a disk that ignores case, S finds s.
func TestExtractTarSymlinkChainWithOtherCase(t *testing.T) {
	requireSymlinks(t)
	out, _, _, err := extractInto(t, buildTar(t, tarEntry{name: "s", typ: tar.TypeSymlink, link: "."}, tarEntry{name: "l", typ: tar.TypeSymlink, link: "S/S/../../sentinel.txt"}))
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(out, "l")); err == nil {
		t.Errorf("l leads out of the directory to %q", data)
	}
}

func TestExtractTarNeverWritesThroughSymlinks(t *testing.T) {
	requireSymlinks(t)
	// A link inside the tree, then a file with the same name: O_EXCL refuses.
	out, sentinel, _, err := extractInto(t, buildTar(t,
		tarEntry{name: "target.txt", body: "original"},
		tarEntry{name: "link", typ: tar.TypeSymlink, link: "target.txt"},
		tarEntry{name: "link", body: "through the link"},
	))
	if err == nil {
		t.Fatal("writing a file over an existing symlink must fail")
	}
	if data, _ := os.ReadFile(filepath.Join(out, "target.txt")); string(data) != "original" {
		t.Fatalf("symlink target was written through: %q", data)
	}
	requireSentinel(t, sentinel)

	// A directory link inside the tree, then a file below it.
	out, sentinel, _, err = extractInto(t, buildTar(t,
		tarEntry{name: "sub/", typ: tar.TypeDir},
		tarEntry{name: "dirlink", typ: tar.TypeSymlink, link: "sub"},
		tarEntry{name: "dirlink/x.txt", body: "x"},
	))
	if err == nil || !strings.Contains(err.Error(), "is a symlink") {
		t.Fatalf("err = %v, want parent-is-symlink error", err)
	}
	if _, err := os.Stat(filepath.Join(out, "sub", "x.txt")); !os.IsNotExist(err) {
		t.Fatalf("file was written through a directory symlink")
	}
	requireSentinel(t, sentinel)
}

func TestExtractTarHardLinksDevicesAndModes(t *testing.T) {
	out, sentinel, res, err := extractInto(t, buildTar(t,
		tarEntry{name: "a.txt", body: "aaa", mode: 0o4755},
		tarEntry{name: "hard", typ: tar.TypeLink, link: "a.txt"},
		tarEntry{name: "hard-escape", typ: tar.TypeLink, link: "../sentinel.txt"},
		tarEntry{name: "dev", typ: tar.TypeChar},
		tarEntry{name: "fifo", typ: tar.TypeFifo},
		tarEntry{name: "ro/", typ: tar.TypeDir, mode: 0o555},
		tarEntry{name: "ro/inside.txt", body: "in", mode: 0o444},
	))
	if err != nil {
		t.Fatalf("ExtractTar: %v", err)
	}
	requireSentinel(t, sentinel)
	if data, _ := os.ReadFile(filepath.Join(out, "hard")); string(data) != "aaa" {
		t.Errorf("hard link content = %q", data)
	}
	for _, name := range []string{"hard-escape", "dev", "fifo"} {
		if _, err := os.Lstat(filepath.Join(out, name)); !os.IsNotExist(err) {
			t.Errorf("%s should have been skipped", name)
		}
	}
	if res.Skipped != 3 || res.Files != 3 {
		t.Errorf("result = %+v", res)
	}
	if runtime.GOOS != "windows" {
		fi, _ := os.Stat(filepath.Join(out, "a.txt"))
		if fi.Mode()&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) != 0 || fi.Mode().Perm() != 0o755 {
			t.Errorf("a.txt mode = %v, want 0755 without setuid", fi.Mode())
		}
		fi, _ = os.Stat(filepath.Join(out, "ro"))
		if fi.Mode().Perm()&0o700 != 0o700 {
			t.Errorf("ro dir mode = %v, owner must keep rwx", fi.Mode())
		}
	}
}

func TestWriteTarRoundTrip(t *testing.T) {
	src := t.TempDir()
	mustWrite := func(rel, body string, mode fs.FileMode) {
		p := filepath.Join(src, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("top.txt", "top", 0o644)
	mustWrite("nested/deeper/file.bin", "\x00\x01binary", 0o600)
	mustWrite("run.sh", "#!/bin/sh\necho hi\n", 0o755)
	if err := os.Mkdir(filepath.Join(src, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	links := runtime.GOOS != "windows"
	if links {
		if err := os.Symlink("top.txt", filepath.Join(src, "link")); err != nil {
			t.Fatal(err)
		}
	}

	var buf bytes.Buffer
	wres, err := WriteTar(&buf, src, "")
	if err != nil {
		t.Fatalf("WriteTar: %v", err)
	}
	if wres.Files != 3 {
		t.Errorf("WriteTar files = %d", wres.Files)
	}
	// No ownership leaks into the archive.
	tr := tar.NewReader(bytes.NewReader(buf.Bytes()))
	for {
		hdr, err := tr.Next()
		if err != nil {
			break
		}
		if hdr.Uname != "" || hdr.Gname != "" || hdr.Uid != 0 || hdr.Gid != 0 || strings.HasPrefix(hdr.Name, "/") {
			t.Errorf("header leaks owner or path: %+v", hdr)
		}
	}

	dst := t.TempDir()
	if _, err := ExtractTar(&buf, dst); err != nil {
		t.Fatalf("ExtractTar: %v", err)
	}
	for rel, want := range map[string]string{"top.txt": "top", "nested/deeper/file.bin": "\x00\x01binary", "run.sh": "#!/bin/sh\necho hi\n"} {
		data, err := os.ReadFile(filepath.Join(dst, filepath.FromSlash(rel)))
		if err != nil || string(data) != want {
			t.Errorf("%s = %q, %v", rel, data, err)
		}
	}
	if fi, err := os.Stat(filepath.Join(dst, "empty")); err != nil || !fi.IsDir() {
		t.Errorf("empty dir missing")
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(filepath.Join(dst, "run.sh")); fi.Mode().Perm() != 0o755 {
			t.Errorf("run.sh mode = %v", fi.Mode())
		}
	}
	if links {
		if target, err := os.Readlink(filepath.Join(dst, "link")); err != nil || target != "top.txt" {
			t.Errorf("symlink = %q %v", target, err)
		}
	}

	// A single file is written under the requested name.
	buf.Reset()
	if _, err := WriteTar(&buf, filepath.Join(src, "top.txt"), "renamed.txt"); err != nil {
		t.Fatal(err)
	}
	dst = t.TempDir()
	if _, err := ExtractTar(&buf, dst); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(dst, "renamed.txt")); string(data) != "top" {
		t.Errorf("single file = %q", data)
	}
}

func TestWriteTarFollowsTheInputItself(t *testing.T) {
	requireSymlinks(t)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "real", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "real", "sub", "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink("real", link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("link", filepath.Join(dir, "link2")); err != nil {
		t.Fatal(err)
	}
	for _, local := range []string{link, link + string(filepath.Separator), filepath.Join(dir, "link2"), filepath.Join(link, "sub", "..")} {
		var buf bytes.Buffer
		res, err := WriteTar(&buf, local, "")
		if err != nil || res.Files != 1 {
			t.Errorf("WriteTar(%s) = %+v, %v; want the one file", local, res, err)
			continue
		}
		dst := t.TempDir()
		if _, err := ExtractTar(&buf, dst); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(filepath.Join(dst, "sub", "a.txt")); string(data) != "a" {
			t.Errorf("%s: sub/a.txt = %q, %v", local, data, err)
		}
	}
	// A symlink to a file already worked.
	if err := os.Symlink(filepath.Join("real", "sub", "a.txt"), filepath.Join(dir, "file")); err != nil {
		t.Fatal(err)
	}
	if res, err := WriteTar(io.Discard, filepath.Join(dir, "file"), "f"); err != nil || res.Files != 1 || res.Bytes != 1 {
		t.Errorf("link to a file = %+v, %v", res, err)
	}
}

func requireSymlinks(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Symlink("x", filepath.Join(dir, "probe")); err != nil {
		t.Skipf("symlinks not available: %v", err)
	}
}
