package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/bnema/neferwl/internal/adapters/permissions"
	"github.com/bnema/neferwl/internal/domain"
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
	for i, d := range progs {
		caps := d.grantable | d.manual
		if _, err := fmt.Fprintf(p.env.Stdout, "%d. %s (%s): %s\n", i+1, displayPath(filepath.Base(d.Exe)), displayPath(d.Exe), strings.Join(caps.Names(), ",")); err != nil {
			return err
		}
		if d.warning != "" {
			if _, err := fmt.Fprintf(p.env.Stdout, "   warning: %s\n", displayPath(d.warning)); err != nil {
				return err
			}
		}
		if d.manual != 0 {
			if _, err := fmt.Fprintf(p.env.Stdout, "   %s is granted only by hand: sudo neferwl permission add -- %s %s\n", strings.Join(d.manual.Names(), ","), shellJoin([]string{d.Exe}), manualCaps(d.manual)); err != nil {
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
		if trust, msg := permissions.ExeTrustOwnedBy(d.Exe, p.priv.ExeOwner()); trust != permissions.TrustTrusted {
			prog.warning = msg
		}
		out = append(out, prog)
	}
	return out
}

// manualCaps is the caps argument that grants c by hand: input needs admin.
func manualCaps(c domain.Caps) string {
	if c&domain.CapInput != 0 {
		c |= domain.CapAdmin
	}
	return strings.Join(c.Names(), ",")
}

// durations are the answers that grant, and their --for value.
var durations = map[string]string{"a": "", "always": "", "1": "1h", "1h": "1h", "24": "24h", "24h": "24h"}

// offer asks how to grant progs, at once or one by one, and grants the
// accepted ones in a single sudo call.
func (p permCmd) offer(progs []deniedProgram, file string) error {
	in := bufio.NewReader(p.env.Stdin)
	var safe []deniedProgram
	for _, d := range progs {
		if d.grantable != 0 && d.warning == "" {
			safe = append(safe, d)
		}
	}
	accepted := map[string][]deniedProgram{}
	all := "Allow all"
	if len(safe) < len(progs) {
		all = "Allow the " + strconv.Itoa(len(safe)) + " without warning"
	}
	if len(safe) > 0 {
		answer, err := p.ask(in, all+"? [a]lways, [1]h, [24]h, [c]hoose one by one, [N]o: ")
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
	for _, d := range progs {
		if d.grantable == 0 {
			continue
		}
		answer, err := p.ask(in, fmt.Sprintf("Allow %s %s? [a]lways, [1]h, [24]h, [N]o: ", displayPath(d.Exe), strings.Join(d.grantable.Names(), ",")))
		if err != nil {
			return err
		}
		if dur, ok := durations[answer]; ok {
			accepted[dur] = append(accepted[dur], d)
		}
	}
	return p.grantDenied(accepted, file)
}

// ask prints question and reads a lowercase answer; end of input is no.
func (p permCmd) ask(in *bufio.Reader, question string) (string, error) {
	if _, err := fmt.Fprint(p.env.Stdout, question); err != nil {
		return "", err
	}
	line, err := in.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.ToLower(strings.TrimSpace(line)), nil
}

// grantDenied grants the accepted programs, one sudo call per duration, each
// pinned to the file identity that was refused.
func (p permCmd) grantDenied(accepted map[string][]deniedProgram, file string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	for _, dur := range []string{"", "1h", "24h"} {
		progs := accepted[dur]
		if len(progs) == 0 {
			continue
		}
		args := []string{self, "permission", "add"}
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
			args = append(args, d.Exe, strings.Join(d.grantable.Names(), ","))
		}
		if err := p.priv.Sudo(args); err != nil {
			return fmt.Errorf("grant failed: %w", err)
		}
	}
	return nil
}
