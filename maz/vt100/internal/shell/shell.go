// Package shell is the command line of the VT100 terminal: a line editor and
// the built-in commands for working with files.
//
// It runs in its own goroutine and blocks on its input. The commands use
// package os, so in mazzy they go through the linux shepherd.
package shell

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"sync/atomic"
)

const (
	cols     = 80
	pageRows = 23 // the rows of a page of more, less the one for its prompt
	maxLine  = 800
	maxHist  = 200

	keyIntr = 0x03
)

var errInterrupted = errors.New("interrupted")

// Shell is one command line session.
type Shell struct {
	in     <-chan byte
	screen io.Writer
	cwd    string
	hist   []string
	intr   atomic.Bool
}

// New returns a shell that starts in dir, an absolute path.
func New(in <-chan byte, screen io.Writer, dir string) *Shell {
	return &Shell{in: in, screen: crlf{screen}, cwd: path.Clean(dir)}
}

// Interrupt stops the running command. Send the Ctrl-C byte to the input
// before the call, so that the shell can discard it with the rest.
func (s *Shell) Interrupt() { s.intr.Store(true) }

// crlf starts each new line in the first column.
type crlf struct{ w io.Writer }

func (c crlf) Write(p []byte) (int, error) {
	_, err := io.WriteString(c.w, strings.ReplaceAll(string(p), "\n", "\r\n"))
	return len(p), err
}

// Run reads and runs commands until the input is closed.
func (s *Shell) Run() {
	fmt.Fprint(s.screen, "mazzy VT100\n\nType help for the commands. Files can be changed under /tmp only;\nthe rest of the disk is read-only.\n\n")
	for {
		// A file shown with cat can leave any mode on. Setting the scrolling
		// region moves the cursor, so it is saved and restored.
		fmt.Fprint(s.screen, "\x1b[m\x1b(B\x0f\x1b7\x1b[?6l\x1b[r\x1b8\x1b[?1l\x1b[?7;25h")
		line, err := s.readLine()
		if err == io.EOF {
			return
		}
		if err != nil || strings.TrimSpace(line) == "" {
			continue
		}
		if n := len(s.hist); n == 0 || s.hist[n-1] != line {
			s.hist = append(s.hist, line)
			if len(s.hist) > maxHist {
				s.hist = s.hist[1:]
			}
		}
		s.intr.Store(false)
		s.Exec(line)
		if s.intr.Swap(false) {
			s.discardInput()
		}
	}
}

func (s *Shell) discardInput() {
	for {
		select {
		case _, ok := <-s.in:
			if !ok {
				return
			}
		default:
			return
		}
	}
}

// command is one built-in. run gets the arguments after the name.
type command struct {
	usage, help string
	run         func(s *Shell, args []string) error
}

var commands map[string]command

func init() {
	commands = map[string]command{
		"cat":   {"cat file...", "show files", (*Shell).cat},
		"cd":    {"cd [dir]", "change directory (/tmp if none is given)", (*Shell).cd},
		"clear": {"clear", "clear the screen", (*Shell).clear},
		"cp":    {"cp [-r] from... to", "copy files, or directories with -r", (*Shell).cp},
		"echo":  {"echo [text...]", "print text", (*Shell).echo},
		"help":  {"help", "show this list", (*Shell).help},
		"ls":    {"ls [-al] [path...]", "list files; -l adds details, -a hidden files", (*Shell).ls},
		"mkdir": {"mkdir [-p] dir...", "make directories; -p makes parents too", (*Shell).mkdir},
		"more":  {"more file...", "show files a page at a time", (*Shell).more},
		"mv":    {"mv from... to", "move or rename", (*Shell).mv},
		"pwd":   {"pwd", "print the current directory", (*Shell).pwd},
		"rm":    {"rm [-rf] path...", "remove files, or whole directories with -r", (*Shell).rm},
		"rmdir": {"rmdir dir...", "remove empty directories", (*Shell).rmdir},
		"touch": {"touch file...", "make empty files, or set the time to now", (*Shell).touch},
	}
}

func commandNames() []string {
	names := make([]string, 0, len(commands))
	for n := range commands {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Exec runs one command line and prints its error, if any.
func (s *Shell) Exec(line string) {
	if err := s.exec(line); err == errInterrupted {
		fmt.Fprint(s.screen, "^C\n")
	} else if err != nil {
		fmt.Fprintf(s.screen, "%s\n", clean(err.Error()))
	}
}

// exec splits the line at spaces into a name and its arguments. There is no
// other syntax: no quotes, patterns or redirection.
func (s *Shell) exec(line string) error {
	args := strings.Fields(line)
	if len(args) == 0 {
		return nil
	}
	cmd, ok := commands[args[0]]
	if !ok {
		return fmt.Errorf("%s: no such command (try help)", args[0])
	}
	if err := cmd.run(s, args[1:]); err == errInterrupted {
		return err
	} else if err != nil && err != errQuit {
		return fmt.Errorf("%s: %w", args[0], err)
	}
	return nil
}

// abs makes a path absolute and clean.
func (s *Shell) abs(p string) string {
	if path.IsAbs(p) {
		return path.Clean(p)
	}
	return path.Join(s.cwd, p)
}

// describe shortens an error of package os to its path and reason.
func describe(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return fmt.Errorf("%s: %w", pe.Path, pe.Err)
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return fmt.Errorf("%s to %s: %w", le.Old, le.New, le.Err)
	}
	return err
}

// clean replaces what the terminal would act on. A file name may hold any
// byte.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r >= 0x7F && r < 0xA0 {
			return '?'
		}
		return r
	}, s)
}
