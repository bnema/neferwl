package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode"
	"unicode/utf8"

	systemclock "github.com/bnema/neferwl/internal/adapters/clock"
	"github.com/bnema/neferwl/internal/adapters/peerexe"
	"github.com/bnema/neferwl/internal/adapters/permissions"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// privilege tells who runs the permission command and who must own the
// permissions file and executables: root in production.
type privilege interface {
	// Geteuid is the effective uid of this process.
	Geteuid() int
	// FileOwner is the uid that owns the permissions file and its directories.
	FileOwner() uint32
	// ExeOwner is the trusted uid for executables and their ancestors.
	ExeOwner() uint32
	// Getenv reads the process environment.
	Getenv(key string) string
	// Interactive reports whether a person reads the questions and answers
	// them: stdin and stdout are terminals.
	Interactive() bool
	// Sudo runs args through a sudo only root can replace, attached to the
	// terminal. args[0] must be such a program too.
	Sudo(args []string) error
}

// osPrivilege is the production privilege: the real euid, root-owned file.
type osPrivilege struct{}

func (osPrivilege) Geteuid() int      { return os.Geteuid() }
func (osPrivilege) FileOwner() uint32 { return 0 }
func (osPrivilege) ExeOwner() uint32  { return 0 }

func (osPrivilege) Getenv(key string) string { return os.Getenv(key) }

func (osPrivilege) Interactive() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

func (osPrivilege) Sudo(args []string) error {
	if len(args) == 0 || !permissions.TrustedHelper(args[0]) {
		return errors.New("no trusted neferwl to run as root: install the package (/usr/bin/neferwl)")
	}
	if !permissions.TrustedHelper(sudoBin) {
		return errors.New("no trusted sudo at " + sudoBin)
	}
	cmd := exec.Command(sudoBin, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

var permissionCmd = newPermissionCmd(osPrivilege{})

const permissionSummary = "List, grant, revoke or explain the permissions of executables."

// newPermissionCmd returns the permission command checking privileges with
// priv.
func newPermissionCmd(priv privilege) Command {
	return Command{
		Name:    "permission",
		Args:    "list|denied|add|rm|why|allow-all|reset [flags]",
		Summary: permissionSummary,
		Setup: func(*flag.FlagSet) Runner {
			return func(_ context.Context, env Env, args []string) error {
				p := permCmd{env: env, priv: priv, clock: systemclock.System{}}
				if len(args) == 0 {
					return usagef("expected permission list|denied|add|rm|why|allow-all|reset")
				}
				switch args[0] {
				case "list":
					return p.list(args[1:])
				case "denied":
					return p.denied(args[1:])
				case "add":
					return p.add(args[1:])
				case "rm":
					return p.rm(args[1:])
				case "why":
					return p.why(args[1:])
				case "allow-all":
					return p.allowAll(args[1:])
				case "reset":
					return p.reset(args[1:])
				}
				return usagef("unknown permission verb %q, expected list|denied|add|rm|why|allow-all|reset", args[0])
			}
		},
	}
}

// permCmd runs one permission verb.
type permCmd struct {
	env   Env
	priv  privilege
	clock ports.Clock
}

// flags returns the flag set of verb with its --file flag.
func (p permCmd) flags(verb string) (*flag.FlagSet, *string) {
	set := flag.NewFlagSet("neferwl permission "+verb, flag.ContinueOnError)
	set.SetOutput(io.Discard)
	file := set.String("file", permissions.DefaultPath, "Permissions file to use.")
	return set, file
}

// parse parses the verb's flags. -h/--help prints the verb usage to stdout
// and reports help=true.
func (p permCmd) parse(set *flag.FlagSet, synopsis, summary string, argv []string) (help bool, err error) {
	if err := set.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			if _, err := fmt.Fprintf(p.env.Stdout, "usage: neferwl permission %s\n\n%s\n\nFlags:\n", synopsis, summary); err != nil {
				return true, err
			}
			set.SetOutput(p.env.Stdout)
			set.PrintDefaults()
			return true, nil
		}
		return false, usagef("%v", err)
	}
	return false, nil
}

// needRoot refuses unless the process runs as root, echoing the command line.
func (p permCmd) needRoot(verb string, argv []string) error {
	if p.priv.Geteuid() == 0 {
		return nil
	}
	cmd := "sudo neferwl permission " + verb
	if len(argv) > 0 {
		cmd += " " + displayPath(shellJoin(argv))
	}
	return fmt.Errorf("needs root: %s", cmd)
}

func (p permCmd) warn(format string, a ...any) {
	_, _ = fmt.Fprintf(p.env.Stderr, "warning: "+format+"\n", a...)
}

func (p permCmd) list(argv []string) error {
	set, file := p.flags("list")
	if help, err := p.parse(set, "list [--file PATH]", "List the permissions and warn about unsafe entries.", argv); help || err != nil {
		return err
	}
	if set.NArg() != 0 {
		return usagef("unexpected arguments: %s", displayPath(fmt.Sprint(set.Args())))
	}
	path := *file
	pol, err := permissions.Load(path, p.priv.FileOwner())
	var pe *permissions.ParseError
	switch {
	case err == nil:
	case errors.As(err, &pe):
		return fmt.Errorf("%s is invalid, every privileged feature is denied: %w", path, err)
	case !errors.Is(err, fs.ErrNotExist):
		p.warn("%v; the compositor ignores the file and denies every privileged feature", err)
		if pol, err = readUntrusted(path); err == nil {
			break
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		fallthrough
	default:
		_, err := fmt.Fprintf(p.env.Stdout, "no permissions file at %s; every privileged feature is denied\n", path)
		return err
	}
	if pol.AllowAll() {
		if _, err := fmt.Fprintf(p.env.Stdout, "allow-all is on: every program holds every permission (sudo neferwl permission allow-all off)\n"); err != nil {
			return err
		}
	}
	entries := pol.Entries()
	if len(entries) == 0 && !pol.AllowAll() {
		if _, err := fmt.Fprintf(p.env.Stdout, "no entries in %s; every privileged feature is denied\n", path); err != nil {
			return err
		}
	}
	w := tabwriter.NewWriter(p.env.Stdout, 0, 4, 2, ' ', 0)
	now := p.clock.Now()
	for _, e := range entries {
		if _, err := fmt.Fprintf(w, "%s\t%s\t%s\n", displayPath(e.Exe), strings.Join(e.Caps.Names(), ","), status(e.Until, now)); err != nil {
			return err
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	for _, e := range entries {
		for _, msg := range p.exeWarnings(e.Exe) {
			p.warn("%s", msg)
		}
	}
	return nil
}

// status describes the expiry of a grant.
func status(until, now time.Time) string {
	switch {
	case until.IsZero():
		return "permanent"
	case now.Before(until):
		return "until " + until.Format(time.RFC3339Nano)
	default:
		return "expired " + until.Format(time.RFC3339Nano)
	}
}

// readUntrusted parses path without the trust checks, to show an untrusted
// file. It does not follow a symlink nor block on a FIFO.
func readUntrusted(path string) (*permissions.Policy, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", path)
	}
	pol, err := permissions.Parse(f)
	if err != nil {
		return nil, fmt.Errorf("%s is invalid: %w", path, err)
	}
	return pol, nil
}

// exeWarnings describes why the listed executable exe is unsafe or useless.
func (p permCmd) exeWarnings(exe string) []string {
	var out []string
	shown := displayPath(exe)
	if fi, err := os.Lstat(exe); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		out = append(out, shown+": is a symbolic link, entries must be real paths")
	}
	if trust, msg := permissions.ExeTrustOwnedBy(exe, p.priv.ExeOwner()); trust != permissions.TrustTrusted {
		out = append(out, shown+": "+displayPath(msg))
	}
	return out
}

// displayPath escapes bytes and runes that can corrupt terminal output.
func displayPath(path string) string {
	var out strings.Builder
	for len(path) != 0 {
		r, size := utf8.DecodeRuneInString(path)
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&out, `\x%02x`, path[0])
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029':
			quoted := strconv.QuoteRuneToASCII(r)
			out.WriteString(quoted[1 : len(quoted)-1])
		default:
			out.WriteString(path[:size])
		}
		path = path[size:]
	}
	return out.String()
}

// edit applies fn to the permissions file at path, creating its directory
// when missing.
func (p permCmd) edit(path string, expected []permissions.ExpectedIdentity, fn func(*permissions.Rules, time.Time) error) error {
	return permissions.Edit(path, p.priv.FileOwner(), p.clock, expected, fn)
}

func ruleLines(rs *permissions.Rules, exe string) string {
	var lines []string
	for _, l := range rs.Lines {
		if l.Exe == exe {
			lines = append(lines, displayPath(l.String()))
		}
	}
	return strings.Join(lines, "\n")
}

func (p permCmd) add(argv []string) error {
	set, file := p.flags("add")
	var dur time.Duration
	set.Func("for", "Grant for this long (Go duration, e.g. 1h, 24h); 0 or 0s grants permanently; positive durations add a separate line.", func(value string) error {
		d, err := time.ParseDuration(value)
		if err != nil {
			return err
		}
		if d < 0 {
			return errors.New("duration must not be negative")
		}
		if d == 0 && value != "0" && value != "0s" {
			return errors.New("duration must be at least 1ns or exactly 0 or 0s for a permanent grant")
		}
		dur = d
		return nil
	})
	var expected []permissions.ExpectedIdentity
	set.Func("expect-id", "Require the executable's device and inode to match DEV:INO (decimal); repeat it once per EXE, in order.", func(value string) error {
		dev, ino, _ := strings.Cut(value, ":")
		d, devErr := strconv.ParseUint(dev, 10, 64)
		i, inoErr := strconv.ParseUint(ino, 10, 64)
		if devErr != nil || inoErr != nil {
			return errors.New("expected decimal DEV:INO")
		}
		expected = append(expected, permissions.ExpectedIdentity{Dev: d, Ino: i})
		return nil
	})
	if help, err := p.parse(set, "add [--for DURATION] [--file PATH] [--expect-id DEV:INO]... -- EXE CAPS [EXE CAPS]...", "Grant caps to executables, with a permanent or timed grant.", argv); help || err != nil {
		return err
	}
	if set.NArg() == 0 || set.NArg()%2 != 0 {
		return usagef("expected -- EXE CAPS [EXE CAPS]...")
	}
	grants := make([]permissions.Grant, 0, set.NArg()/2)
	for i := 0; i < set.NArg(); i += 2 {
		exe := set.Arg(i)
		if err := permissions.ValidExe(exe); err != nil {
			return err
		}
		caps, err := parseCapNames(set.Arg(i + 1))
		if err != nil {
			return usageError{err}
		}
		grants = append(grants, permissions.Grant{Exe: exe, Caps: caps})
	}
	if len(expected) != 0 && len(expected) != len(grants) {
		return usagef("got %d --expect-id for %d executables", len(expected), len(grants))
	}
	if err := p.needRoot("add", argv); err != nil {
		return err
	}
	for i := range expected {
		expected[i].Path = grants[i].Exe
	}
	var lines []string
	err := p.edit(*file, expected, func(rs *permissions.Rules, now time.Time) error {
		at, err := rs.AddAll(grants, dur, now)
		if err != nil {
			return err
		}
		lines = make([]string, len(at))
		for i, n := range at {
			lines[i] = displayPath(rs.Lines[n].String())
		}
		return nil
	})
	var committed *permissions.ErrCommittedNotDurable
	if errors.As(err, &committed) {
		p.warn("granted, but the directory sync failed: %v", committed.Err)
		err = nil
	}
	if err != nil {
		return err
	}
	for i, g := range grants {
		if _, err := fmt.Fprintln(p.env.Stdout, lines[i]); err != nil {
			return err
		}
		for _, msg := range p.exeWarnings(g.Exe) {
			p.warn("%s", msg)
		}
	}
	return nil
}

// allowAll turns the allow-all line on or off. It needs a terminal: a
// pkexec started from a notification cannot turn every check off.
func (p permCmd) allowAll(argv []string) error {
	set, file := p.flags("allow-all")
	if help, err := p.parse(set, "allow-all [--file PATH] on|off", "Grant every permission to every program (on), or go back to the listed grants (off).", argv); help || err != nil {
		return err
	}
	if set.NArg() != 1 || (set.Arg(0) != "on" && set.Arg(0) != "off") {
		return usagef("expected on or off")
	}
	if err := p.needRoot("allow-all", argv); err != nil {
		return err
	}
	if p.priv.Getenv("PKEXEC_UID") != "" {
		return errors.New("allow-all cannot be changed through pkexec; run it with sudo in a terminal")
	}
	on := set.Arg(0) == "on"
	err := p.edit(*file, nil, func(rs *permissions.Rules, _ time.Time) error {
		rs.SetAllowAll(on)
		return nil
	})
	var committed *permissions.ErrCommittedNotDurable
	if errors.As(err, &committed) {
		p.warn("changed, but the directory sync failed: %v", committed.Err)
		err = nil
	}
	if err != nil {
		return err
	}
	msg := "allow-all off: only the listed grants apply"
	if on {
		msg = "allow-all on: every program holds every permission, except sandboxed apps and capture while locked"
	}
	_, err = fmt.Fprintln(p.env.Stdout, msg)
	return err
}

// reset puts back the packaged permissions, dropping every grant added since
// and allow-all; the previous file is kept next to it as PATH.bak. It needs
// a terminal: a pkexec started from a notification cannot drop grants.
func (p permCmd) reset(argv []string) error {
	set, file := p.flags("reset")
	yes := set.Bool("yes", false, "Do not ask for confirmation.")
	if help, err := p.parse(set, "reset [--file PATH] [--yes]", "Put back the packaged permissions, dropping every other grant; the old file is kept as PATH.bak.", argv); help || err != nil {
		return err
	}
	if set.NArg() != 0 {
		return usagef("unexpected arguments: %s", displayPath(fmt.Sprint(set.Args())))
	}
	if err := p.needRoot("reset", argv); err != nil {
		return err
	}
	if p.priv.Getenv("PKEXEC_UID") != "" {
		return errors.New("reset cannot run through pkexec; run it with sudo in a terminal")
	}
	defaults, err := permissions.DefaultRules()
	if err != nil {
		return err
	}
	if !*yes {
		if !p.priv.Interactive() || p.env.Stdin == nil {
			return usagef("not a terminal: add --yes to reset %s", *file)
		}
		answer, err := p.ask(bufio.NewReader(p.env.Stdin), "Drop every grant in "+*file+" and put back the packaged permissions? [y/N]: ")
		if err != nil {
			return err
		}
		if answer != "y" && answer != "yes" {
			_, err := fmt.Fprintln(p.env.Stdout, "nothing changed")
			return err
		}
	}
	err = p.edit(*file, nil, func(rs *permissions.Rules, _ time.Time) error {
		// The directory is trusted and locked: back up before replacing.
		if err := os.WriteFile(*file+".bak", rs.Bytes(), 0o600); err != nil {
			return fmt.Errorf("back up %s: %w", *file, err)
		}
		rs.Lines = defaults.Lines
		return nil
	})
	var committed *permissions.ErrCommittedNotDurable
	if errors.As(err, &committed) {
		p.warn("reset, but the directory sync failed: %v", committed.Err)
		err = nil
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(p.env.Stdout, "reset %s to the packaged permissions; the previous file is %s.bak\n", *file, *file)
	return err
}

func (p permCmd) rm(argv []string) error {
	set, file := p.flags("rm")
	if help, err := p.parse(set, "rm [--file PATH] -- EXE [CAPS]", "Revoke caps from an executable, or all its grants without CAPS.", argv); help || err != nil {
		return err
	}
	if set.NArg() != 1 && set.NArg() != 2 {
		return usagef("expected -- EXE [CAPS]")
	}
	exe := set.Arg(0)
	if err := permissions.ValidExe(exe); err != nil {
		return err
	}
	var caps domain.Caps
	if set.NArg() == 2 {
		var err error
		if caps, err = parseCapNames(set.Arg(1)); err != nil {
			return usageError{err}
		}
	}
	if err := p.needRoot("rm", argv); err != nil {
		return err
	}
	var line string
	err := p.edit(*file, nil, func(rs *permissions.Rules, now time.Time) error {
		if ruleLines(rs, exe) == "" {
			return fmt.Errorf("%s is not listed in %s", displayPath(exe), *file)
		}
		changed, err := rs.RemoveAt(exe, caps, now)
		if err != nil {
			return err
		}
		if !changed {
			return fmt.Errorf("%s holds none of %s", displayPath(exe), strings.Join(caps.Names(), ","))
		}
		rs.PruneExpired(now)
		line = ruleLines(rs, exe)
		return nil
	})
	var committed *permissions.ErrCommittedNotDurable
	if errors.As(err, &committed) {
		p.warn("revoked, but the directory sync failed: %v", committed.Err)
		err = nil
	}
	if err != nil {
		return err
	}
	if line == "" {
		line = "removed " + displayPath(exe)
	}
	_, err = fmt.Fprintln(p.env.Stdout, line)
	return err
}

func (p permCmd) why(argv []string) error {
	set, file := p.flags("why")
	pid := set.Int("pid", 0, "Explain for the running process PID, identified as the compositor does.")
	if help, err := p.parse(set, "why [--file PATH] (--pid PID | EXE) CAP", "Explain whether an executable holds a cap; exit 0 only when allowed.", argv); help || err != nil {
		return err
	}
	pidGiven := false
	set.Visit(func(f *flag.Flag) {
		if f.Name == "pid" {
			pidGiven = true
		}
	})
	var exe, capName string
	switch {
	case pidGiven && (*pid <= 0 || *pid > 4194304):
		return usagef("invalid pid %d", *pid)
	case pidGiven && set.NArg() == 1:
		capName = set.Arg(0)
	case !pidGiven && set.NArg() == 2:
		exe, capName = set.Arg(0), set.Arg(1)
	default:
		return usagef("expected (--pid PID | EXE) CAP")
	}
	c, ok := capByName(capName)
	if !ok {
		return usagef("unknown cap %q (known: %s)", capName, strings.Join(domain.CapsEvery.Names(), ","))
	}
	path := *file
	pol, err := permissions.Load(path, p.priv.FileOwner())
	var pe *permissions.ParseError
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return denied("file missing: no permissions file at %s", path)
	case errors.As(err, &pe):
		return denied("file invalid: %v", err)
	case err != nil:
		return denied("file untrusted: %v", err)
	}
	var dev, ino uint64
	if pidGiven {
		f, err := peerexe.Open(*pid)
		if err != nil {
			return denied("cannot identify pid %d: %v", *pid, err)
		}
		ef, resolved, err := peerexe.ExeFileOfPidfd(int(f.Fd()))
		_ = f.Close()
		if err != nil {
			return denied("cannot identify pid %d: %v", *pid, err)
		}
		if err := checkPIDIdentity(*pid, resolved, ef); err != nil {
			return err
		}
		exe, dev, ino = ef.Path, ef.Dev, ef.Ino
	}
	if err := explain(pol, exe, dev, ino, c, p.clock.Now()); err != nil {
		return err
	}
	_, err = fmt.Fprintf(p.env.Stdout, "allowed: %s holds %s\n", displayPath(exe), capName)
	return err
}

func checkPIDIdentity(requested, resolved int, exe peerexe.ExeFile) error {
	if resolved != requested {
		return denied("requested pid %d but resolved pid %d", requested, resolved)
	}
	if exe.Dev == 0 && exe.Ino == 0 {
		return denied("no executable identity for pid %d", requested)
	}
	return nil
}

// explain returns nil when the peer running exe with identity (dev, ino)
// holds c at now under pol, else the reason of the refusal. A zero identity
// means the file now at exe, as for an EXE argument.
func explain(pol *permissions.Policy, exe string, dev, ino uint64, c domain.Caps, now time.Time) error {
	if pol.AllowAll() {
		return nil
	}
	if !pol.Listed(exe) {
		return denied("not listed: %s", displayPath(exe))
	}
	path := filepath.Clean(exe)
	var all, active domain.Caps
	var expired time.Time
	for _, e := range pol.Entries() {
		if e.Exe != path {
			continue
		}
		all |= e.Caps
		if e.Until.IsZero() || e.Until.After(now) {
			active |= e.Caps
		} else if e.Caps&c != 0 && e.Until.After(expired) {
			expired = e.Until
		}
	}
	switch {
	case all&c == 0:
		return denied("cap not granted: %s holds %s", displayPath(path), strings.Join(all.Names(), ","))
	case active&c == 0:
		return denied("expired at %s", expired.Format(time.RFC3339Nano))
	case c == domain.CapInput && active&domain.CapAdmin == 0:
		return denied("input requires active admin: %s", displayPath(path))
	}
	listed := "cannot be stat'ed"
	if d, i, err := fileID(path); err == nil {
		listed = fmt.Sprintf("is %d/%d", d, i)
		if dev == 0 && ino == 0 {
			dev, ino = d, i
		}
	}
	if !pol.Allows(exe, dev, ino, c, now) {
		return denied("identity mismatch (dev/ino): the process runs %d/%d, %s %s", dev, ino, displayPath(path), listed)
	}
	return nil
}

// denied is the verdict of why when the cap is refused: exit code 1.
func denied(format string, a ...any) error {
	return fmt.Errorf("denied: "+format, a...)
}

// fileID returns the device and inode of the file at path, links followed.
func fileID(path string) (dev, ino uint64, err error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, 0, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, fmt.Errorf("%s: no file identity", displayPath(path))
	}
	return uint64(st.Dev), st.Ino, nil //nolint:unconvert // Dev is not uint64 on every arch
}

// capByName returns the single cap named name.
func capByName(name string) (domain.Caps, bool) {
	for b := domain.Caps(1); b != 0; b <<= 1 {
		if b&domain.CapsEvery != 0 && b.Names()[0] == name {
			return b, true
		}
	}
	return 0, false
}

// parseCapNames parses a comma-separated list of cap names. Unlike
// domain.ParseCaps it accepts input alone: the rule checked is that of the
// resulting line.
func parseCapNames(s string) (domain.Caps, error) {
	var caps domain.Caps
	for name := range strings.SplitSeq(s, ",") {
		name = strings.TrimSpace(name)
		c, ok := capByName(name)
		if !ok {
			return 0, fmt.Errorf("unknown cap %q (known: %s)", name, strings.Join(domain.CapsEvery.Names(), ","))
		}
		caps |= c
	}
	return caps, nil
}

// shellJoin quotes args for a POSIX shell.
func shellJoin(args []string) string {
	out := make([]string, len(args))
	for i, a := range args {
		if a != "" && strings.Trim(a, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_./=,:@%+-") == "" {
			out[i] = a
			continue
		}
		out[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(out, " ")
}
