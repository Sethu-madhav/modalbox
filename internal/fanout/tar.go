package fanout

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// maxSkippedNotes bounds how many skipped-entry notes ExtractTar and WriteTar
// keep (the count is always exact).
const maxSkippedNotes = 20

// TarResult summarizes an extraction or an archive build.
type TarResult struct {
	Files   int
	Dirs    int
	Links   int
	Bytes   int64
	Skipped int
	// Notes explains the first skipped entries ("name: reason").
	Notes []string
}

func (r *TarResult) skip(name, reason string) {
	r.Skipped++
	if len(r.Notes) < maxSkippedNotes {
		r.Notes = append(r.Notes, name+": "+reason)
	}
}

// ErrTruncated is returned by ExtractTar for an archive that stops without the
// end marker every tar writes last.
var ErrTruncated = errors.New("the archive is incomplete: it stops before its end marker")

// archiveReader remembers whether its source has ended. tar.Reader reports a
// source that ends between two entries with the same io.EOF as the end marker,
// but reads up to the end of the source only in the first case.
type archiveReader struct {
	r     io.Reader
	ended error // what the source ended with, usually io.EOF
}

func (a *archiveReader) Read(p []byte) (int, error) {
	if a.ended != nil {
		return 0, a.ended
	}
	n, err := a.r.Read(p)
	if n > 0 && err != nil {
		// Not seen as the end until the next Read, which comes only if the
		// tar reader wants more.
		a.r = eofReader{err}
		err = nil
	}
	a.ended = err
	return n, err
}

type eofReader struct{ err error }

func (e eofReader) Read([]byte) (int, error) { return 0, e.err }

// ExtractTar unpacks a tar stream into the existing directory dest without
// ever writing outside it:
//
//   - entry names that are absolute, contain "..", or are not local paths on
//     this OS (filepath.IsLocal, which on Windows also treats backslashes as
//     separators and rejects reserved names) abort the extraction: a
//     well-formed archive of one directory never has them;
//   - nothing is written through a symlink: every parent directory is checked
//     with Lstat and must be a real directory (openParent does this once for
//     entries that follow each other in one directory), and files are created
//     with O_EXCL, so an existing name (including a symlink) is an error;
//   - symlinks are recreated only if their target is relative and stays inside
//     dest, also when followed through the other links in the archive;
//     hard links only if they point at a regular file already extracted;
//     other links, devices, and FIFOs are skipped and reported in
//     the result;
//   - setuid, setgid, and sticky bits are dropped, and the owner can always
//     read and write what was extracted.
//
// All writes go through an os.Root on dest as a second line of defence.
//
// The extraction succeeds only if the archive is complete, which its end marker
// shows: a stream that breaks between two entries is ErrTruncated. Errors that
// come from this machine or from what is in the archive, not from the stream,
// are Permanent.
func ExtractTar(r io.Reader, dest string) (res TarResult, err error) {
	root, err := os.OpenRoot(dest)
	if err != nil {
		return res, err
	}
	defer root.Close()

	// Where a link leads depends on links that may come later, so they are
	// checked again at the end, also of an extraction that fails: the caller may
	// keep what has arrived.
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

	parent := openParent{root: root}
	defer parent.close() // before the links are checked, and before the caller renames dest

	tr := tar.NewReader(src)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			if src.ended != nil {
				return res, ErrTruncated
			}
			return res, parent.leave()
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
		// Links name a second path, below root, so they don't use the open parent.
		dir, base := root, name
		switch hdr.Typeflag {
		case tar.TypeDir, tar.TypeReg, tar.TypeGNUSparse:
			dir, base, err = parent.of(name)
		default:
			err = ensureParents(root, name)
		}
		if err != nil {
			return res, err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if fi, err := dir.Lstat(base); err == nil {
				if !fi.IsDir() {
					return res, fmt.Errorf("archive entry %q: exists and is not a directory", hdr.Name)
				}
				continue
			}
			if err := dir.Mkdir(base, dirPerm(hdr.Mode)); err != nil {
				return res, fmt.Errorf("create directory %q: %w", name, withPath(err, name))
			}
			res.Dirs++
		case tar.TypeReg, tar.TypeGNUSparse: // the reader maps the legacy '\x00' flag to TypeReg
			n, err := writeFileExclusive(dir, base, name, filePerm(hdr.Mode), tr)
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

// archiveName validates and cleans a tar entry name (slash-separated).
func archiveName(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("archive entry with an empty name")
	}
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("unsafe archive entry %q: NUL in name", raw)
	}
	if strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("unsafe archive entry %q: absolute path", raw)
	}
	for _, part := range strings.Split(raw, "/") {
		if part == ".." {
			return "", fmt.Errorf("unsafe archive entry %q: contains ..", raw)
		}
	}
	name := path.Clean(raw)
	if name == "." {
		return ".", nil
	}
	if !filepath.IsLocal(filepath.FromSlash(name)) {
		return "", fmt.Errorf("unsafe archive entry %q: not a local path on %s", raw, runtime.GOOS)
	}
	return name, nil
}

// ensureParents creates the missing parent directories of name inside root,
// refusing to go through anything that is not a real directory.
func ensureParents(root *os.Root, name string) error {
	dir := path.Dir(name)
	if dir == "." {
		return nil
	}
	parts := strings.Split(dir, "/")
	for i := range parts {
		p := strings.Join(parts[:i+1], "/")
		fi, err := root.Lstat(p)
		switch {
		case err == nil && fi.Mode()&fs.ModeSymlink != 0:
			return fmt.Errorf("unsafe archive entry %q: parent %q is a symlink", name, p)
		case err == nil && !fi.IsDir():
			return fmt.Errorf("unsafe archive entry %q: parent %q is not a directory", name, p)
		case err == nil:
		case errors.Is(err, fs.ErrNotExist):
			if err := root.Mkdir(p, 0o755); err != nil {
				return fmt.Errorf("create directory %q: %w", p, err)
			}
		default:
			return err
		}
	}
	return nil
}

// openParent keeps the directory of the last entry open. The entries of a
// directory follow each other in an archive, and going through its whole path for
// each of them takes longer than writing a small file. Only one directory is
// open, and no other is remembered: each change of directory checks all parents.
//
// Nothing in an archive can replace a directory that was extracted, but another
// process can. What goes through sub then still lands in the directory that was
// checked, never behind a symlink, but perhaps no longer below root. So leave
// looks for it under its name.
type openParent struct {
	root *os.Root
	dir  string   // path of sub below root
	sub  *os.Root // nil if none is open
	// unchecked is the last name used in sub since its parents were checked.
	unchecked string
}

// of returns the directory in which to create name, and the name to use there.
// The parents of name exist afterwards and are real directories.
func (p *openParent) of(name string) (*os.Root, string, error) {
	dir, base := path.Dir(name), path.Base(name)
	// Windows also splits names at a backslash.
	if dir == "." || strings.Contains(name, `\`) {
		return p.root, name, ensureParents(p.root, name)
	}
	if p.sub != nil && p.dir == dir {
		p.unchecked = base
		return p.sub, base, nil
	}
	if err := p.leave(); err != nil {
		return nil, "", err
	}
	if p.sub = openRealDir(p.root, dir); p.sub == nil {
		// Missing, refused or not to be opened. This creates it or says why not.
		return p.root, name, ensureParents(p.root, name)
	}
	p.dir = dir
	return p.sub, base, nil
}

// leave closes the open directory. It is an error if the last entry isn't
// found under its name.
func (p *openParent) leave() error {
	last := p.unchecked
	p.close()
	if last == "" {
		return nil
	}
	if dir := openRealDir(p.root, p.dir); dir != nil {
		_, err := dir.Lstat(last)
		_ = dir.Close()
		if err == nil {
			return nil
		}
	}
	return fmt.Errorf("directory %q was moved or replaced while files were written to it", p.dir)
}

func (p *openParent) close() {
	if p.sub != nil {
		_ = p.sub.Close()
	}
	p.sub, p.unchecked = nil, ""
}

// openRealDir opens dir below root, one path element at a time. It returns nil if
// one of them is not a real directory or can't be opened.
func openRealDir(root *os.Root, dir string) *os.Root {
	at := root
	for elem := range strings.SplitSeq(dir, "/") {
		var next *os.Root
		if fi, err := at.Lstat(elem); err == nil && fi.IsDir() {
			next, _ = at.OpenRoot(elem)
		}
		if at != root {
			_ = at.Close()
		}
		if next == nil {
			return nil
		}
		at = next
	}
	return at
}

// withPath makes err, from an operation in an open parent, name the whole path.
func withPath(err error, name string) error {
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		pe.Path = name
	}
	return err
}

// nameTaken is the error for an entry whose name exists already. tar archives a
// file once, so this is nearly always the disk's doing.
func nameTaken(name string) error {
	return fmt.Errorf("create %q: %w; this disk may not tell apart names that differ only in upper and lower case", name, fs.ErrExist)
}

// writeFileExclusive creates base in dir. Errors call it name.
func writeFileExclusive(dir *os.Root, base, name string, perm fs.FileMode, src io.Reader) (int64, error) {
	f, err := dir.OpenFile(base, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if errors.Is(err, fs.ErrExist) {
		return 0, nameTaken(name)
	}
	if err != nil {
		return 0, fmt.Errorf("create %q: %w", name, withPath(err, name))
	}
	n, err := io.Copy(f, src)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return n, fmt.Errorf("write %q: %w", name, err)
	}
	return n, nil
}

// unsafeSymlink returns why a symlink at name pointing at target must not be
// created, or "". It looks only at the text; removeEscapingLinks does the rest.
func unsafeSymlink(name, target string) string {
	switch {
	case target == "":
		return "symlink with an empty target"
	case strings.HasPrefix(target, "/") || filepath.IsAbs(target) || filepath.VolumeName(target) != "":
		return fmt.Sprintf("absolute symlink target %q", target)
	case strings.ContainsRune(target, '\\') || strings.ContainsRune(target, 0):
		return fmt.Sprintf("symlink target %q contains a backslash or NUL", target)
	}
	resolved := path.Join(path.Dir(name), target)
	if resolved == "." {
		return ""
	}
	if strings.HasPrefix(resolved, "../") || resolved == ".." || !filepath.IsLocal(filepath.FromSlash(resolved)) {
		return fmt.Sprintf("symlink target %q points outside the output directory", target)
	}
	return ""
}

// maxLinkHops bounds how many symlinks escapes follows. Operating systems give
// up earlier (Linux after 40, macOS after 32).
const maxLinkHops = 255

// removeEscapingLinks deletes those of the extracted links that lead out of
// root when followed.
func removeEscapingLinks(root *os.Root, links []string, res *TarResult) error {
	var bad []string
	for _, name := range links {
		out, err := escapes(root, name)
		if err != nil {
			return fmt.Errorf("check symlink %q: %w", name, err)
		}
		if out {
			bad = append(bad, name)
		}
	}
	// Only now, so that every link was judged with all of them in place. One that
	// stays inside passes through none that does not, so it is still fine.
	for _, name := range bad {
		if err := root.Remove(name); err != nil {
			return fmt.Errorf("remove unsafe symlink %q: %w", name, err)
		}
		res.Links--
		res.skip(name, "symlink leads outside the output directory through other symlinks")
	}
	return nil
}

// escapes follows the symlink name the way an operating system does, one path
// element at a time, and reports whether that ever leaves root. It asks the disk
// about each element instead of using the names in the archive, because on some
// disks "S" also finds "s". Elements that cannot be found count as directories, and
// a chain that does not end counts as escaping.
func escapes(root *os.Root, name string) (bool, error) {
	var at []string // where we are, below root and free of symlinks
	todo := strings.Split(name, "/")
	for hops := 0; len(todo) > 0; {
		elem := todo[0]
		todo = todo[1:]
		switch elem {
		case "", ".":
			continue
		case "..":
			if len(at) == 0 {
				return true, nil
			}
			at = at[:len(at)-1]
			continue
		}
		at = append(at, elem)
		p := strings.Join(at, "/")
		fi, err := root.Lstat(p)
		if err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			continue // not there, below a file, or a name this system refuses
		}
		if hops++; hops > maxLinkHops {
			return true, nil
		}
		target, err := root.Readlink(p)
		if err != nil {
			return false, err
		}
		target = filepath.ToSlash(target)
		if strings.HasPrefix(target, "/") || filepath.VolumeName(target) != "" {
			return true, nil
		}
		at = at[:len(at)-1]
		todo = append(strings.Split(target, "/"), todo...)
	}
	return false, nil
}

func filePerm(mode int64) fs.FileMode { return fs.FileMode(mode)&0o777 | 0o600 }
func dirPerm(mode int64) fs.FileMode  { return fs.FileMode(mode)&0o777 | 0o700 }

// WriteTar writes local (a file or a directory) as a tar stream for
// `tar -x -C <dir>` on the remote side. A directory's contents are written
// relative to it (the directory itself becomes <dir>); a file is written as a
// single entry named fileName. If local itself is a symlink, what it points at
// is sent. Symlinks inside a directory are kept as
// symlinks, never followed; other special files are skipped and reported.
// Ownership is not recorded, and permission bits are kept except setuid,
// setgid, and sticky (on Windows, 0644 files and 0755 directories).
func WriteTar(w io.Writer, local, fileName string) (TarResult, error) {
	var res TarResult
	tw := tar.NewWriter(w)
	fi, err := os.Stat(local)
	if err != nil {
		return res, err
	}
	switch {
	case fi.Mode().IsRegular():
		if fileName == "" || strings.Contains(fileName, "/") {
			return res, fmt.Errorf("invalid archive file name %q", fileName)
		}
		if err := addTarEntry(tw, local, fileName, fi, &res); err != nil {
			return res, err
		}
	case fi.IsDir():
		// With a separator at the end a symlink to a directory is walked too;
		// WalkDir would otherwise see only the link.
		top := local
		if !os.IsPathSeparator(top[len(top)-1]) {
			top += string(filepath.Separator)
		}
		err := filepath.WalkDir(top, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if p == top {
				return nil
			}
			rel, err := filepath.Rel(local, p)
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			return addTarEntry(tw, p, filepath.ToSlash(rel), info, &res)
		})
		if err != nil {
			return res, err
		}
	default:
		return res, fmt.Errorf("%s is neither a regular file nor a directory", local)
	}
	return res, tw.Close()
}

func addTarEntry(tw *tar.Writer, p, name string, info fs.FileInfo, res *TarResult) error {
	mode := info.Mode()
	link := ""
	switch {
	case mode.IsRegular(), mode.IsDir():
	case mode&fs.ModeSymlink != 0:
		target, err := os.Readlink(p)
		if err != nil {
			return err
		}
		link = filepath.ToSlash(target)
	default:
		res.skip(name, "not a regular file, directory, or symlink")
		return nil
	}
	hdr, err := tar.FileInfoHeader(info, link)
	if err != nil {
		return err
	}
	hdr.Name = name
	if mode.IsDir() {
		hdr.Name += "/"
	}
	hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname = 0, 0, "", ""
	hdr.AccessTime, hdr.ChangeTime = time.Time{}, time.Time{}
	hdr.PAXRecords = nil
	hdr.Mode &= 0o777
	if runtime.GOOS == "windows" {
		if mode.IsDir() {
			hdr.Mode = 0o755
		} else {
			hdr.Mode = 0o644
		}
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	switch {
	case mode.IsDir():
		res.Dirs++
	case link != "":
		res.Links++
	default:
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		n, err := io.Copy(tw, f)
		_ = f.Close()
		res.Bytes += n
		if err != nil {
			return fmt.Errorf("read %s: %w", p, err)
		}
		res.Files++
	}
	return nil
}
