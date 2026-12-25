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
	// promptBatchMax bounds the programs of one notification, and so its size.
	promptBatchMax = 8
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
	// promptTimeout kills a pkexec or plain notify-send left unanswered.
	promptTimeout = 2 * time.Minute
	// promptAnswerTimeout frees the slot of a prompt that stays on screen
	// unanswered, e.g. when the notification daemon died.
	promptAnswerTimeout = 12 * time.Hour
	// promptExeRunes limits which paths can be shown and acted on.
	promptExeRunes = 200
	// neferwlBin is the path the polkit action allows pkexec to run.
	neferwlBin   = "/usr/bin/neferwl"
	longPathHint = "Path too long to display safely; use `sudo neferwl permission add` in a terminal."
	// shortPathRunes is about one line of a notification.
	shortPathRunes = 36
)

const (
	// writableWarning marks an executable a user can replace.
	writableWarning = "⚠ This file can be replaced without root rights."
	// unverifiedPathWarning marks a path that is not its canonical file.
	unverifiedPathWarning = "⚠ This path could not be verified: allow it only from a terminal."
)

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
		if permissions.TrustedHelper(path) {
			return path, nil
		}
	}
	return "", fs.ErrNotExist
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

// manualCaps have no grant button: only a typed command grants them.
const manualCaps = domain.CapInput | domain.CapAdmin

// capLabels names each cap in titles ("Clipboard access blocked").
var capLabels = map[domain.Caps]string{
	domain.CapRead:        "compositor state access",
	domain.CapAct:         "window control",
	domain.CapInput:       "input injection",
	domain.CapCapture:     "screen capture",
	domain.CapAdmin:       "administrative access",
	domain.CapKeyboard:    "virtual keyboard",
	domain.CapPointer:     "virtual pointer",
	domain.CapInputMethod: "input method",
	domain.CapClipboard:   "clipboard access",
	domain.CapWindows:     "window management",
	domain.CapOutputs:     "display settings access",
}

// PermissionPrompter turns permission denials into desktop notifications
// offering to grant the denied capabilities through pkexec.
type PermissionPrompter struct {
	log         zerowrap.Logger
	clock       ports.Clock
	runner      commandRunner
	env         []string
	home        string // shown as ~; empty when unknown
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
	home := ""
	for _, kv := range env {
		if dir, ok := strings.CutPrefix(kv, "HOME="); ok && filepath.IsAbs(dir) && filepath.Clean(dir) != "/" {
			home = filepath.Clean(dir)
		}
	}
	return &PermissionPrompter{log: log, clock: clock, runner: runner, env: append([]string(nil), env...), home: home, security: security, executables: diskPromptExecutables{}, startupWindow: promptStartupWindow}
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
	// start shows batch in a worker when a slot is free.
	start := func(batch []promptGroup, now time.Time) {
		var log zerowrap.Logger
		if len(batch) == 1 {
			log = p.groupLog(batch[0])
		} else {
			log = p.log.WithField("programs", len(batch))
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
	// show displays the groups that became due together: one notification
	// per promptBatchMax programs, each charged as one prompt.
	show := func(due []promptGroup, now time.Time) {
		for len(recent) > 0 && now.Sub(recent[0]) >= promptRateWindow {
			recent = slices.Delete(recent, 0, 1)
		}
		batch := due[:0]
		for _, group := range due {
			if disabled || ctx.Err() != nil || !p.admitted(group.security) {
				continue
			}
			if len(recent) >= promptRateLimit {
				gl := p.groupLog(group)
				gl.Debug().Msg("permission denied; prompt rate limit reached")
				continue
			}
			if !p.matchesIdentity(group.key) {
				gl := p.groupLog(group)
				gl.Warn().Msg("permission prompt dropped: executable identity changed or could not be verified")
				continue
			}
			batch = append(batch, group)
			if len(batch) < promptBatchMax {
				continue
			}
			start(batch, now)
			batch = due[len(due):] // a fresh slice: the worker owns the last one
		}
		if len(batch) != 0 {
			start(batch, now)
		}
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
			log := p.log.WithFields(map[string]any{"exe": escapedPromptPath(filepath.Base(d.Exe)), "cap": d.Cap.CSV()})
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
			if _, ok := capLabels[d.Cap]; !ok {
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

// promptEntry is what a notification can offer for one group.
type promptEntry struct {
	group promptGroup
	path  string // short and escaped
	trust permissions.Trust
	// grantable are the denied caps buttons may grant.
	grantable domain.Caps
	// manual names the caps only a terminal command grants; empty for none.
	manual string
}

func (p *PermissionPrompter) entry(group promptGroup) promptEntry {
	exe := group.key.exe
	e := promptEntry{group: group, path: notificationEscape(shortPath(exe, p.home)), trust: p.executables.Trust(exe), grantable: group.caps &^ manualCaps}
	if group.caps&domain.CapInput != 0 {
		e.manual = manualCaps.CSV()
	} else if group.caps&domain.CapAdmin != 0 {
		e.manual = domain.CapAdmin.CSV()
	}
	return e
}

// request says what the program asked for, then where its file is.
func (e promptEntry) request() string {
	var b strings.Builder
	b.WriteString(notificationEscape(filepath.Base(e.group.key.exe)))
	b.WriteString(" wants to")
	if descs := e.group.caps.Descriptions(); len(descs) == 1 {
		b.WriteString(" " + descs[0] + ".")
	} else {
		b.WriteString(":")
		for _, desc := range e.grantable.Descriptions() {
			b.WriteString("\n• " + desc)
		}
		for _, desc := range (e.group.caps & manualCaps).Descriptions() {
			b.WriteString("\n• " + desc)
			if e.grantable != 0 {
				b.WriteString(" (terminal only)")
			}
		}
	}
	b.WriteString("\n" + e.path)
	return b.String()
}

// capsLabel names caps as the start of a sentence.
func capsLabel(caps domain.Caps) string {
	var labels []string
	for cap := domain.Caps(1); cap != 0; cap <<= 1 {
		if label := capLabels[cap]; caps&cap != 0 && label != "" {
			labels = append(labels, label)
		}
	}
	label := strings.Join(labels, ", ")
	if label == "" {
		return ""
	}
	return strings.ToUpper(label[:1]) + label[1:]
}

// capsTitle is the notification title for one program refused caps. It
// carries the permission because notification daemons cut long bodies.
func capsTitle(caps domain.Caps) string {
	if n := len(caps.Names()); n != 1 {
		return strconv.Itoa(n) + " permissions blocked"
	}
	return capsLabel(caps) + " blocked"
}

// shortPath shows exe on about one line: home becomes ~, and "…" replaces
// the middle directories of a path over shortPathRunes. The first directory
// and the file name always stay whole.
func shortPath(exe, home string) string {
	path := exe
	if rest, ok := strings.CutPrefix(exe, home+"/"); ok && home != "" {
		path = "~/" + rest
	}
	parts := strings.Split(path, "/") // parts[0] is "" or "~"
	if utf8.RuneCountInString(path) <= shortPathRunes || len(parts) < 4 {
		return path
	}
	head, tail := parts[0]+"/"+parts[1]+"/…/", parts[len(parts)-1]
	for i := len(parts) - 2; i > 2; i-- {
		longer := parts[i] + "/" + tail
		if utf8.RuneCountInString(head+longer) > shortPathRunes {
			break
		}
		tail = longer
	}
	return head + tail
}

// prompt shows one group and grants its grantable caps together.
func (p *PermissionPrompter) prompt(ctx context.Context, log zerowrap.Logger, notifySend string, group promptGroup, pkexecMissing *sync.Once) {
	security := group.security
	title := capsTitle(group.caps)
	if utf8.RuneCountInString(group.key.exe) > promptExeRunes {
		p.notify(ctx, log, security, notifySend, title, longPathHint)
		return
	}
	e := p.entry(group)
	warning := ""
	switch e.trust {
	case trustNonCanonical:
		warning = "\n" + unverifiedPathWarning
	case permissions.TrustReplaceable:
		warning = "\n" + writableWarning
	case permissions.TrustTrusted:
	default:
		p.notify(ctx, log, security, notifySend, title, e.request()+"\n⚠ The executable could not be verified; no grant was offered.")
		return
	}
	body := e.request() + warning
	if e.grantable == 0 {
		p.notify(ctx, log, security, notifySend, title, body+"\nRun: "+sudoHint(grantArgs(group.key, e.manual, "")))
		return
	}
	manualHint := ""
	if e.manual != "" {
		manualHint = "\nFor terminal-only permissions, run: " + sudoHint(grantArgs(group.key, e.manual, ""))
	}
	if e.trust == trustNonCanonical {
		p.notify(ctx, log, security, notifySend, title, body+"\nRun: "+sudoHint(grantArgs(group.key, e.grantable.CSV(), ""))+manualHint)
		return
	}
	action, ok := p.ask(ctx, log, security, notifySend, title, body+manualHint,
		"1h=Allow for 1 hour", "24h=Allow for 24 hours", "always=Always allow")
	if !ok {
		return
	}
	p.grant(ctx, log, notifySend, security, []promptEntry{e}, action, pkexecMissing, capsTitle(e.grantable), func(args []string) string {
		return notificationEscape(filepath.Base(group.key.exe)) + ": " + grantFailedHint + sudoHint(args) + warning
	})
}

// promptMany shows several blocked programs in one notification. "Allow
// all" grants the programs whose file only root can modify, in one pkexec
// call; "Choose one by one" then shows each program on its own.
func (p *PermissionPrompter) promptMany(ctx context.Context, log zerowrap.Logger, notifySend string, groups []promptGroup, pkexecMissing *sync.Once) {
	security := groups[0].security
	title := strconv.Itoa(len(groups)) + " programs blocked"
	// One short line per program keeps the buttons on screen.
	var body strings.Builder
	all := make([]promptEntry, 0, len(groups)) // granted by "Allow all"
	each := groups[:0]                         // shown by "Choose one by one"
	terminal := false                          // a line needs `neferwl permission denied`
	for i, group := range groups {
		if i > 0 {
			body.WriteString("\n")
		}
		body.WriteString("• " + capsLabel(group.caps) + ": ")
		if utf8.RuneCountInString(group.key.exe) > promptExeRunes {
			body.WriteString("path too long to display ⚠")
			terminal = true
			continue
		}
		e := p.entry(group)
		body.WriteString(e.path)
		switch e.trust {
		case permissions.TrustTrusted:
			if e.grantable != 0 {
				all = append(all, e)
			}
		case permissions.TrustReplaceable:
			body.WriteString(" ⚠ user-writable file: choose one by one")
		default:
			body.WriteString(" ⚠ unverified path")
			e.grantable = 0
			terminal = true
		}
		if e.manual != "" {
			terminal = true
		}
		if e.grantable != 0 {
			each = append(each, group)
		}
	}
	if terminal {
		body.WriteString("\nSome permissions need a terminal: run neferwl permission denied.")
	}
	if len(each) == 0 {
		p.notify(ctx, log, security, notifySend, title, body.String())
		return
	}
	actions := []string{"each=Choose one by one"}
	if len(all) != 0 {
		actions = append([]string{"always=Always allow all", "1h=Allow all for 1 hour"}, actions...)
	}
	action, ok := p.ask(ctx, log, security, notifySend, title, body.String(), actions...)
	if !ok {
		return
	}
	if action != "each" {
		p.grant(ctx, log, notifySend, security, all, action, pkexecMissing, title, func(args []string) string {
			return grantFailedHint + sudoHint(args)
		})
		return
	}
	// Already charged to the limits as one prompt: show each in turn.
	for _, group := range each {
		if ctx.Err() != nil || !p.admitted(security) {
			return
		}
		p.prompt(ctx, p.groupLog(group), notifySend, group, pkexecMissing)
	}
}

// ask shows title and body with actions ("name=label") and returns the chosen name.
func (p *PermissionPrompter) ask(ctx context.Context, log zerowrap.Logger, security domain.SecurityState, notifySend, title, body string, actions ...string) (string, bool) {
	args := make([]string, 0, 5+2*len(actions))
	// Critical and never expiring: the prompt stays until answered.
	args = append(args, "--app-name=neferwl", "--urgency=critical", "--expire-time=0", "--wait")
	for _, a := range actions {
		args = append(args, "-A", a)
	}
	args = append(args, "--", title, body)
	var out promptOutput
	code, err := p.runFor(ctx, security, promptAnswerTimeout, notifySend, args, &out)
	if out.overflow {
		err = errPromptOutputTooLong
	}
	if errors.Is(err, errPromptStale) {
		return "", false
	}
	if err != nil || code != 0 {
		if ctx.Err() == nil {
			log.Warn().Err(err).Int("exit_code", code).Msg("permission prompt failed")
		}
		return "", false
	}
	action := strings.TrimSpace(string(out.buf[:out.n]))
	if action == "" {
		log.Debug().Msg("permission prompt dismissed")
		return "", false
	}
	for _, a := range actions {
		if name, _, _ := strings.Cut(a, "="); name == action {
			return action, true
		}
	}
	log.Warn().Msg("permission prompt returned an unknown action")
	return "", false
}

// grant runs pkexec for the entries still trusted and unchanged. title
// and fallback make the notification shown when it cannot.
func (p *PermissionPrompter) grant(ctx context.Context, log zerowrap.Logger, notifySend string, security domain.SecurityState, entries []promptEntry, action string, pkexecMissing *sync.Once, title string, fallback func(args []string) string) {
	pkexec, resolveErr := p.runner.Resolve("pkexec")
	if !p.admitted(security) || ctx.Err() != nil {
		return
	}
	if entries = p.stillGrantable(log, entries); len(entries) == 0 {
		return
	}
	if resolveErr != nil {
		pkexecMissing.Do(func() { log.Warn().Err(resolveErr).Msg("permission grant failed: pkexec not found") })
		p.notify(ctx, log, security, notifySend, title, fallback(entriesArgs(entries, action)))
		return
	}
	code, err := p.run(ctx, security, pkexec, entriesArgs(entries, action), nil)
	switch {
	case ctx.Err() != nil || errors.Is(err, errPromptStale):
	case err == nil && code == 0:
		log.Info().Msg("permission granted")
	case err == nil && code == 126:
		log.Debug().Msg("permission grant not authorized")
	default:
		logGrantFailure(log, err, code)
		if entries = p.stillGrantable(log, entries); len(entries) != 0 {
			p.notify(ctx, log, security, notifySend, title, fallback(entriesArgs(entries, action)))
		}
	}
}

// stillGrantable keeps, in place, the entries whose executable is unchanged
// and still as trusted as when shown.
func (p *PermissionPrompter) stillGrantable(log zerowrap.Logger, entries []promptEntry) []promptEntry {
	kept := entries[:0]
	for _, e := range entries {
		switch {
		case !p.matchesIdentity(e.group.key):
			log.Warn().Msg("permission grant dropped: executable identity changed or could not be verified")
		case !p.retainsTrust(e.group.key.exe, e.trust):
			log.Warn().Msg("permission grant dropped: executable trust deteriorated")
		default:
			kept = append(kept, e)
		}
	}
	return kept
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
	return p.log.WithFields(map[string]any{"exe": escapedPromptPath(filepath.Base(group.key.exe)), "cap": group.caps.CSV()})
}

// notify shows a notification without actions.
func (p *PermissionPrompter) notify(ctx context.Context, log zerowrap.Logger, security domain.SecurityState, notifySend, title, body string) {
	code, err := p.run(ctx, security, notifySend, []string{"--app-name=neferwl", "--", title, body}, nil)
	if (err != nil || code != 0) && ctx.Err() == nil && !errors.Is(err, errPromptStale) {
		log.Warn().Err(err).Int("exit_code", code).Msg("permission notification failed")
	}
}

var errPromptStale = errors.New("permission prompt security epoch changed")

// run runs path with the child environment, killing it after promptTimeout.
func (p *PermissionPrompter) run(ctx context.Context, security domain.SecurityState, path string, args []string, stdout io.Writer) (int, error) {
	return p.runFor(ctx, security, promptTimeout, path, args, stdout)
}

// runFor runs path with the child environment, killing it after limit.
func (p *PermissionPrompter) runFor(ctx context.Context, security domain.SecurityState, limit time.Duration, path string, args []string, stdout io.Writer) (int, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	timer := p.clock.AfterFunc(limit, cancel)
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
	return appendGrant(grantPrefix(action, 1), key, caps, true)
}

// entriesArgs grants each entry its grantable caps in one privileged call.
func entriesArgs(entries []promptEntry, action string) []string {
	args := grantPrefix(action, len(entries))
	for _, e := range entries {
		args = appendGrant(args, e.group.key, "", false)
	}
	args = append(args, "--")
	for _, e := range entries {
		args = append(args, e.group.key.exe, e.grantable.CSV())
	}
	return args
}

func grantPrefix(action string, n int) []string {
	args := make([]string, 0, 7+4*n)
	args = append(args, neferwlBin, "permission", "add")
	if action == "1h" || action == "24h" {
		args = append(args, "--for", action)
	}
	return args
}

// appendGrant appends key's --expect-id and, when whole, "-- exe caps".
func appendGrant(args []string, key promptKey, caps string, whole bool) []string {
	args = append(args, "--expect-id", strconv.FormatUint(key.dev, 10)+":"+strconv.FormatUint(key.ino, 10))
	if whole {
		args = append(args, "--", key.exe, caps)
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
	Trust(path string) permissions.Trust
	Identity(path string) (dev, ino uint64, ok bool)
}

// trustNonCanonical is a launcher-only verdict: offer a terminal hint, never buttons.
const trustNonCanonical permissions.Trust = -1

func (p *PermissionPrompter) retainsTrust(exe string, initial permissions.Trust) bool {
	current := p.executables.Trust(exe)
	return current == permissions.TrustTrusted ||
		current == permissions.TrustReplaceable && initial == permissions.TrustReplaceable
}

type diskPromptExecutables struct{}

func (diskPromptExecutables) Trust(path string) permissions.Trust {
	if resolved, err := filepath.EvalSymlinks(path); err != nil || resolved != path {
		return trustNonCanonical
	}
	trust, _ := permissions.ExeTrust(path)
	return trust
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
	return st.Dev, st.Ino, true
}
