package shell

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const copySize = 32 * 1024

// flags takes the options off args. Each letter must be in allowed.
func flags(args []string, allowed string) (map[rune]bool, []string, error) {
	set := map[rune]bool{}
	for len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' {
		a := args[0]
		args = args[1:]
		if a == "--" {
			break
		}
		for _, r := range a[1:] {
			if !strings.ContainsRune(allowed, r) {
				return nil, nil, fmt.Errorf("unknown option -%c", r)
			}
			set[r] = true
		}
	}
	return set, args, nil
}

func needArgs(args []string, n int) error {
	if len(args) < n {
		return errors.New("not enough arguments (see help)")
	}
	return nil
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// readDir returns the sorted names in a directory. /tmp is a mount of the fs
// shepherd with no entry in the root directory, so it is added there.
func readDir(dir string) ([]string, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, describe(err)
	}
	defer f.Close()
	all, err := f.Readdirnames(-1)
	if err != nil {
		return nil, describe(err)
	}
	names := all[:0]
	tmp := false
	for _, n := range all {
		if n != "." && n != ".." {
			names = append(names, n)
			tmp = tmp || n == "tmp"
		}
	}
	if dir == "/" && !tmp && exists("/tmp") {
		names = append(names, "tmp")
	}
	sort.Strings(names)
	return names, nil
}

// each runs fn for every argument. An error does not stop the others; all but
// the last are printed here.
func (s *Shell) each(args []string, fn func(arg string) error) error {
	var last error
	for _, a := range args {
		if s.intr.Load() {
			return errInterrupted
		}
		err := fn(a)
		if err == errInterrupted || err == errQuit {
			return err
		}
		if err != nil {
			if last != nil {
				fmt.Fprintf(s.screen, "%s\n", clean(last.Error()))
			}
			last = err
		}
	}
	return last
}

func (s *Shell) help(args []string) error {
	for _, n := range commandNames() {
		c := commands[n]
		fmt.Fprintf(s.screen, "%-20s %s\n", c.usage, c.help)
	}
	fmt.Fprint(s.screen, `
A line is a command and its arguments, with spaces between them.
Tab completes a name, the up arrow recalls a line, Ctrl-C stops a command.
`)
	return nil
}

func (s *Shell) clear([]string) error {
	_, err := fmt.Fprint(s.screen, "\x1b[2J\x1b[H")
	return err
}

func (s *Shell) pwd([]string) error {
	_, err := fmt.Fprintln(s.screen, clean(s.cwd))
	return err
}

func (s *Shell) echo(args []string) error {
	_, err := fmt.Fprintln(s.screen, strings.Join(args, " "))
	return err
}

func (s *Shell) cd(args []string) error {
	if len(args) > 1 {
		return errors.New("too many arguments")
	}
	dir := "/tmp"
	if len(args) == 1 {
		dir = s.abs(args[0])
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return describe(err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s: %w", dir, syscall.ENOTDIR)
	}
	s.cwd = dir
	return nil
}

func (s *Shell) ls(args []string) error {
	opt, args, err := flags(args, "al1")
	if err != nil {
		return err
	}
	if len(args) == 0 {
		args = []string{"."}
	}
	var files, dirs []string
	err = s.each(args, func(a string) error {
		fi, err := os.Lstat(s.abs(a))
		if err != nil {
			return describe(err)
		}
		if fi.IsDir() {
			dirs = append(dirs, a)
		} else {
			files = append(files, a)
		}
		return nil
	})
	if err == errInterrupted {
		return err
	}
	if e := s.list("", files, opt['l'], opt['1']); e != nil {
		return e
	}
	dirErr := s.each(dirs, func(d string) error {
		names, err := readDir(s.abs(d))
		if err != nil {
			return err
		}
		if !opt['a'] {
			shown := names[:0]
			for _, n := range names {
				if !strings.HasPrefix(n, ".") {
					shown = append(shown, n)
				}
			}
			names = shown
		}
		if len(args) > 1 {
			fmt.Fprintf(s.screen, "%s:\n", clean(d))
		}
		return s.list(s.abs(d), names, opt['l'], opt['1'])
	})
	if dirErr == nil {
		return err
	}
	if err != nil {
		fmt.Fprintf(s.screen, "%s\n", clean(err.Error()))
	}
	return dirErr
}

// list prints names, which are relative to dir, or to the current directory
// if dir is empty.
func (s *Shell) list(dir string, names []string, long, single bool) error {
	type entry struct {
		name string
		fi   os.FileInfo
	}
	entries := make([]entry, 0, len(names))
	width := 0
	for _, n := range names {
		if s.intr.Load() {
			return errInterrupted
		}
		p := s.abs(n)
		if dir != "" {
			p = path.Join(dir, n)
		}
		fi, err := os.Lstat(p)
		if err != nil {
			fmt.Fprintf(s.screen, "ls: %s\n", clean(describe(err).Error()))
			continue
		}
		shown := clean(n)
		if fi.IsDir() {
			shown += "/"
		}
		entries = append(entries, entry{shown, fi})
		width = max(width, utf8.RuneCountInString(shown)+2)
	}
	if long {
		for _, e := range entries {
			if _, err := fmt.Fprintf(s.screen, "%s %10d  %s  %s\n", e.fi.Mode(), e.fi.Size(),
				e.fi.ModTime().Format("2006-01-02 15:04"), e.name); err != nil {
				return err
			}
		}
		return nil
	}
	perRow := max(1, cols/max(width, 1))
	if single {
		perRow = 1
	}
	rows := (len(entries) + perRow - 1) / perRow
	for r := 0; r < rows; r++ {
		var b strings.Builder
		for i := r; i < len(entries); i += rows {
			b.WriteString(entries[i].name)
			if i+rows < len(entries) {
				b.WriteString(strings.Repeat(" ", width-utf8.RuneCountInString(entries[i].name)))
			}
		}
		if _, err := fmt.Fprintln(s.screen, b.String()); err != nil {
			return err
		}
	}
	return nil
}

func (s *Shell) cat(args []string) error {
	if err := needArgs(args, 1); err != nil {
		return err
	}
	return s.each(args, func(a string) error {
		f, err := s.openFile(a)
		if err != nil {
			return err
		}
		defer f.Close()
		return s.copyData(s.screen, f)
	})
}

// openFile opens a file for reading and refuses a directory.
func (s *Shell) openFile(name string) (*os.File, error) {
	p := s.abs(name)
	if isDir(p) {
		return nil, fmt.Errorf("%s: %w", p, syscall.EISDIR)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, describe(err)
	}
	return f, nil
}

func (s *Shell) copyData(w io.Writer, r io.Reader) error {
	buf := make([]byte, copySize)
	if w == s.screen {
		buf = buf[:1024] // so that Ctrl-C acts soon
	}
	for {
		if s.intr.Load() {
			return errInterrupted
		}
		n, err := r.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return describe(werr)
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return describe(err)
		}
	}
}

func (s *Shell) more(args []string) error {
	if err := needArgs(args, 1); err != nil {
		return err
	}
	rows := 0
	return s.each(args, func(a string) error {
		f, err := s.openFile(a)
		if err != nil {
			return err
		}
		defer f.Close()
		r := bufio.NewReaderSize(f, copySize)
		for {
			row, err := readRow(r)
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return describe(err)
			}
			if rows == pageRows {
				if rows, err = s.morePrompt(); err != nil {
					return err
				}
			}
			fmt.Fprintf(s.screen, "%s\n", row)
			rows++
		}
	})
}

// readRow reads as much of a line as fits in one row of the screen.
func readRow(r *bufio.Reader) (string, error) {
	var row []rune
	for {
		c, _, err := r.ReadRune()
		if err != nil {
			if err == io.EOF && len(row) > 0 {
				return string(row), nil
			}
			return "", err
		}
		switch {
		case c == '\n':
			return string(row), nil
		case c == '\r':
			continue
		case c == '\t':
			for {
				row = append(row, ' ')
				if len(row)%8 == 0 {
					break
				}
			}
		case c < 0x20 || c >= 0x7F && c < 0xA0:
			row = append(row, '?')
		default:
			row = append(row, c)
		}
		if len(row) >= cols-1 {
			// One column short: a full row would leave the wrap pending.
			if next, _, err := r.ReadRune(); err == nil && next != '\n' {
				r.UnreadRune()
			}
			return string(row), nil
		}
	}
}

// morePrompt waits for a key. It returns the rows already used of the next
// page: none after a space, all but one after Return.
func (s *Shell) morePrompt() (int, error) {
	fmt.Fprint(s.screen, "\x1b[7m--More-- (space: page, Return: line, q: quit)\x1b[m")
	defer fmt.Fprint(s.screen, "\r\x1b[K")
	for {
		b, ok := <-s.in
		switch {
		case !ok || b == 'q' || b == 'Q':
			return 0, errQuit
		case b == keyIntr:
			return 0, errInterrupted
		case b == ' ':
			return 0, nil
		case b == '\r':
			return pageRows - 1, nil
		}
	}
}

func (s *Shell) mkdir(args []string) error {
	opt, args, err := flags(args, "p")
	if err == nil {
		err = needArgs(args, 1)
	}
	if err != nil {
		return err
	}
	return s.each(args, func(a string) error {
		if opt['p'] {
			err = os.MkdirAll(s.abs(a), 0o755)
		} else {
			err = os.Mkdir(s.abs(a), 0o755)
		}
		return describe(err)
	})
}

func (s *Shell) rmdir(args []string) error {
	if err := needArgs(args, 1); err != nil {
		return err
	}
	return s.each(args, func(a string) error {
		p := s.abs(a)
		fi, err := os.Lstat(p)
		if err != nil {
			return describe(err)
		}
		if !fi.IsDir() {
			return fmt.Errorf("%s: %w", p, syscall.ENOTDIR)
		}
		if err := s.mayRemove(p); err != nil {
			return err
		}
		return describe(os.Remove(p))
	})
}

func (s *Shell) touch(args []string) error {
	if err := needArgs(args, 1); err != nil {
		return err
	}
	return s.each(args, func(a string) error {
		p := s.abs(a)
		if exists(p) {
			now := time.Now()
			return describe(os.Chtimes(p, now, now))
		}
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE, 0o644)
		if err != nil {
			return describe(err)
		}
		return describe(f.Close())
	})
}

// inside reports whether p is dir or below it. Both are clean.
func inside(p, dir string) bool {
	return p == dir || dir == "/" || strings.HasPrefix(p, dir+"/")
}

// mayRemove refuses paths whose removal would leave the shell nowhere.
func (s *Shell) mayRemove(p string) error {
	if p == "/" || p == "/tmp" {
		return fmt.Errorf("%s: will not remove this directory", p)
	}
	if inside(s.cwd, p) {
		return fmt.Errorf("%s: you are in this directory", p)
	}
	return nil
}

func (s *Shell) rm(args []string) error {
	opt, args, err := flags(args, "rRf")
	if err == nil && !opt['f'] {
		err = needArgs(args, 1)
	}
	if err != nil {
		return err
	}
	return s.each(args, func(a string) error {
		p := s.abs(a)
		fi, err := os.Lstat(p)
		if err != nil {
			if opt['f'] && errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return describe(err)
		}
		if fi.IsDir() && !opt['r'] && !opt['R'] {
			return fmt.Errorf("%s: is a directory (use rm -r)", p)
		}
		if err := s.mayRemove(p); err != nil {
			return err
		}
		return s.removeTree(p)
	})
}

func (s *Shell) removeTree(p string) error {
	if s.intr.Load() {
		return errInterrupted
	}
	fi, err := os.Lstat(p)
	if err != nil {
		return describe(err)
	}
	if fi.IsDir() {
		names, err := readDir(p)
		if err != nil {
			return err
		}
		for _, n := range names {
			if err := s.removeTree(path.Join(p, n)); err != nil {
				return err
			}
		}
	}
	return describe(os.Remove(p))
}

// transfer runs fn for each source of cp or mv with its full target path.
func (s *Shell) transfer(args []string, fn func(from, to string) error) error {
	if err := needArgs(args, 2); err != nil {
		return err
	}
	last := args[len(args)-1]
	target := s.abs(last)
	into := isDir(target)
	if !into && (len(args) > 2 || strings.HasSuffix(last, "/")) {
		return fmt.Errorf("%s: %w", target, syscall.ENOTDIR)
	}
	return s.each(args[:len(args)-1], func(a string) error {
		from, to := s.abs(a), target
		if into {
			to = path.Join(target, path.Base(from))
		}
		src, err := os.Lstat(from)
		if err != nil {
			return describe(err)
		}
		// There are no links, so one file has one path. Inode numbers cannot
		// tell: / and /tmp are two file systems that report the same device.
		if from == to {
			return fmt.Errorf("%s: source and target are the same", from)
		}
		// The file system does not check this, and the directory would be lost.
		if src.IsDir() && inside(to, from) {
			return fmt.Errorf("%s: cannot go inside itself", from)
		}
		if dst, err := os.Lstat(to); err == nil && dst.IsDir() != src.IsDir() {
			if dst.IsDir() {
				return fmt.Errorf("%s: %w", to, syscall.EISDIR)
			}
			return fmt.Errorf("%s: %w", to, syscall.ENOTDIR)
		}
		return fn(from, to)
	})
}

func (s *Shell) cp(args []string) error {
	opt, args, err := flags(args, "rR")
	if err != nil {
		return err
	}
	return s.transfer(args, func(from, to string) error {
		if isDir(from) && !opt['r'] && !opt['R'] {
			return fmt.Errorf("%s: is a directory (use cp -r)", from)
		}
		return s.copyTree(from, to)
	})
}

func (s *Shell) copyTree(from, to string) error {
	if s.intr.Load() {
		return errInterrupted
	}
	if !isDir(from) {
		return s.copyFile(from, to)
	}
	names, err := readDir(from)
	if err != nil {
		return err
	}
	if !isDir(to) {
		if err := os.Mkdir(to, 0o755); err != nil {
			return describe(err)
		}
	}
	for _, n := range names {
		if err := s.copyTree(path.Join(from, n), path.Join(to, n)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Shell) copyFile(from, to string) error {
	in, err := s.openFile(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return describe(err)
	}
	err = s.copyData(out, in)
	// A write can fail as late as in Close.
	if cerr := out.Close(); err == nil {
		err = describe(cerr)
	}
	return err
}

func (s *Shell) mv(args []string) error {
	_, args, err := flags(args, "")
	if err != nil {
		return err
	}
	return s.transfer(args, func(from, to string) error {
		if err := s.mayRemove(from); err != nil {
			return err
		}
		if isDir(from) && isDir(to) {
			return fmt.Errorf("%s: %w", to, syscall.EEXIST)
		}
		err := os.Rename(from, to)
		if !errors.Is(err, syscall.EXDEV) {
			return describe(err)
		}
		// Another file system: copy, and remove the source only after all of
		// it arrived.
		if err := s.copyTree(from, to); err != nil {
			return err
		}
		if err := s.removeTree(from); err != nil {
			return fmt.Errorf("copied to %s, but the original stays: %w", to, err)
		}
		return nil
	})
}
