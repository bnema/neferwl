package launcher

import (
	"container/list"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
	promptGroupWindow  = 3 * time.Second
	promptDedupe       = 10 * time.Minute
	promptDedupeLimit  = 256
	promptPendingLimit = 256
	promptRateLimit    = 6
	promptRateWindow   = time.Minute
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
	domain.CapRead:        {desc: "read compositor state", grantable: true},
	domain.CapAct:         {desc: "control windows", grantable: true},
	domain.CapCapture:     {desc: "screen capture", grantable: true},
	domain.CapKeyboard:    {desc: "type as a virtual keyboard", grantable: true},
	domain.CapPointer:     {desc: "move and click as a virtual pointer", grantable: true},
	domain.CapInputMethod: {desc: "act as an input method (sees text around the cursor)", grantable: true},
	domain.CapClipboard:   {desc: "read and set the clipboard of every app", grantable: true},
	domain.CapWindows:     {desc: "list, focus and close windows and switch workspaces", grantable: true},
	domain.CapOutputs:     {desc: "output configuration and power", grantable: true},
	domain.CapInput:       {grant: "input,admin"},
	domain.CapAdmin:       {grant: "admin"},
}

// PermissionPrompter turns permission denials into desktop notifications
// offering to grant the denied capabilities through pkexec.
type PermissionPrompter struct {
	log    zerowrap.Logger
	clock  ports.Clock
	runner commandRunner
	env    []string
}

type promptKey struct {
	exe      string
	dev, ino uint64
}

type promptGroup struct {
	key  promptKey
	caps domain.Caps
	due  time.Time
}

type promptHistoryEntry struct {
	key promptKey
	at  time.Time
}

// promptHistory keeps only the newest record for each identity, ordered by
// time shown rather than time of the last denial.
type promptHistory struct {
	shown map[promptKey]*list.Element
	order list.List
}

func (h *promptHistory) recent(key promptKey, now time.Time) bool {
	entry := h.shown[key]
	return entry != nil && now.Sub(entry.Value.(promptHistoryEntry).at) < promptDedupe
}

func (h *promptHistory) record(key promptKey, now time.Time) {
	if entry := h.shown[key]; entry != nil {
		entry.Value = promptHistoryEntry{key, now}
		h.order.MoveToBack(entry)
		return
	}
	if h.shown == nil {
		h.shown = make(map[promptKey]*list.Element)
	}
	if h.order.Len() == promptDedupeLimit {
		oldest := h.order.Remove(h.order.Front()).(promptHistoryEntry)
		delete(h.shown, oldest.key)
	}
	h.shown[key] = h.order.PushBack(promptHistoryEntry{key, now})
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

// Run collects denials by executable identity until ctx ends or denials
// closes, then discards pending groups and cancels prompts in flight.
func (p *PermissionPrompter) Run(ctx context.Context, denials <-chan domain.PermissionDenial) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	slots := make(chan struct{}, promptsInFlight)
	var history promptHistory
	recent := make([]time.Time, 0, promptRateLimit)
	pending := make(map[promptKey]*promptGroup)
	var queue list.List // groups are appended in deadline order
	var timer ports.Timer
	var tick <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	arm := func(delay time.Duration) {
		if timer == nil {
			timer = p.clock.NewTimer(delay)
		} else {
			timer.Reset(delay)
		}
		tick = timer.C()
	}
	notifySend := ""
	disabled := false
	show := func(group promptGroup, now time.Time) {
		log := p.log.WithFields(map[string]any{"exe": group.key.exe, "cap": strings.Join(group.caps.Names(), ",")})
		if disabled || ctx.Err() != nil {
			return
		}
		for len(recent) > 0 && now.Sub(recent[0]) >= promptRateWindow {
			recent = slices.Delete(recent, 0, 1)
		}
		if len(recent) >= promptRateLimit {
			log.Debug().Msg("permission denied; prompt rate limit reached")
			return
		}
		if notifySend == "" {
			path, err := p.runner.LookPath("notify-send", p.env)
			if err != nil {
				log.Warn().Err(err).Msg("permission prompts disabled: notify-send not found")
				disabled = true
				return
			}
			notifySend = path
		}
		select {
		case slots <- struct{}{}:
		default:
			log.Debug().Msg("permission denied; too many prompts shown")
			return
		}
		history.record(group.key, now)
		recent = append(recent, now)
		wg.Go(func() {
			defer func() { <-slots }()
			p.prompt(ctx, log, notifySend, group.key.exe, group.caps)
		})
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick:
			tick = nil
			now := p.clock.Now()
			for queue.Len() != 0 {
				front := queue.Front()
				group := front.Value.(*promptGroup)
				if group.due.After(now) {
					arm(group.due.Sub(now))
					break
				}
				queue.Remove(front)
				delete(pending, group.key)
				show(*group, now)
			}
		case d, ok := <-denials:
			if !ok {
				return nil
			}
			log := p.log.WithFields(map[string]any{"exe": d.Exe, "cap": strings.Join(d.Cap.Names(), ",")})
			switch {
			case d.Dev == 0 || d.Ino == 0:
				log.Info().Msg("permission denied; no prompt without executable identity")
				continue
			case disabled:
				log.Info().Msg("permission denied; prompts are disabled")
				continue
			case !promptableExe(d.Exe):
				log.Info().Msg("permission denied; no prompt for this executable path")
				continue
			}
			if _, ok := capPrompts[d.Cap]; !ok {
				log.Info().Msg("permission denied; no prompt for this cap")
				continue
			}
			now := p.clock.Now()
			key := promptKey{d.Exe, d.Dev, d.Ino}
			if history.recent(key, now) {
				log.Debug().Msg("permission denied; prompted recently")
				continue
			}
			if group := pending[key]; group != nil {
				group.caps |= d.Cap
				continue
			}
			if len(pending) >= promptPendingLimit {
				log.Debug().Msg("permission denied; too many pending prompt groups")
				continue
			}
			group := &promptGroup{key: key, caps: d.Cap, due: now.Add(promptGroupWindow)}
			pending[key] = group
			queue.PushBack(group)
			if tick == nil {
				arm(promptGroupWindow)
			}
		}
	}
}

// prompt shows one group and grants its grantable caps together.
func (p *PermissionPrompter) prompt(ctx context.Context, log zerowrap.Logger, notifySend, exe string, denied domain.Caps) {
	if utf8.RuneCountInString(exe) > promptExeRunes {
		p.notify(ctx, log, notifySend, longPathHint)
		return
	}
	shown := notificationEscape(filepath.Base(exe)) + " (" + notificationEscape(exe) + ")"
	warning := ""
	if userWritable(exe) {
		warning = "\n" + writableWarning
	}
	var grantable domain.Caps
	var descriptions []string
	for cap := domain.Caps(1); cap != 0; cap <<= 1 {
		if info, ok := capPrompts[cap]; denied&cap != 0 && ok && info.grantable {
			grantable |= cap
			descriptions = append(descriptions, info.desc)
		}
	}
	manual := ""
	if denied&domain.CapInput != 0 {
		manual = capPrompts[domain.CapInput].grant
	} else if denied&domain.CapAdmin != 0 {
		manual = capPrompts[domain.CapAdmin].grant
	}
	manualHint := ""
	if manual != "" {
		manualHint = "\nFor other denied permissions, run: " + sudoHint(grantArgs(exe, manual, ""))
	}
	if grantable == 0 {
		p.notify(ctx, log, notifySend, shown+" was blocked.\nRun: "+sudoHint(grantArgs(exe, manual, ""))+warning)
		return
	}
	desc := " " + descriptions[0] + "."
	if len(descriptions) > 1 {
		desc = "\n• " + strings.Join(descriptions, "\n• ")
	}
	out, code, err := p.run(ctx, notifySend, []string{
		"--app-name=neferwl", "--wait",
		"-A", "1h=Allow for 1 hour",
		"-A", "24h=Allow for 24 hours",
		"-A", "always=Always allow",
		"--", promptSummary, shown + " was denied access to:" + desc + warning + manualHint,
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
	args := grantArgs(exe, strings.Join(grantable.Names(), ","), action)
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
