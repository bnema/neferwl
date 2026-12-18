package launcher

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"bnema.dev/zerowrap"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

const (
	// promptDedupe is how long a prompt for one (exe, cap) silences the next.
	promptDedupe = 10 * time.Minute
	// promptsInFlight bounds the prompts shown at once; extra denials drop.
	promptsInFlight = 3
	// promptTimeout kills a notify-send or pkexec left unanswered.
	promptTimeout = 2 * time.Minute
	// promptExeRunes limits which paths can be shown and acted on.
	promptExeRunes = 200
	// neferwlBin is the path the polkit action allows pkexec to run.
	neferwlBin    = "/usr/bin/neferwl"
	promptSummary = "NeferWL blocked a program"
	longPathHint  = "Path too long to display safely; use `sudo neferwl permission add` in a terminal."
)

// writableWarning ends a notification whose executable a user can replace.
const writableWarning = "Warning: your user can modify this file; any program you run could take this permission."

// commandRunner finds and runs the prompt's helper programs.
type commandRunner interface {
	// LookPath resolves name in the PATH of env.
	LookPath(name string, env []string) (string, error)
	// Run runs path with args and env until it exits or ctx ends. exitCode
	// is the exit status of a process that exited; err reports a process
	// that could not start or did not exit by itself.
	Run(ctx context.Context, path string, args, env []string) (stdout string, exitCode int, err error)
}

// execRunner runs real processes.
type execRunner struct{}

func (execRunner) LookPath(name string, env []string) (string, error) {
	return childLookPath(name, env)
}

func (execRunner) Run(ctx context.Context, path string, args, env []string) (string, int, error) {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = env
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.Exited() {
		return string(out), exit.ExitCode(), nil
	}
	if err != nil {
		return string(out), -1, err
	}
	return string(out), 0, nil
}

// capPrompt describes a cap to the user. Grantable caps get grant buttons;
// the others only tell which command grants them.
type capPrompt struct {
	desc      string
	grantable bool
	// grant is the caps argument of the suggested command.
	grant string
}

var capPrompts = map[domain.Caps]capPrompt{
	domain.CapRead:        {desc: "read compositor state", grantable: true, grant: "read"},
	domain.CapAct:         {desc: "control windows", grantable: true, grant: "act"},
	domain.CapCapture:     {desc: "screen capture", grantable: true, grant: "capture"},
	domain.CapKeyboard:    {desc: "type as a virtual keyboard", grantable: true, grant: "keyboard"},
	domain.CapPointer:     {desc: "move and click as a virtual pointer", grantable: true, grant: "pointer"},
	domain.CapInputMethod: {desc: "act as an input method (sees text around the cursor)", grantable: true, grant: "input-method"},
	domain.CapClipboard:   {desc: "read and set the clipboard of every app", grantable: true, grant: "clipboard"},
	domain.CapWindows:     {desc: "list, focus and close windows and switch workspaces", grantable: true, grant: "windows"},
	domain.CapOutputs:     {desc: "output configuration and power", grantable: true, grant: "outputs"},
	domain.CapInput:       {grant: "input,admin"},
	domain.CapAdmin:       {grant: "admin"},
}

// PermissionPrompter turns permission denials into desktop notifications
// offering to grant the denied cap through pkexec.
type PermissionPrompter struct {
	log    zerowrap.Logger
	clock  ports.Clock
	runner commandRunner
	env    []string
}

type promptKey struct {
	exe string
	cap domain.Caps
}

// NewPermissionPrompter runs notify-send and pkexec with the child
// environment env, which carries the session bus address. A nil runner runs
// real processes.
func NewPermissionPrompter(log zerowrap.Logger, clock ports.Clock, runner commandRunner, env []string) *PermissionPrompter {
	if runner == nil {
		runner = execRunner{}
	}
	return &PermissionPrompter{log: log, clock: clock, runner: runner, env: append([]string(nil), env...)}
}

// Run prompts for each denial until ctx ends or denials closes, then waits
// for the prompts in flight, which ctx's end kills.
func (p *PermissionPrompter) Run(ctx context.Context, denials <-chan domain.PermissionDenial) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	slots := make(chan struct{}, promptsInFlight)
	shown := map[promptKey]time.Time{}
	notifySend := ""
	disabled := false
	for {
		var d domain.PermissionDenial
		select {
		case <-ctx.Done():
			return nil
		case denial, ok := <-denials:
			if !ok {
				return nil
			}
			d = denial
		}
		log := p.log.WithFields(map[string]any{"exe": d.Exe, "cap": strings.Join(d.Cap.Names(), ",")})
		if disabled {
			log.Info().Msg("permission denied; prompts are disabled")
			continue
		}
		if !promptableExe(d.Exe) {
			log.Info().Msg("permission denied; no prompt for this executable path")
			continue
		}
		info, ok := capPrompts[d.Cap]
		if !ok {
			log.Info().Msg("permission denied; no prompt for this cap")
			continue
		}
		now := p.clock.Now()
		key := promptKey{d.Exe, d.Cap}
		if last, ok := shown[key]; ok && now.Sub(last) < promptDedupe {
			log.Debug().Msg("permission denied; prompted recently")
			continue
		}
		if notifySend == "" {
			path, err := p.runner.LookPath("notify-send", p.env)
			if err != nil {
				log.Warn().Err(err).Msg("permission prompts disabled: notify-send not found")
				disabled = true
				continue
			}
			notifySend = path
		}
		select {
		case slots <- struct{}{}:
		default:
			log.Debug().Msg("permission denied; too many prompts shown")
			continue
		}
		for k, at := range shown {
			if now.Sub(at) >= promptDedupe {
				delete(shown, k)
			}
		}
		shown[key] = now
		wg.Go(func() {
			defer func() { <-slots }()
			p.prompt(ctx, log, notifySend, d, info)
		})
	}
}

// prompt shows one denial and grants the cap the user picks.
func (p *PermissionPrompter) prompt(ctx context.Context, log zerowrap.Logger, notifySend string, d domain.PermissionDenial, info capPrompt) {
	if utf8.RuneCountInString(d.Exe) > promptExeRunes {
		p.notify(ctx, log, notifySend, longPathHint)
		return
	}
	shown := notificationEscape(filepath.Base(d.Exe)) + " (" + notificationEscape(d.Exe) + ")"
	warning := ""
	if userWritable(d.Exe) {
		warning = "\n" + writableWarning
	}
	if !info.grantable {
		p.notify(ctx, log, notifySend, shown+" was blocked.\nRun: "+sudoHint(grantArgs(d.Exe, info.grant, ""))+warning)
		return
	}
	out, code, err := p.run(ctx, notifySend, []string{
		"--app-name=neferwl", "--wait",
		"-A", "1h=Allow for 1 hour",
		"-A", "24h=Allow for 24 hours",
		"-A", "always=Always allow",
		"--", promptSummary, shown + " was denied access to: " + info.desc + "." + warning,
	})
	if err != nil || code != 0 {
		if ctx.Err() == nil {
			log.Warn().Err(err).Int("exit_code", code).Msg("permission prompt failed")
		}
		return
	}
	action := strings.TrimSpace(out)
	switch action {
	case "1h", "24h", "always":
	case "":
		log.Debug().Msg("permission prompt dismissed")
		return
	default:
		log.Warn().Str("action", action).Msg("permission prompt returned an unknown action")
		return
	}
	args := grantArgs(d.Exe, info.grant, action)
	fallback := shown + " was blocked.\nCould not grant: run " + sudoHint(args) + warning
	pkexec, err := p.runner.LookPath("pkexec", p.env)
	if err != nil {
		log.Warn().Err(err).Msg("permission grant failed: pkexec not found")
		p.notify(ctx, log, notifySend, fallback)
		return
	}
	_, code, err = p.run(ctx, pkexec, args)
	switch {
	case ctx.Err() != nil:
	case err == nil && code == 0:
		log.Info().Msg("permission granted")
	case err == nil && code == 126:
		log.Debug().Msg("permission grant not authorized")
	default:
		log.Warn().Err(err).Int("exit_code", code).Msg("permission grant failed")
		p.notify(ctx, log, notifySend, fallback)
	}
}

// notify shows a notification without actions.
func (p *PermissionPrompter) notify(ctx context.Context, log zerowrap.Logger, notifySend, body string) {
	_, code, err := p.run(ctx, notifySend, []string{"--app-name=neferwl", "--", promptSummary, body})
	if (err != nil || code != 0) && ctx.Err() == nil {
		log.Warn().Err(err).Int("exit_code", code).Msg("permission notification failed")
	}
}

// run runs path with the child environment, killing it after promptTimeout.
func (p *PermissionPrompter) run(ctx context.Context, path string, args []string) (string, int, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	timer := p.clock.AfterFunc(promptTimeout, cancel)
	defer timer.Stop()
	return p.runner.Run(ctx, path, args, p.env)
}

// promptableExe checks whether exe can safely be displayed as notification text.
func promptableExe(exe string) bool {
	return filepath.IsAbs(exe) && utf8.ValidString(exe) && !strings.ContainsFunc(exe, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Bidi_Control, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r)
	})
}

var notificationReplacer = strings.NewReplacer(`\`, `\\`, "&", "&amp;", "<", "&lt;", ">", "&gt;")

// notificationEscape protects the body from both GLib's g_strcompress and markup interpretation.
func notificationEscape(s string) string { return notificationReplacer.Replace(s) }

func grantArgs(exe, caps, action string) []string {
	args := []string{neferwlBin, "permission", "add"}
	if action == "1h" || action == "24h" {
		args = append(args, "--for", action)
	}
	return append(args, "--", exe, caps)
}

func shellQuote(arg string) string { return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'" }

// sudoHint displays precisely the argument vector the privileged invocation uses.
func sudoHint(args []string) string {
	var cmd strings.Builder
	cmd.WriteString("sudo")
	for _, arg := range args {
		cmd.WriteByte(' ')
		cmd.WriteString(shellQuote(arg))
	}
	return notificationEscape(cmd.String())
}

// userWritable reports whether a non-root user can modify exe: exe or one
// of its directories is owned by a non-root user, or writable by group or
// others (a sticky directory excepted). Missing paths are skipped.
func userWritable(exe string) bool {
	for p := filepath.Clean(exe); ; p = filepath.Dir(p) {
		if fi, err := os.Stat(p); err == nil {
			st, ok := fi.Sys().(*syscall.Stat_t)
			sticky := fi.IsDir() && fi.Mode()&fs.ModeSticky != 0
			if ok && st.Uid != 0 || fi.Mode().Perm()&0o022 != 0 && !sticky {
				return true
			}
		}
		if p == "/" {
			return false
		}
	}
}
