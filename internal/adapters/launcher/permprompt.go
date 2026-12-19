package launcher

import (
	"container/list"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"bnema.dev/zerowrap"
	"github.com/bnema/neferwl/internal/adapters/permissions"
	"github.com/bnema/neferwl/internal/domain"
	"github.com/bnema/neferwl/internal/ports"
)

const (
	promptGroupWindow = 3 * time.Second
	// promptStartupWindow delays prompts after start so programs launched
	// with the session share one notification.
	promptStartupWindow = 10 * time.Second
	promptDedupe        = 10 * time.Minute
	promptDedupeLimit   = 256
	promptPendingLimit  = 256
	promptRateLimit     = 6
	promptRateWindow    = time.Minute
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
	Resolve(name string) (string, error)
	// Run returns an exit status for a process that exited, or an error
	// for a failed start or abnormal termination. Nil stdout discards it.
	Run(ctx context.Context, path string, args, env []string, stdout io.Writer) (exitCode int, err error)
}

// execRunner runs real processes.
type execRunner struct{}

func (execRunner) Resolve(name string) (string, error) {
	if name != "notify-send" && name != "pkexec" {
		return "", fs.ErrNotExist
	}
	for _, dir := range [...]string{"/usr/bin", "/bin", "/usr/local/bin"} {
		path := filepath.Join(dir, name)
		if trustedHelper(path) {
			return path, nil
		}
	}
	return "", fs.ErrNotExist
}

// trustedHelper checks every component, including symlinks and their target
// chains. Linux symlink permission bits are not meaningful; ownership and
// the containing directory's permissions protect the link itself.
func trustedHelper(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	dir := "/"
	info, err := os.Lstat(dir)
	if err != nil || !rootOwned(info) || info.Mode().Perm()&0o022 != 0 {
		return false
	}
	parts := strings.Split(path[1:], "/")
	links := 0
	for len(parts) != 0 {
		part := parts[0]
		parts = parts[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			dir = filepath.Dir(dir)
			continue
		}
		next := filepath.Join(dir, part)
		info, err := os.Lstat(next)
		if err != nil || !rootOwned(info) {
			return false
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			links++
			if links > 40 {
				return false
			}
			target, err := os.Readlink(next)
			if err != nil {
				return false
			}
			if filepath.IsAbs(target) {
				dir = "/"
			}
			parts = append(strings.Split(target, "/"), parts...)
			continue
		}
		if info.Mode().Perm()&0o022 != 0 {
			return false
		}
		if len(parts) == 0 {
			return info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
		}
		if !info.IsDir() {
			return false
		}
		dir = next
	}
	return false
}

func rootOwned(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == 0
}

func (execRunner) Run(ctx context.Context, path string, args, env []string, stdout io.Writer) (int, error) {
	if !filepath.IsAbs(path) {
		return -1, errors.New("permission helper path must be absolute")
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = env
	cmd.Stdout = stdout
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.Exited() {
		return exit.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}

const promptOutputLimit = 64

var errPromptOutputTooLong = errors.New("permission prompt output exceeded 64 bytes")

type promptOutput struct {
	buf      [promptOutputLimit]byte
	n        int
	overflow bool
}

func (o *promptOutput) Write(p []byte) (int, error) {
	n := copy(o.buf[o.n:], p)
	o.n += n
	if n < len(p) {
		o.overflow = true
		return n, errPromptOutputTooLong
	}
	return n, nil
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
	domain.CapInputMethod: {desc: "act as an input method: read text around the cursor and intercept keyboard input", grantable: true},
	domain.CapClipboard:   {desc: "read and set the clipboard of every app", grantable: true},
	domain.CapWindows:     {desc: "list, focus and close windows and switch workspaces", grantable: true},
	domain.CapOutputs:     {desc: "output configuration and power", grantable: true},
	domain.CapInput:       {grant: "input,admin"},
	domain.CapAdmin:       {grant: "admin"},
}

// PermissionPrompter turns permission denials into desktop notifications
// offering to grant the denied capabilities through pkexec.
type PermissionPrompter struct {
	log         zerowrap.Logger
	clock       ports.Clock
	runner      commandRunner
	env         []string
	security    ports.SessionSecurity
	executables promptExecutables
	// startupWindow is promptStartupWindow outside tests.
	startupWindow time.Duration
}

type promptKey struct {
	exe      string
	dev, ino uint64
}

type promptGroup struct {
	key      promptKey
	caps     domain.Caps
	due      time.Time
	security domain.SecurityState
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
func NewPermissionPrompter(log zerowrap.Logger, clock ports.Clock, runner commandRunner, env []string, security ports.SessionSecurity) *PermissionPrompter {
	if runner == nil {
		runner = execRunner{}
	}
	return &PermissionPrompter{log: log, clock: clock, runner: runner, env: append([]string(nil), env...), security: security, executables: diskPromptExecutables{}, startupWindow: promptStartupWindow}
}

func (p *PermissionPrompter) securityState() domain.SecurityState {
	if p.security == nil {
		return domain.SecurityState{}
	}
	return p.security.Snapshot()
}

func (p *PermissionPrompter) admitted(expected domain.SecurityState) bool {
	return !expected.Protected && p.securityState() == expected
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
	pending := make(map[promptKey]*list.Element)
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
	var pkexecMissing sync.Once
	// Denials before startupEnd wait for it, so programs started with the
	// session share one notification.
	startupEnd := p.clock.Now().Add(p.startupWindow)
	// show displays every group that became due together in one notification.
	show := func(due []promptGroup, now time.Time) {
		var batch []promptGroup
		for _, group := range due {
			if disabled || ctx.Err() != nil || !p.admitted(group.security) {
				continue
			}
			if !p.matchesIdentity(group.key) {
				gl := p.groupLog(group)
				gl.Warn().Msg("permission prompt dropped: executable identity changed or could not be verified")
				continue
			}
			batch = append(batch, group)
		}
		if len(batch) == 0 {
			return
		}
		log := p.groupLog(batch[0])
		if len(batch) > 1 {
			log = p.log.WithField("programs", len(batch))
		}
		for len(recent) > 0 && now.Sub(recent[0]) >= promptRateWindow {
			recent = slices.Delete(recent, 0, 1)
		}
		if len(recent) >= promptRateLimit {
			log.Debug().Msg("permission denied; prompt rate limit reached")
			return
		}
		if notifySend == "" {
			path, err := p.runner.Resolve("notify-send")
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
		for _, group := range batch {
			history.record(group.key, now)
		}
		recent = append(recent, now)
		wg.Go(func() {
			defer func() { <-slots }()
			if len(batch) == 1 {
				p.prompt(ctx, log, notifySend, batch[0], &pkexecMissing)
				return
			}
			p.promptMany(ctx, log, notifySend, batch, &pkexecMissing)
		})
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick:
			tick = nil
			now := p.clock.Now()
			var due []promptGroup
			for queue.Len() != 0 {
				front := queue.Front()
				group := front.Value.(*promptGroup)
				if group.due.After(now) {
					arm(group.due.Sub(now))
					break
				}
				queue.Remove(front)
				delete(pending, group.key)
				due = append(due, *group)
			}
			show(due, now)
		case d, ok := <-denials:
			if !ok {
				return nil
			}
			security := p.securityState()
			if security.Protected {
				continue
			}
			log := p.log.WithFields(map[string]any{"exe": escapedPromptPath(filepath.Base(d.Exe)), "cap": strings.Join(d.Cap.Names(), ",")})
			log.Debug().Str("path", escapedPromptPath(d.Exe)).Msg("permission denied")
			switch {
			case d.Dev == 0 || d.Ino == 0:
				log.Info().Msg("permission denied; no prompt without executable identity")
				continue
			case disabled:
				log.Info().Msg("permission denied; prompts are disabled")
				continue
			case !promptableExe(d.Exe) || permissions.ValidExe(d.Exe) != nil:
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
			if entry := pending[key]; entry != nil {
				group := entry.Value.(*promptGroup)
				if group.security == security {
					group.caps |= d.Cap
					continue
				}
				queue.Remove(entry)
				delete(pending, key)
			}
			if len(pending) >= promptPendingLimit {
				log.Debug().Msg("permission denied; too many pending prompt groups")
				continue
			}
			due := now.Add(promptGroupWindow)
			if due.Before(startupEnd) {
				due = startupEnd
			}
			group := &promptGroup{key: key, caps: d.Cap, due: due, security: security}
			pending[key] = queue.PushBack(group)
			if tick == nil {
				arm(due.Sub(now))
			}
		}
	}
}

// prompt shows one group and grants its grantable caps together.
func (p *PermissionPrompter) prompt(ctx context.Context, log zerowrap.Logger, notifySend string, group promptGroup, pkexecMissing *sync.Once) {
	exe, denied, security := group.key.exe, group.caps, group.security
	if utf8.RuneCountInString(exe) > promptExeRunes {
		p.notify(ctx, log, security, notifySend, longPathHint)
		return
	}
	shown := notificationEscape(filepath.Base(exe)) + " (" + notificationEscape(exe) + ")"
	warning := ""
	trust, _ := p.executables.Trust(exe)
	switch trust {
	case trustNonCanonical:
		warning = "\nWarning: the executable path could not be verified as canonical; no automatic grant was offered."
	case permissions.TrustReplaceable:
		warning = "\n" + writableWarning
	case permissions.TrustTrusted:
	default:
		p.notify(ctx, log, security, notifySend, shown+" was blocked. The executable could not be verified; no grant was offered.")
		return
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
		manualHint = "\nFor other denied permissions, run: " + sudoHint(grantArgs(group.key, manual, ""))
	}
	if grantable == 0 {
		p.notify(ctx, log, security, notifySend, shown+" was blocked.\nRun: "+sudoHint(grantArgs(group.key, manual, ""))+warning)
		return
	}
	desc := " " + descriptions[0] + "."
	if len(descriptions) > 1 {
		desc = "\n• " + strings.Join(descriptions, "\n• ")
	}
	if trust == trustNonCanonical {
		p.notify(ctx, log, security, notifySend, shown+" was denied access to:"+desc+warning+
			"\nRun: "+sudoHint(grantArgs(group.key, strings.Join(grantable.Names(), ","), ""))+manualHint)
		return
	}
	var out promptOutput
	code, err := p.run(ctx, security, notifySend, []string{
		"--app-name=neferwl", "--wait",
		"-A", "1h=Allow for 1 hour",
		"-A", "24h=Allow for 24 hours",
		"-A", "always=Always allow",
		"--", promptSummary, shown + " was denied access to:" + desc + warning + manualHint,
	}, &out)
	if out.overflow {
		err = errPromptOutputTooLong
	}
	if errors.Is(err, errPromptStale) {
		return
	}
	if err != nil || code != 0 {
		if ctx.Err() == nil {
			log.Warn().Err(err).Int("exit_code", code).Msg("permission prompt failed")
		}
		return
	}
	action := strings.TrimSpace(string(out.buf[:out.n]))
	switch action {
	case "1h", "24h", "always":
	case "":
		log.Debug().Msg("permission prompt dismissed")
		return
	default:
		log.Warn().Msg("permission prompt returned an unknown action")
		return
	}
	args := grantArgs(group.key, strings.Join(grantable.Names(), ","), action)
	fallback := shown + " was blocked.\n" + grantFailedHint + sudoHint(args) + warning
	pkexec, err := p.runner.Resolve("pkexec")
	if !p.admitted(security) || ctx.Err() != nil {
		return
	}
	if !p.matchesIdentity(group.key) {
		log.Warn().Msg("permission grant dropped: executable identity changed or could not be verified")
		return
	}
	if !p.retainsTrust(exe, trust) {
		log.Warn().Msg("permission grant dropped: executable trust deteriorated")
		return
	}
	if err != nil {
		pkexecMissing.Do(func() { log.Warn().Err(err).Msg("permission grant failed: pkexec not found") })
		p.notify(ctx, log, security, notifySend, fallback)
		return
	}
	code, err = p.run(ctx, security, pkexec, args, nil)
	switch {
	case ctx.Err() != nil || errors.Is(err, errPromptStale):
	case err == nil && code == 0:
		log.Info().Msg("permission granted")
	case err == nil && code == 126:
		log.Debug().Msg("permission grant not authorized")
	default:
		logGrantFailure(log, err, code)
		if p.retainsTrust(exe, trust) && p.matchesIdentity(group.key) {
			p.notify(ctx, log, security, notifySend, fallback)
		}
	}
}

// grantFailedHint starts the fallback shown when pkexec fails. pkexec exits
// 127 both when authorization is refused and when no polkit authentication
// agent runs in the session.
const grantFailedHint = "Could not grant. Is a polkit authentication agent running? Run: "

func logGrantFailure(log zerowrap.Logger, err error, code int) {
	ev := log.Warn().Err(err).Int("exit_code", code)
	if err == nil && code == 127 {
		ev = ev.Str("hint", "no polkit authentication agent, or authorization refused")
	}
	ev.Msg("permission grant failed")
}

func (p *PermissionPrompter) groupLog(group promptGroup) zerowrap.Logger {
	return p.log.WithFields(map[string]any{"exe": escapedPromptPath(filepath.Base(group.key.exe)), "cap": strings.Join(group.caps.Names(), ",")})
}

// batchEntry is one program of a grouped notification.
type batchEntry struct {
	group     promptGroup
	trust     permissions.Trust
	grantable domain.Caps
}

// promptMany shows several blocked programs in one notification. Its buttons
// grant every trusted program at once through a single pkexec call.
func (p *PermissionPrompter) promptMany(ctx context.Context, log zerowrap.Logger, notifySend string, groups []promptGroup, pkexecMissing *sync.Once) {
	security := groups[0].security
	var body strings.Builder
	var hints []string
	var offered []batchEntry
	for _, group := range groups {
		exe := group.key.exe
		if utf8.RuneCountInString(exe) > promptExeRunes {
			hints = append(hints, longPathHint)
			continue
		}
		shown := notificationEscape(filepath.Base(exe)) + " (" + notificationEscape(exe) + ")"
		trust, _ := p.executables.Trust(exe)
		var grantable domain.Caps
		var descriptions []string
		for cap := domain.Caps(1); cap != 0; cap <<= 1 {
			if info, ok := capPrompts[cap]; group.caps&cap != 0 && ok && info.grantable {
				grantable |= cap
				descriptions = append(descriptions, info.desc)
			}
		}
		manual := ""
		if group.caps&domain.CapInput != 0 {
			manual = capPrompts[domain.CapInput].grant
		} else if group.caps&domain.CapAdmin != 0 {
			manual = capPrompts[domain.CapAdmin].grant
		}
		line := "\n• " + shown
		if len(descriptions) != 0 {
			line += ": " + strings.Join(descriptions, ", ")
		}
		switch trust {
		case permissions.TrustTrusted:
		case permissions.TrustReplaceable:
			line += " (your user can modify this file)"
		case trustNonCanonical:
			line += " (path not canonical, not granted by the buttons)"
			if grantable != 0 {
				hints = append(hints, sudoHint(grantArgs(group.key, strings.Join(grantable.Names(), ","), "")))
			}
			grantable = 0
		default:
			line += " (could not be verified, not granted)"
			grantable = 0
		}
		if manual != "" {
			hints = append(hints, sudoHint(grantArgs(group.key, manual, "")))
		}
		body.WriteString(line)
		if grantable != 0 {
			offered = append(offered, batchEntry{group, trust, grantable})
		}
	}
	text := strconv.Itoa(len(groups)) + " programs were denied access:" + body.String()
	for _, hint := range hints {
		text += "\nRun: " + hint
	}
	if len(offered) == 0 {
		p.notify(ctx, log, security, notifySend, text)
		return
	}
	if len(offered) < len(groups) {
		text += "\nThe buttons grant only the programs without a Run line."
	}
	var out promptOutput
	code, err := p.run(ctx, security, notifySend, []string{
		"--app-name=neferwl", "--wait",
		"-A", "1h=Allow all for 1 hour",
		"-A", "24h=Allow all for 24 hours",
		"-A", "always=Always allow all",
		"--", promptSummary, text,
	}, &out)
	if out.overflow {
		err = errPromptOutputTooLong
	}
	if errors.Is(err, errPromptStale) {
		return
	}
	if err != nil || code != 0 {
		if ctx.Err() == nil {
			log.Warn().Err(err).Int("exit_code", code).Msg("permission prompt failed")
		}
		return
	}
	action := strings.TrimSpace(string(out.buf[:out.n]))
	switch action {
	case "1h", "24h", "always":
	case "":
		log.Debug().Msg("permission prompt dismissed")
		return
	default:
		log.Warn().Msg("permission prompt returned an unknown action")
		return
	}
	pkexec, resolveErr := p.runner.Resolve("pkexec")
	if !p.admitted(security) || ctx.Err() != nil {
		return
	}
	var keys []promptKey
	var caps []string
	for _, entry := range offered {
		if !p.matchesIdentity(entry.group.key) {
			gl := p.groupLog(entry.group)
			gl.Warn().Msg("permission grant dropped: executable identity changed or could not be verified")
			continue
		}
		if !p.retainsTrust(entry.group.key.exe, entry.trust) {
			gl := p.groupLog(entry.group)
			gl.Warn().Msg("permission grant dropped: executable trust deteriorated")
			continue
		}
		keys = append(keys, entry.group.key)
		caps = append(caps, strings.Join(entry.grantable.Names(), ","))
	}
	if len(keys) == 0 {
		return
	}
	args := grantManyArgs(keys, caps, action)
	fallback := "Programs were blocked.\n" + grantFailedHint + sudoHint(args)
	if resolveErr != nil {
		pkexecMissing.Do(func() { log.Warn().Err(resolveErr).Msg("permission grant failed: pkexec not found") })
		p.notify(ctx, log, security, notifySend, fallback)
		return
	}
	code, err = p.run(ctx, security, pkexec, args, nil)
	switch {
	case ctx.Err() != nil || errors.Is(err, errPromptStale):
	case err == nil && code == 0:
		log.Info().Msg("permission granted")
	case err == nil && code == 126:
		log.Debug().Msg("permission grant not authorized")
	default:
		logGrantFailure(log, err, code)
		p.notify(ctx, log, security, notifySend, fallback)
	}
}

// notify shows a notification without actions.
func (p *PermissionPrompter) notify(ctx context.Context, log zerowrap.Logger, security domain.SecurityState, notifySend, body string) {
	code, err := p.run(ctx, security, notifySend, []string{"--app-name=neferwl", "--", promptSummary, body}, nil)
	if (err != nil || code != 0) && ctx.Err() == nil && !errors.Is(err, errPromptStale) {
		log.Warn().Err(err).Int("exit_code", code).Msg("permission notification failed")
	}
}

var errPromptStale = errors.New("permission prompt security epoch changed")

// run runs path with the child environment, killing it after promptTimeout.
func (p *PermissionPrompter) run(ctx context.Context, security domain.SecurityState, path string, args []string, stdout io.Writer) (int, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	timer := p.clock.AfterFunc(promptTimeout, cancel)
	defer timer.Stop()
	if !p.admitted(security) {
		return -1, errPromptStale
	}
	return p.runner.Run(ctx, path, args, p.env, stdout)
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

func grantArgs(key promptKey, caps, action string) []string {
	args := []string{neferwlBin, "permission", "add"}
	if action == "1h" || action == "24h" {
		args = append(args, "--for", action)
	}
	args = append(args, "--expect-id", strconv.FormatUint(key.dev, 10)+":"+strconv.FormatUint(key.ino, 10))
	return append(args, "--", key.exe, caps)
}

// grantManyArgs grants caps[i] to keys[i] in one privileged call.
func grantManyArgs(keys []promptKey, caps []string, action string) []string {
	args := []string{neferwlBin, "permission", "add"}
	if action == "1h" || action == "24h" {
		args = append(args, "--for", action)
	}
	for _, key := range keys {
		args = append(args, "--expect-id", strconv.FormatUint(key.dev, 10)+":"+strconv.FormatUint(key.ino, 10))
	}
	args = append(args, "--")
	for i, key := range keys {
		args = append(args, key.exe, caps[i])
	}
	return args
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

// escapedPromptPath preserves printable text and visibly escapes controls,
// formatting characters and malformed UTF-8 before logging.
func escapedPromptPath(path string) string {
	quoted := strconv.QuoteToGraphic(path)
	return quoted[1 : len(quoted)-1]
}

func (p *PermissionPrompter) matchesIdentity(key promptKey) bool {
	dev, ino, ok := p.executables.Identity(key.exe)
	return ok && dev == key.dev && ino == key.ino
}

type promptExecutables interface {
	Trust(path string) (permissions.Trust, string)
	Identity(path string) (dev, ino uint64, ok bool)
}

// trustNonCanonical is a launcher-only verdict: offer a terminal hint, never buttons.
const trustNonCanonical permissions.Trust = -1

func (p *PermissionPrompter) retainsTrust(exe string, initial permissions.Trust) bool {
	current, _ := p.executables.Trust(exe)
	return current == permissions.TrustTrusted ||
		current == permissions.TrustReplaceable && initial == permissions.TrustReplaceable
}

type diskPromptExecutables struct{}

func (diskPromptExecutables) Trust(path string) (permissions.Trust, string) {
	if resolved, err := filepath.EvalSymlinks(path); err != nil || resolved != path {
		return trustNonCanonical, "executable path is not verifiably canonical"
	}
	return permissions.ExeTrust(path)
}

func (diskPromptExecutables) Identity(path string) (uint64, uint64, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return 0, 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(st.Dev), st.Ino, true
}
