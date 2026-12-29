package fanout

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
)

// extractTarSlowly is ExtractTar as it was before it kept a directory open: it
// checks all parents of every entry. TestExtractTarMatchesSlowVersion holds
// ExtractTar to it.
func extractTarSlowly(r io.Reader, dest string) (res TarResult, err error) {
	root, err := os.OpenRoot(dest)
	if err != nil {
		return res, err
	}
	defer root.Close()

	var links []string
	src := &archiveReader{r: r}
	defer func() {
		if err != nil && src.ended == nil && !errors.Is(err, tar.ErrHeader) {
			err = Permanent(err)
		}
		if lerr := removeEscapingLinks(root, links, &res); err == nil {
			err = lerr
		}
	}()

	tr := tar.NewReader(src)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			if src.ended != nil {
				return res, ErrTruncated
			}
			return res, nil
		}
		if err != nil {
			return res, fmt.Errorf("read archive: %w", err)
		}
		name, err := archiveName(hdr.Name)
		if err != nil {
			return res, err
		}
		if name == "." {
			continue
		}
		if err := ensureParents(root, name); err != nil {
			return res, err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if fi, err := root.Lstat(name); err == nil {
				if !fi.IsDir() {
					return res, fmt.Errorf("archive entry %q: exists and is not a directory", hdr.Name)
				}
				continue
			}
			if err := root.Mkdir(name, dirPerm(hdr.Mode)); err != nil {
				return res, fmt.Errorf("create directory %q: %w", name, err)
			}
			res.Dirs++
		case tar.TypeReg, tar.TypeGNUSparse: // the reader maps the legacy '\x00' flag to TypeReg
			n, err := writeFileExclusive(root, name, name, filePerm(hdr.Mode), tr)
			res.Bytes += n
			if err != nil {
				return res, err
			}
			res.Files++
		case tar.TypeSymlink:
			if reason := unsafeSymlink(name, hdr.Linkname); reason != "" {
				res.skip(name, reason)
				continue
			}
			if err := root.Symlink(hdr.Linkname, name); errors.Is(err, fs.ErrExist) {
				return res, nameTaken(name)
			} else if err != nil {
				res.skip(name, fmt.Sprintf("could not create symlink: %v", err))
				continue
			}
			res.Links++
			links = append(links, name)
		case tar.TypeLink:
			target, err := archiveName(hdr.Linkname)
			if err != nil || target == "." {
				res.skip(name, "hard link target outside the output directory")
				continue
			}
			fi, err := root.Lstat(target)
			if err != nil || !fi.Mode().IsRegular() {
				res.skip(name, "hard link target is not an extracted regular file")
				continue
			}
			if err := root.Link(target, name); err != nil {
				src, oerr := root.Open(target)
				if oerr != nil {
					return res, fmt.Errorf("copy %q for hard link %q: %w", target, name, oerr)
				}
				n, werr := writeFileExclusive(root, name, name, fi.Mode().Perm(), src)
				_ = src.Close()
				res.Bytes += n
				if werr != nil {
					return res, werr
				}
			}
			res.Files++
		default:
			res.skip(name, fmt.Sprintf("unsupported entry type %q", string(hdr.Typeflag)))
		}
	}
}

// randomArchive makes an archive as tar writes it, with a share of hostile or
// colliding entries. The few names meet each other often, also as names that some
// disks don't tell apart.
func randomArchive(r *rand.Rand) []byte {
	hostile := []float64{0, 0.03, 0.2}[r.IntN(3)]
	pick := func(s ...string) string { return s[r.IntN(len(s))] }
	elems := []string{"a", "b", "c", "a", "b", "A", "\u00e9", "e\u0301", "\u00c9"}
	dirs := []string{"."}
	files := []string{"none"}
	links := []string{"none"}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	n := 5 + r.IntN(40)
	for i := range n {
		dir := dirs[len(dirs)-1]
		if r.IntN(3) == 0 {
			dir = pick(dirs...)
		}
		name := fmt.Sprintf("%s/f%d", dir, i)
		h := tar.Header{Typeflag: tar.TypeReg, Mode: int64(r.IntN(0o10000)), Format: tar.FormatPAX}
		switch k := r.IntN(20); {
		case k < 7:
			h.Typeflag = tar.TypeDir
			name = dir + "/" + pick(elems...)
			dirs = append(dirs, name)
			name += "/"
		case k < 9:
			h.Typeflag = tar.TypeSymlink
			h.Linkname = pick(".", "..", "a", "b/a", "../a", "../../b", "../../../..", "/etc", "none", "")
			links = append(links, name)
		case k < 10:
			h.Typeflag = tar.TypeLink
			h.Linkname = pick(pick(files...), "a", "../a")
		case k < 11:
			h.Typeflag = tar.TypeFifo
		}
		if r.Float64() < hostile {
			switch r.IntN(8) {
			case 0: // where a directory, file or link may be already
				name = dir + "/" + pick(elems...)
			case 1: // below something that isn't a directory, or not there yet
				name = strings.TrimSuffix(name, "/") + "/x/y"
			case 2:
				name = pick(pick(files...), pick(links...)) + "/x"
			case 3:
				name = pick("../x", "/abs", "a/../../x", "a/..", dir+"/../x")
			case 4:
				name = dir + "/" + pick(`a\b`, `..\x`, `a\..\..\x`, "a.", "a ", "nul", "a:b", "a?")
			case 5: // a link in the place of a directory
				h.Typeflag, h.Linkname = tar.TypeSymlink, pick(".", "b", "../b")
				name = pick(dirs...)
			case 6:
				name = pick(links...) + "/" + pick(elems...) + "/x"
			case 7:
				name = dir + "/" + strings.Repeat("n", 300)
			}
		}
		h.Name = name
		body := ""
		if h.Typeflag == tar.TypeReg && !strings.HasSuffix(name, "/") {
			body = strings.Repeat("x", r.IntN(1500))
			h.Size = int64(len(body))
			files = append(files, name)
		}
		if tw.WriteHeader(&h) == nil {
			_, _ = tw.Write([]byte(body))
		}
	}
	_ = tw.Close()
	data := buf.Bytes()
	if r.IntN(5) == 0 {
		data = data[:r.IntN(len(data))]
	}
	return data
}

// seedDest puts things in the way that an archive can't bring along: links that
// lead outside, and directories whose mode forbids writing.
func seedDest(t *testing.T, r *rand.Rand, dest string) {
	t.Helper()
	if r.IntN(3) != 0 {
		return
	}
	for _, name := range []string{"a", "a/b", "b", "c", "a/c"} {
		p := filepath.Join(dest, filepath.FromSlash(name))
		if fi, err := os.Lstat(filepath.Dir(p)); err != nil || !fi.IsDir() {
			continue
		}
		switch r.IntN(6) {
		case 0:
			_ = os.WriteFile(p, []byte("old"), 0o644)
		case 1:
			_ = os.Symlink(filepath.Dir(dest), p)
		case 2, 3:
			_ = os.Mkdir(p, 0o755)
		}
	}
	for _, name := range []string{"b", "c", "a/b"} {
		p := filepath.Join(dest, filepath.FromSlash(name))
		if fi, err := os.Lstat(p); err == nil && fi.IsDir() && r.IntN(2) == 0 {
			if err := os.Chmod(p, []fs.FileMode{0, 0o300, 0o500}[r.IntN(3)]); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// listTree describes everything below dir, and makes it removable.
func listTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	var walk func(rel string)
	walk = func(rel string) {
		p := filepath.Join(dir, rel)
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		what := fi.Mode().String()
		switch {
		case fi.IsDir():
			_ = os.Chmod(p, 0o700)
			entries, err := os.ReadDir(p)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				walk(filepath.Join(rel, e.Name()))
			}
		case fi.Mode()&fs.ModeSymlink != 0:
			target, _ := os.Readlink(p)
			what += " -> " + strings.ReplaceAll(target, filepath.Dir(dir), "OUTSIDE")
		case fi.Mode().IsRegular():
			_ = os.Chmod(p, 0o600)
			data, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			what += " " + string(data)
		}
		tree[rel] = what
	}
	walk(".")
	return tree
}

func TestExtractTarMatchesSlowVersion(t *testing.T) {
	const groups, archives = 4, 150
	var ends [groups]map[string]int
	t.Run("archives", func(t *testing.T) {
		for g := range groups {
			ends[g] = map[string]int{}
			t.Run(fmt.Sprint(g), func(t *testing.T) {
				t.Parallel()
				for i := range archives {
					seed := uint64(g*archives + i)
					data := randomArchive(rand.New(rand.NewPCG(seed, 1)))
					type outcome struct {
						Res       TarResult
						Err       string
						Permanent bool
						Truncated bool
						Tree      map[string]string
					}
					var got [2]outcome
					for k, extract := range []func(io.Reader, string) (TarResult, error){extractTarSlowly, ExtractTar} {
						dest := filepath.Join(t.TempDir(), "out")
						if err := os.Mkdir(dest, 0o755); err != nil {
							t.Fatal(err)
						}
						seedDest(t, rand.New(rand.NewPCG(seed, 2)), dest)
						res, err := extract(bytes.NewReader(data), dest)
						o := outcome{Res: res, Permanent: IsPermanent(err), Truncated: errors.Is(err, ErrTruncated)}
						if err != nil {
							o.Err = strings.ReplaceAll(err.Error(), dest, "DEST")
						}
						o.Tree = listTree(t, dest)
						if around, _ := os.ReadDir(filepath.Dir(dest)); len(around) != 1 {
							t.Fatalf("seed %d: something was written next to the destination: %v", seed, around)
						}
						got[k] = o
					}
					if !reflect.DeepEqual(got[0], got[1]) {
						t.Fatalf("seed %d:\nslow: %+v\nfast: %+v", seed, got[0], got[1])
					}
					for _, end := range []string{"is a symlink", "is not a directory", "upper and lower case", "permission denied", "unsafe archive entry", "incomplete"} {
						if strings.Contains(got[0].Err, end) {
							ends[g][end]++
						}
					}
					if got[0].Err == "" {
						ends[g]["complete"]++
					}
				}
			})
		}
	})
	// The comparison is worth something only if the archives reach these cases.
	total := map[string]int{}
	for _, m := range ends {
		for k, n := range m {
			total[k] += n
		}
	}
	t.Logf("endings: %v", total)
	for _, end := range []string{"complete", "is not a directory", "unsafe archive entry", "incomplete"} {
		if total[end] == 0 {
			t.Errorf("no archive ended with %q", end)
		}
	}
	if runtime.GOOS != "windows" && total["is a symlink"] == 0 {
		t.Error("no archive went through a symlink")
	}
}

// between runs f when the reader gets to it, which is when everything before it
// has been extracted.
type between func()

func (f between) Read([]byte) (int, error) { f(); return 0, io.EOF }

// Another process replaces directories while they are being filled.
func TestExtractTarDirectorySwappedMeanwhile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("moves directories that are open")
	}
	file := func(names ...string) []byte {
		var entries []tarEntry
		for _, n := range names {
			entries = append(entries, tarEntry{name: n, body: "x"})
		}
		b := buildTar(t, entries...).Bytes()
		return b[:len(b)-1024] // no end marker
	}
	for name, tc := range map[string]struct {
		swap  func(out, outside string) error
		after []string // files that come after the swap; a/b is open during it
		want  string
	}{
		"link to outside": {func(out, outside string) error {
			return errors.Join(os.Rename(out+"/a/b", out+"/moved"), os.Symlink(outside, out+"/a/b"))
		}, []string{"a/b/3"}, "moved or replaced"},
		"link inside": {func(out, _ string) error {
			return errors.Join(os.Rename(out+"/a/b", out+"/moved"), os.Symlink("../moved", out+"/a/b"))
		}, []string{"a/b/3", "c/1"}, "moved or replaced"},
		"parent is a link": {func(out, outside string) error {
			return errors.Join(os.Rename(out+"/a", out+"/moved"), os.Symlink("moved", out+"/a"))
		}, []string{"a/b/3"}, "moved or replaced"},
		"moved away": {func(out, outside string) error {
			return os.Rename(out+"/a/b", outside+"/b")
		}, []string{"a/b/3"}, "moved or replaced"},
		"another in its place": {func(out, outside string) error {
			return errors.Join(os.Rename(out+"/a/b", outside+"/b"), os.Mkdir(out+"/a/b", 0o755))
		}, []string{"a/b/3", "a/b/4"}, "moved or replaced"},
		"deleted": {func(out, _ string) error {
			return os.RemoveAll(out + "/a")
		}, []string{"a/b/3"}, ""}, // exFAT still creates files in it, others refuse
		"not the open one": {func(out, _ string) error {
			return errors.Join(os.Mkdir(out+"/moved", 0o755), os.Symlink("moved", out+"/c"))
		}, []string{"a/b/3", "c/1"}, `parent "c" is a symlink`},
	} {
		t.Run(name, func(t *testing.T) {
			tmp := t.TempDir()
			out, outside := filepath.Join(tmp, "out"), filepath.Join(tmp, "outside")
			if err := errors.Join(os.Mkdir(out, 0o755), os.Mkdir(outside, 0o755)); err != nil {
				t.Fatal(err)
			}
			_, err := ExtractTar(io.MultiReader(
				bytes.NewReader(file("a/b/0", "a/b/1", "a/b/2")),
				between(func() {
					if err := tc.swap(out, outside); err != nil {
						t.Error(err)
					}
				}),
				bytes.NewReader(file(tc.after...)),
				bytes.NewReader(make([]byte, 1024)),
			), out)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !IsPermanent(err) {
				t.Errorf("err = %v; want a permanent one with %q", err, tc.want)
			}
			if _, err := os.Lstat(filepath.Join(outside, "3")); err == nil {
				t.Error("a file was written through the link")
			}
		})
	}
}

func openFiles(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Skipf("can't count open files: %v", err)
	}
	return len(entries)
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestExtractTarKeepsFewFilesOpen(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("can't count open files")
	}
	// Otherwise the garbage collector closes what was forgotten.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	before := openFiles(t)

	var entries []tarEntry
	for i := range 200 {
		entries = append(entries, tarEntry{name: fmt.Sprintf("a/b/d%d/f%d", i%50, i), body: "x"})
	}
	src := buildTar(t, entries...)
	most := 0
	if _, err := ExtractTar(readerFunc(func(p []byte) (int, error) {
		most = max(most, openFiles(t))
		return src.Read(p)
	}), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if most > before+3 {
		t.Errorf("%d files open during an extraction, %d before it", most, before)
	}

	full := buildTar(t, tarEntry{name: "a/b/1", body: "x"}, tarEntry{name: "a/b/2", body: "x"}, tarEntry{name: "a/b/3", body: "x"}).Bytes()
	for name, data := range map[string][]byte{
		"cut in a file":       full[:len(full)-1024-512],
		"cut between entries": full[:len(full)-1024],
		"name taken":          buildTar(t, tarEntry{name: "a/b/1"}, tarEntry{name: "a/b/2"}, tarEntry{name: "a/b/2"}).Bytes(),
		"unsafe name":         buildTar(t, tarEntry{name: "a/b/1"}, tarEntry{name: "a/b/2"}, tarEntry{name: "../x"}).Bytes(),
		"file as a parent":    buildTar(t, tarEntry{name: "a/b/1"}, tarEntry{name: "a/b/2"}, tarEntry{name: "a/b/2/x/y"}).Bytes(),
	} {
		if _, err := ExtractTar(bytes.NewReader(data), t.TempDir()); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if after := openFiles(t); after != before {
		t.Errorf("%d files open after the extractions, %d before", after, before)
	}
}

// Every step through a path allocates, so allocations show how many there are.
func TestExtractTarWorkDoesNotGrowWithDepth(t *testing.T) {
	const files = 200
	allocs := func(depth int) float64 {
		dir := strings.TrimSuffix(strings.Repeat("d/", depth), "/")
		var entries []tarEntry
		for i := 1; i <= depth; i++ {
			entries = append(entries, tarEntry{name: strings.Repeat("d/", i), typ: tar.TypeDir, mode: 0o755})
		}
		for i := range files {
			entries = append(entries, tarEntry{name: path.Join(dir, fmt.Sprint(i)), body: "x"})
		}
		data := buildTar(t, entries...).Bytes()
		return testing.AllocsPerRun(1, func() {
			dest, err := os.MkdirTemp(t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			if res, err := ExtractTar(bytes.NewReader(data), dest); err != nil || res.Files != files {
				t.Fatalf("%+v, %v", res, err)
			}
		}) / files
	}
	shallow, deep := allocs(1), allocs(20)
	t.Logf("allocations per file: %.0f at depth 1, %.0f at depth 20", shallow, deep)
	if deep > 3*shallow {
		t.Errorf("%.0f allocations per file at depth 20, %.0f at depth 1", deep, shallow)
	}
}
