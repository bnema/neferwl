package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/bnema/neferwl/internal/adapters/permissions"
	"github.com/bnema/neferwl/internal/domain"
)

// neferwlBin is the trusted neferwl that sudo runs to grant: never the
// running binary, which may sit in a user-writable directory. sudoBin is
// the sudo run and shown, never one found through PATH.
const (
	neferwlBin = "/usr/bin/neferwl"
	sudoBin    = "/usr/bin/sudo"
)

// deniedProgram is a refused program still refused under the current policy.
type deniedProgram struct {
	permissions.Denial
	// grantable are the caps a person may grant here; manual the others
	// (input and admin), granted only with a typed command.
	grantable, manual domain.Caps
	warning           string // why the file is unsafe to grant; empty when safe
}

// denied lists the programs the desktop session refused that the policy
// still refuses, and in a terminal offers to grant them through sudo.
func (p permCmd) denied(argv []string) error {
	set, file := p.flags("denied")
	from := set.String("from", "", "Denied programs file to read (default: the desktop session's).")
	if help, err := p.parse(set, "denied [--file PATH] [--from PATH]", "List the programs the desktop session refused, and offer to allow them.", argv); help || err != nil {
		return err
	}
	if set.NArg() != 0 {
		return usagef("unexpected arguments: %s", displayPath(fmt.Sprint(set.Args())))
	}
	path := *from
	if path == "" {
		dir := p.priv.Getenv("XDG_RUNTIME_DIR")
		if dir == "" {
			return errors.New("XDG_RUNTIME_DIR is not set: run it as your user, in the desktop session")
		}
		path = permissions.DenialsPath(dir)
	}
	recorded, err := permissions.ReadDenials(path)
	if err != nil {
		return err
	}
	pol, err := permissions.Load(*file, p.priv.FileOwner())
	if err != nil {
		pol = nil // every recorded cap is still refused
	}
	progs := p.stillDenied(recorded, pol)
	if len(progs) == 0 {
		_, err := fmt.Fprintln(p.env.Stdout, "no denied program waits for a permission")
		return err
	}
	if _, err := fmt.Fprintln(p.env.Stdout, "Programs the desktop refused. Check each one: any program you run can add entries to this list."); err != nil {
		return err
	}
	for i, d := range progs {
		caps := d.grantable | d.manual
		if _, err := fmt.Fprintf(p.env.Stdout, "%d. %s: %s\n", i+1, filepath.Base(d.Exe), strings.Join(caps.Names(), ", ")); err != nil {
			return err
		}
		for _, desc := range caps.Descriptions() {
			if _, err := fmt.Fprintf(p.env.Stdout, "   %s%s\n", strings.ToUpper(desc[:1]), desc[1:]); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintf(p.env.Stdout, "   %s\n", d.Exe); err != nil {
			return err
		}
		if d.warning != "" {
			if _, err := fmt.Fprintf(p.env.Stdout, "   ⚠ %s\n", displayPath(d.warning)); err != nil {
				return err
			}
		}
		if d.manual != 0 {
			cmd := sudoBin + " " + shellJoin(grantArgs(*file, "", []deniedProgram{{Denial: d.Denial, grantable: d.manual}}, manualCaps))
			if _, err := fmt.Fprintf(p.env.Stdout, "   %s is granted only by hand: %s\n", d.manual.CSV(), cmd); err != nil {
				return err
			}
		}
	}
	if !p.priv.Interactive() || p.env.Stdin == nil {
		return nil
	}
	return p.offer(progs, *file)
}

// stillDenied keeps the recorded programs whose file is unchanged and that
// the policy still refuses some cap, with the caps it refuses.
func (p permCmd) stillDenied(recorded []permissions.Denial, pol *permissions.Policy) []deniedProgram {
	now := p.clock.Now()
	var out []deniedProgram
	for _, d := range recorded {
		if dev, ino, err := fileID(d.Exe); err != nil || dev != d.Dev || ino != d.Ino {
			continue // replaced or gone: the next refusal records it again
		}
		missing := d.Caps
		if pol != nil {
			missing &^= pol.Caps(d.Exe, d.Dev, d.Ino, now)
		}
		if missing == 0 {
			continue
		}
		prog := deniedProgram{Denial: d, grantable: missing &^ (domain.CapInput | domain.CapAdmin), manual: missing & (domain.CapInput | domain.CapAdmin)}
		prog.Caps = missing
		prog.warning = p.unsafe(d.Exe)
		out = append(out, prog)
	}
	return out
}

// unsafe says why granting exe is unsafe, or "" when only root can replace
// it and the path is its canonical file.
func (p permCmd) unsafe(exe string) string {
	switch trust, msg := permissions.CanonicalTrust(exe, p.priv.ExeOwner()); trust {
	case permissions.TrustTrusted:
		return ""
	case permissions.TrustReplaceable:
		return "This file can be replaced without root rights."
	default:
		return msg
	}
}

// manualCaps is the caps argument that grants c by hand: input needs admin.
func manualCaps(c domain.Caps) string {
	if c&domain.CapInput != 0 {
		c |= domain.CapAdmin
	}
	return c.CSV()
}

// grantArgs is the privileged permission add for progs, each pinned to the
// file identity that was refused; caps formats each program's caps.
func grantArgs(file, dur string, progs []deniedProgram, caps func(domain.Caps) string) []string {
	args := []string{neferwlBin, "permission", "add"}
	if file != permissions.DefaultPath {
		args = append(args, "--file", file)
	}
	if dur != "" {
		args = append(args, "--for", dur)
	}
	for _, d := range progs {
		args = append(args, "--expect-id", strconv.FormatUint(d.Dev, 10)+":"+strconv.FormatUint(d.Ino, 10))
	}
	args = append(args, "--")
	for _, d := range progs {
		args = append(args, d.Exe, caps(d.grantable))
	}
	return args
}

// durations are the answers that grant, and their --for value.
var durations = map[string]string{"a": "", "always": "", "1": "1h", "1h": "1h", "24": "24h", "24h": "24h"}

// offer asks how to grant progs, at once or one by one, and grants the
// accepted ones with one sudo call per duration.
func (p permCmd) offer(progs []deniedProgram, file string) error {
	in := bufio.NewReader(p.env.Stdin)
	var safe []deniedProgram
	for _, d := range progs {
		if d.grantable != 0 && d.warning == "" {
			safe = append(safe, d)
		}
	}
	accepted := map[string][]deniedProgram{}
	if len(safe) > 0 {
		names := make([]string, len(safe))
		for i, d := range safe {
			names[i] = strings.Join(d.grantable.Names(), ", ") + ": " + d.Exe
		}
		question := "Allow all of:\n  " + strings.Join(names, "\n  ") + "\n? [a]lways, [1]h, [24]h, [c]hoose one by one, [N]o: "
		answer, err := p.ask(in, question)
		if err != nil {
			return err
		}
		if dur, ok := durations[answer]; ok {
			accepted[dur] = safe
			return p.grantDenied(accepted, file)
		}
		if answer != "c" && answer != "choose" {
			return nil
		}
	}
	for i, d := range progs {
		if d.grantable == 0 {
			continue
		}
		number := "" // tells apart programs with the same name
		if len(progs) > 1 {
			number = strconv.Itoa(i+1) + ". "
		}
		answer, err := p.ask(in, fmt.Sprintf("%sAllow %s for %s? [a]lways, [1]h, [24]h, [N]o: ", number, strings.Join(d.grantable.Names(), ", "), filepath.Base(d.Exe)))
		if err != nil {
			return err
		}
		if dur, ok := durations[answer]; ok {
			accepted[dur] = append(accepted[dur], d)
		}
	}
	return p.grantDenied(accepted, file)
}

// ask prints question and reads a lowercase answer. Only a complete line
// answers: end of input is no.
func (p permCmd) ask(in *bufio.Reader, question string) (string, error) {
	if _, err := fmt.Fprint(p.env.Stdout, question); err != nil {
		return "", err
	}
	line, err := in.ReadString('\n')
	if errors.Is(err, io.EOF) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.ToLower(strings.TrimSpace(line)), nil
}

// grantDenied grants the accepted programs, one sudo call per duration. Each
// program is checked again right before: same file, still safe if it was.
func (p permCmd) grantDenied(accepted map[string][]deniedProgram, file string) error {
	for _, dur := range []string{"", "1h", "24h"} {
		var progs []deniedProgram
		for _, d := range accepted[dur] {
			if dev, ino, err := fileID(d.Exe); err != nil || dev != d.Dev || ino != d.Ino {
				p.warn("%s changed since it was listed; not granted", d.Exe)
				continue
			}
			if d.warning == "" && p.unsafe(d.Exe) != "" {
				p.warn("%s became replaceable since it was listed; not granted", d.Exe)
				continue
			}
			progs = append(progs, d)
		}
		if len(progs) == 0 {
			continue
		}
		if err := p.priv.Sudo(grantArgs(file, dur, progs, domain.Caps.CSV)); err != nil {
			return fmt.Errorf("grant failed (earlier durations, if any, were granted): %w", err)
		}
	}
	return nil
}
