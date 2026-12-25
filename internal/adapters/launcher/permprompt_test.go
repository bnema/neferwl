package launcher

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/mock"

	"github.com/bnema/neferwl/internal/adapters/clock"
	"github.com/bnema/neferwl/internal/adapters/permissions"
	"github.com/bnema/neferwl/internal/domain"
	portsmocks "github.com/bnema/neferwl/internal/mocks/ports"
)

const (
	testNotifySend = "/usr/bin/notify-send"
	testPkexec     = "/usr/bin/pkexec"
	// testExe is the synthetic executable used in prompt scenarios.
	testExe = "/usr/bin/neferwl-test-app"
)

var testEnv = []string{"PATH=/usr/bin", "DBUS_SESSION_BUS_ADDRESS=unix:path=/tmp/bus"}

// syncBuffer is an io.Writer safe for concurrent log writes.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// call is one recorded runner invocation.
type call struct {
	path string
	args []string
}

// promptHarness runs a prompter over a mock runner inside a bubble.
type promptHarness struct {
	t       *testing.T
	runner  *mockcommandRunner
	log     *syncBuffer
	denials chan domain.PermissionDenial
	cancel  context.CancelFunc
	done    chan error

	mu    sync.Mutex
	calls []call
}

// newPromptHarness starts Run; reply answers each runner call.
func newPromptHarness(t *testing.T, reply func(ctx context.Context, h *promptHarness, path string, args []string) (string, int, error), options ...func(*PermissionPrompter)) *promptHarness {
	t.Helper()
	h := &promptHarness{
		t:       t,
		runner:  newMockcommandRunner(t),
		log:     &syncBuffer{},
		denials: make(chan domain.PermissionDenial),
		done:    make(chan error, 1),
	}
	h.runner.EXPECT().Run(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, path string, args, env []string, stdout io.Writer) (int, error) {
			if strings.Join(env, "\n") != strings.Join(testEnv, "\n") {
				t.Errorf("env %q, want %q", env, testEnv)
			}
			h.mu.Lock()
			h.calls = append(h.calls, call{path, append([]string(nil), args...)})
			h.mu.Unlock()
			out, code, err := reply(ctx, h, path, args)
			if path == testPkexec && stdout != nil {
				t.Error("pkexec stdout was not discarded")
			}
			if stdout != nil {
				// Ignore the write error deliberately: overflow must reject the action
				// even if the runner reports success.
				_, _ = io.WriteString(stdout, out)
			}
			return code, err
		}).Maybe()
	log := zerowrap.New(zerowrap.Config{Level: "debug", Format: "json", Output: h.log}).WithField("component", "launcher")
	p := NewPermissionPrompter(log, clock.System{}, h.runner, testEnv, nil)
	exe := newMockpromptExecutables(t)
	exe.EXPECT().Trust(mock.Anything).Return(permissions.TrustTrusted).Maybe()
	exe.EXPECT().Identity(mock.Anything).Return(1, 2, true).Maybe()
	p.executables = exe
	// Most tests exercise steady state; startup tests set the window back.
	p.startupWindow = 0
	for _, option := range options {
		option(p)
	}
	ctx, cancel := context.WithCancel(t.Context())
	h.cancel = cancel
	go func() { h.done <- p.Run(ctx, h.denials) }()
	return h
}

func (h *promptHarness) lookPath(name, path string, err error) {
	h.runner.EXPECT().Resolve(name).Return(path, err)
}

// deny sends a denial and waits until the prompter is idle again.
func (h *promptHarness) deny(exe string, c domain.Caps) {
	h.denials <- domain.PermissionDenial{Exe: exe, Dev: 1, Ino: 2, Cap: c}
	synctest.Wait()
}

// recorded returns a copy of the calls made so far.
func (h *promptHarness) recorded() []call {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]call(nil), h.calls...)
}

// stop ends Run and returns the recorded calls.
func (h *promptHarness) stop() []call {
	h.t.Helper()
	close(h.denials)
	h.cancel()
	if err := <-h.done; err != nil {
		h.t.Fatal(err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls
}

func answer(action string) func(context.Context, *promptHarness, string, []string) (string, int, error) {
	return func(_ context.Context, _ *promptHarness, path string, args []string) (string, int, error) {
		if path == testNotifySend && slices.Contains(args, "--wait") {
			return action + "\n", 0, nil
		}
		return "", 0, nil
	}
}

func promptArgv(title, body string) []string {
	return []string{"--app-name=neferwl", "--urgency=critical", "--expire-time=0", "--wait", "-A", "1h=Allow for 1 hour", "-A", "24h=Allow for 24 hours", "-A", "always=Always allow", "--", title, body}
}

func batchArgv(title, body string) []string {
	return []string{"--app-name=neferwl", "--urgency=critical", "--expire-time=0", "--wait", "-A", "always=Always allow all", "-A", "1h=Allow all for 1 hour", "-A", "each=Choose one by one", "--", title, body}
}

func plainArgv(title, body string) []string {
	return []string{"--app-name=neferwl", "--", title, body}
}

// capturePrompt is the prompt for testExe refused screen capture.
var capturePrompt = call{testNotifySend, promptArgv("Screen capture blocked", "neferwl-test-app wants to capture the screen.\n"+testExe)}

func assertCalls(t *testing.T, got []call, want ...call) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d calls %q, want %d %q", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i].path != want[i].path || strings.Join(got[i].args, "\x00") != strings.Join(want[i].args, "\x00") {
			t.Fatalf("call %d: got %s %q, want %s %q", i, got[i].path, got[i].args, want[i].path, want[i].args)
		}
	}
}

func TestPermissionPromptGrants(t *testing.T) {
	for _, tc := range []struct {
		action string
		flags  []string
	}{
		{"1h", []string{"--for", "1h"}},
		{"24h", []string{"--for", "24h"}},
		{"always", nil},
	} {
		t.Run(tc.action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newPromptHarness(t, answer(tc.action))
				h.lookPath("notify-send", testNotifySend, nil)
				h.lookPath("pkexec", testPkexec, nil)
				h.deny(testExe, domain.CapCapture)
				<-time.After(promptGroupWindow)
				synctest.Wait()
				grant := append(append([]string{"/usr/bin/neferwl", "permission", "add"}, tc.flags...), "--expect-id", "1:2", "--", testExe, "capture")
				assertCalls(t, h.stop(),
					capturePrompt,
					call{testPkexec, grant},
				)
			})
		})
	}
}

func TestPermissionPromptCapDescriptions(t *testing.T) {
	for c, want := range map[domain.Caps][2]string{
		domain.CapCapture:     {"Screen capture blocked", "capture the screen"},
		domain.CapKeyboard:    {"Virtual keyboard blocked", "type as a virtual keyboard"},
		domain.CapPointer:     {"Virtual pointer blocked", "move and click as a virtual pointer"},
		domain.CapInputMethod: {"Input method blocked", "read text around the cursor and intercept keyboard input"},
		domain.CapClipboard:   {"Clipboard access blocked", "read and set the clipboard of every app"},
		domain.CapWindows:     {"Window management blocked", "list, focus and close windows and switch workspaces"},
		domain.CapOutputs:     {"Display settings access blocked", "change display settings and power"},
		domain.CapRead:        {"Compositor state access blocked", "read compositor state"},
		domain.CapAct:         {"Window control blocked", "control windows"},
	} {
		t.Run(c.Names()[0], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newPromptHarness(t, answer(""))
				h.lookPath("notify-send", testNotifySend, nil)
				h.deny(testExe, c)
				<-time.After(promptGroupWindow)
				synctest.Wait()
				assertCalls(t, h.stop(), call{testNotifySend, promptArgv(want[0], "neferwl-test-app wants to "+want[1]+".\n"+testExe)})
			})
		})
	}
}

func TestPermissionPromptDedupe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exe := newMockpromptExecutables(t)
		exe.EXPECT().Trust(testExe).Return(permissions.TrustTrusted).Times(3)
		first := exe.EXPECT().Identity(testExe).Return(1, 2, true).Once()
		second := exe.EXPECT().Identity(testExe).Return(1, 3, true).NotBefore(first).Once()
		exe.EXPECT().Identity(testExe).Return(1, 2, true).NotBefore(second).Once()
		h := newPromptHarness(t, answer(""), func(p *PermissionPrompter) { p.executables = exe })
		h.lookPath("notify-send", testNotifySend, nil)
		h.deny(testExe, domain.CapCapture)
		<-time.After(promptGroupWindow)
		synctest.Wait()
		h.deny(testExe, domain.CapKeyboard) // same identity, different cap
		h.denials <- domain.PermissionDenial{Exe: testExe, Dev: 1, Ino: 3, Cap: domain.CapKeyboard}
		<-time.After(promptGroupWindow)
		synctest.Wait()
		<-time.After(promptDedupe - promptGroupWindow)
		h.deny(testExe, domain.CapCapture)
		<-time.After(promptGroupWindow)
		synctest.Wait()
		assertCalls(t, h.stop(), capturePrompt,
			call{testNotifySend, promptArgv("Virtual keyboard blocked", "neferwl-test-app wants to type as a virtual keyboard.\n"+testExe)},
			capturePrompt)
	})
}

func TestPermissionPromptInFlightLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPromptHarness(t, func(ctx context.Context, _ *promptHarness, _ string, _ []string) (string, int, error) {
			<-ctx.Done()
			return "", -1, ctx.Err()
		})
		h.lookPath("notify-send", testNotifySend, nil)
		for _, exe := range []string{"/usr/bin/a", "/usr/bin/b", "/usr/bin/c", "/usr/bin/d"} {
			h.deny(exe, domain.CapCapture)
			<-time.After(promptGroupWindow)
			synctest.Wait()
		}
		if n := len(h.recorded()); n != 3 {
			t.Fatalf("%d prompts in flight, want 3", n)
		}
		if !strings.Contains(h.log.String(), "too many prompts shown") {
			t.Fatalf("dropped denial not logged:\n%s", h.log)
		}
		if got := h.stop(); len(got) != 3 {
			t.Fatalf("got %d calls, want 3", len(got))
		}
	})
}

// An unanswered prompt stays on screen for hours, then is killed to free
// its slot.
func TestPermissionPromptTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var ended time.Duration
		h := newPromptHarness(t, func(ctx context.Context, h *promptHarness, _ string, _ []string) (string, int, error) {
			<-ctx.Done()
			h.mu.Lock()
			ended = time.Since(start)
			h.mu.Unlock()
			return "", -1, errors.New("signal: killed")
		})
		h.lookPath("notify-send", testNotifySend, nil)
		h.deny(testExe, domain.CapCapture)
		<-time.After(promptGroupWindow)
		synctest.Wait()
		<-time.After(promptAnswerTimeout + time.Minute)
		h.mu.Lock()
		got := ended
		h.mu.Unlock()
		if got != promptGroupWindow+promptAnswerTimeout {
			t.Fatalf("prompt killed after %v, want promptAnswerTimeout plus grouping window", got)
		}
		if !strings.Contains(h.log.String(), "permission prompt failed") {
			t.Fatalf("timeout not logged:\n%s", h.log)
		}
		h.stop()
	})
}

func TestPermissionPromptGrantFailures(t *testing.T) {
	prompt := capturePrompt
	grant := call{testPkexec, []string{"/usr/bin/neferwl", "permission", "add", "--expect-id", "1:2", "--", testExe, "capture"}}
	fallback := call{testNotifySend, plainArgv("Screen capture blocked", "neferwl-test-app: Could not grant. Is a polkit authentication agent running? Run: sudo '/usr/bin/neferwl' 'permission' 'add' '--expect-id' '1:2' '--' '"+testExe+"' 'capture'")}
	for _, tc := range []struct {
		name    string
		code    int
		err     error
		missing bool
		want    []call
		warn    string
	}{
		{name: "dismissed auth", code: 126, want: []call{prompt, grant}},
		{name: "not authorized", code: 127, want: []call{prompt, grant, fallback}, warn: `"exit_code":127`},
		{name: "other", code: 1, want: []call{prompt, grant, fallback}, warn: `"exit_code":1`},
		{name: "start error", code: -1, err: errors.New("exec failed"), want: []call{prompt, grant, fallback}, warn: "exec failed"},
		{name: "pkexec missing", missing: true, want: []call{prompt, fallback}, warn: "pkexec not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newPromptHarness(t, func(_ context.Context, _ *promptHarness, path string, args []string) (string, int, error) {
					switch {
					case path == testPkexec:
						return "", tc.code, tc.err
					case slices.Contains(args, "--wait"):
						return "always", 0, nil
					}
					return "", 0, nil
				})
				h.lookPath("notify-send", testNotifySend, nil)
				if tc.missing {
					h.lookPath("pkexec", "", errors.New("not found"))
				} else {
					h.lookPath("pkexec", testPkexec, nil)
				}
				h.deny(testExe, domain.CapCapture)
				<-time.After(promptGroupWindow)
				synctest.Wait()
				assertCalls(t, h.stop(), tc.want...)
				logs := h.log.String()
				if tc.warn == "" {
					if strings.Contains(logs, `"level":"warn"`) {
						t.Fatalf("unexpected warning:\n%s", logs)
					}
					return
				}
				if !strings.Contains(logs, `"level":"warn"`) || !strings.Contains(logs, tc.warn) {
					t.Fatalf("missing warning with %q:\n%s", tc.warn, logs)
				}
			})
		})
	}
}

func TestPermissionPromptBadExe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPromptHarness(t, answer(""))
		for _, exe := range []string{"", "relative/app", "/usr/bin/a\nb", "/usr/bin/a\x1bb", "/usr/bin/a\x7f", "/usr/bin/a\xff", "/usr/bin/a\u202eb", "/usr/bin/a\u200bb", "/usr/bin/a*", "/usr/bin/a "} {
			h.deny(exe, domain.CapCapture)
		}
		<-time.After(promptGroupWindow)
		synctest.Wait()
		assertCalls(t, h.stop())
		if n := strings.Count(h.log.String(), "no prompt for this executable path"); n != 10 {
			t.Fatalf("%d skips logged, want 10:\n%s", n, h.log)
		}
	})
}

func TestPermissionPromptNotGrantable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPromptHarness(t, answer("always"))
		h.lookPath("notify-send", testNotifySend, nil)
		h.deny(testExe, domain.CapInput)
		<-time.After(promptGroupWindow)
		synctest.Wait()
		h.deny("/usr/bin/other", domain.CapAdmin)
		<-time.After(promptGroupWindow)
		synctest.Wait()
		assertCalls(t, h.stop(),
			call{testNotifySend, plainArgv("Input injection blocked", "neferwl-test-app wants to inject keyboard and pointer input.\n"+testExe+"\nRun: sudo '/usr/bin/neferwl' 'permission' 'add' '--expect-id' '1:2' '--' '"+testExe+"' 'input,admin'")},
			call{testNotifySend, plainArgv("Administrative access blocked", "other wants to run administrative commands, such as starting programs.\n/usr/bin/other\nRun: sudo '/usr/bin/neferwl' 'permission' 'add' '--expect-id' '1:2' '--' '/usr/bin/other' 'admin'")},
		)
	})
}

func TestPermissionPromptMarkup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPromptHarness(t, answer(""))
		h.lookPath("notify-send", testNotifySend, nil)
		long := "/usr/bin/" + strings.Repeat("é", 300)
		h.deny(`/usr/bin/a\074&<b>`, domain.CapCapture)
		<-time.After(promptGroupWindow)
		synctest.Wait()
		h.deny(long, domain.CapCapture)
		<-time.After(promptGroupWindow)
		synctest.Wait()
		assertCalls(t, h.stop(),
			call{testNotifySend, promptArgv("Screen capture blocked", `a\\074&amp;&lt;b&gt; wants to capture the screen.`+"\n"+`/usr/bin/a\\074&amp;&lt;b&gt;`)},
			call{testNotifySend, plainArgv("Screen capture blocked", "Path too long to display safely; use `sudo neferwl permission add` in a terminal.")},
		)
	})
}

func TestPermissionPromptExecutableTrust(t *testing.T) {
	root := t.TempDir()
	replaceable := filepath.Join(root, "app")
	if err := os.WriteFile(replaceable, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(replaceable, 0o775); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path       string
		actionable bool
	}{
		{replaceable, true},
		{filepath.Join(root, "missing"), false},
		{root, false}, // a directory is unverifiable as an executable
	} {
		t.Run(filepath.Base(tc.path), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newPromptHarness(t, answer(""), func(p *PermissionPrompter) { p.executables = diskPromptExecutables{} })
				if tc.actionable {
					h.lookPath("notify-send", testNotifySend, nil)
				}
				dev, ino, _ := (diskPromptExecutables{}).Identity(tc.path)
				if !tc.actionable {
					dev, ino = 1, 2
				}
				h.denials <- domain.PermissionDenial{Exe: tc.path, Dev: dev, Ino: ino, Cap: domain.CapCapture}
				synctest.Wait()
				<-time.After(promptGroupWindow)
				synctest.Wait()
				if tc.actionable {
					assertCalls(t, h.stop(), call{testNotifySend, promptArgv("Screen capture blocked", "app wants to capture the screen.\n"+shortPath(tc.path, "")+"\n"+writableWarning)})
				} else {
					assertCalls(t, h.stop())
				}
			})
		})
	}
}

func TestPermissionPromptNotifySendMissing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPromptHarness(t, answer(""))
		h.runner.EXPECT().Resolve("notify-send").Return("", errors.New("not found")).Once()
		h.deny(testExe, domain.CapCapture)
		<-time.After(promptGroupWindow)
		synctest.Wait()
		h.deny(testExe, domain.CapKeyboard)
		<-time.After(promptGroupWindow)
		synctest.Wait()
		h.deny("/usr/bin/other", domain.CapCapture)
		<-time.After(promptGroupWindow)
		synctest.Wait()
		assertCalls(t, h.stop())
		logs := h.log.String()
		if n := strings.Count(logs, `"level":"warn"`); n != 1 {
			t.Fatalf("%d warnings, want 1:\n%s", n, logs)
		}
		if n := strings.Count(logs, "prompts are disabled"); n != 2 {
			t.Fatalf("%d disabled denials logged, want 2:\n%s", n, logs)
		}
	})
}

func TestPermissionPromptTimedFallbackQuotesArgv(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPromptHarness(t, answer("24h"))
		h.lookPath("notify-send", testNotifySend, nil)
		h.lookPath("pkexec", "", errors.New("not found"))
		h.deny(`/usr/bin/a '$(not-a-command);\074<&`, domain.CapCapture)
		<-time.After(promptGroupWindow)
		synctest.Wait()
		assertCalls(t, h.stop(),
			call{testNotifySend, promptArgv("Screen capture blocked", `a '$(not-a-command);\\074&lt;&amp; wants to capture the screen.`+"\n"+`/usr/bin/a '$(not-a-command);\\074&lt;&amp;`)},
			call{testNotifySend, plainArgv("Screen capture blocked",
				`a '$(not-a-command);\\074&lt;&amp;: Could not grant. Is a polkit authentication agent running? Run: sudo '/usr/bin/neferwl' 'permission' 'add' '--for' '24h' '--expect-id' '1:2' '--' '/usr/bin/a '\\''$(not-a-command);\\074&lt;&amp;' 'capture'`)},
		)
	})
}

func TestPermissionPromptPolkitPolicy(t *testing.T) {
	data, err := os.ReadFile("../../../packaging/dev.bnema.neferwl.permission.policy")
	if err != nil {
		t.Fatal(err)
	}
	var policy struct {
		Action struct {
			ID          string `xml:"id,attr"`
			Active      string `xml:"defaults>allow_active"`
			Annotations []struct {
				Key   string `xml:"key,attr"`
				Value string `xml:",chardata"`
			} `xml:"annotate"`
		} `xml:"action"`
	}
	if err := xml.Unmarshal(data, &policy); err != nil {
		t.Fatal(err)
	}
	a := policy.Action
	if a.ID != "dev.bnema.neferwl.permission" || a.Active != "auth_admin" {
		t.Fatalf("unexpected polkit action: %+v", a)
	}
	values := make(map[string]string)
	for _, annotation := range a.Annotations {
		values[annotation.Key] = annotation.Value
	}
	if values["org.freedesktop.policykit.exec.argv1"] != "permission" || values["org.freedesktop.policykit.exec.path"] != "/usr/bin/neferwl" {
		t.Fatalf("unexpected polkit annotations: %v", values)
	}
}

func TestPermissionPromptGroupsDenials(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPromptHarness(t, func(_ context.Context, _ *promptHarness, path string, args []string) (string, int, error) {
			if path == testPkexec {
				return "", 1, nil
			}
			if slices.Contains(args, "--wait") {
				return "1h", 0, nil
			}
			return "", 0, nil
		})
		h.lookPath("notify-send", testNotifySend, nil)
		h.lookPath("pkexec", testPkexec, nil)
		h.deny(testExe, domain.CapKeyboard)
		<-time.After(2 * time.Second)
		h.deny(testExe, domain.CapCapture)
		h.deny(testExe, domain.CapKeyboard)
		h.deny(testExe, domain.CapInput)
		assertCalls(t, h.recorded())
		<-time.After(time.Second)
		synctest.Wait()
		assertCalls(t, h.stop(),
			call{testNotifySend, promptArgv("3 permissions blocked", "neferwl-test-app wants to:\n• capture the screen\n• type as a virtual keyboard\n• inject keyboard and pointer input (terminal only)\n"+testExe+"\nFor terminal-only permissions, run: sudo '/usr/bin/neferwl' 'permission' 'add' '--expect-id' '1:2' '--' '"+testExe+"' 'input,admin'")},
			call{testPkexec, []string{neferwlBin, "permission", "add", "--for", "1h", "--expect-id", "1:2", "--", testExe, "capture,keyboard"}},
			call{testNotifySend, plainArgv("2 permissions blocked", "neferwl-test-app: Could not grant. Is a polkit authentication agent running? Run: sudo '/usr/bin/neferwl' 'permission' 'add' '--for' '1h' '--expect-id' '1:2' '--' '"+testExe+"' 'capture,keyboard'")},
		)
	})
}

func TestPermissionPromptSkipsZeroIdentity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPromptHarness(t, answer(""))
		h.denials <- domain.PermissionDenial{Exe: testExe, Dev: 1, Cap: domain.CapCapture}
		h.denials <- domain.PermissionDenial{Exe: testExe, Ino: 2, Cap: domain.CapCapture}
		<-time.After(promptGroupWindow)
		synctest.Wait()
		assertCalls(t, h.stop())
		if n := strings.Count(h.log.String(), "no prompt without executable identity"); n != 2 {
			t.Fatalf("got %d skips, want 2", n)
		}
	})
}

func TestPermissionPromptHistoryEvictsOldest(t *testing.T) {
	var h promptHistory
	now := time.Unix(100, 0)
	for ino := uint64(1); ino <= 257; ino++ {
		h.record(promptKey{testExe, 1, ino}, now)
	}
	if len(h.shown) != 256 || h.recent(promptKey{testExe, 1, 1}, now) || !h.recent(promptKey{testExe, 1, 2}, now) || !h.recent(promptKey{testExe, 1, 257}, now) {
		t.Fatal("history did not retain the newest 256 identities")
	}
}

func TestPermissionPromptRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPromptHarness(t, answer(""))
		h.lookPath("notify-send", testNotifySend, nil)
		for i := range 7 {
			h.deny(fmt.Sprintf("/usr/bin/test-%d", i), domain.CapCapture)
			<-time.After(promptGroupWindow)
			synctest.Wait()
		}
		if n := len(h.recorded()); n != 6 {
			t.Fatalf("got %d prompts, want 6", n)
		}
		// Retry the dropped key exactly one minute after the first prompt.
		<-time.After(time.Minute - 7*promptGroupWindow)
		h.deny("/usr/bin/test-6", domain.CapCapture)
		<-time.After(promptGroupWindow)
		synctest.Wait()
		if got := h.stop(); len(got) != 7 || !strings.Contains(got[6].args[len(got[6].args)-1], "/usr/bin/test-6") {
			t.Fatalf("dropped key was not retried after rate window: %v", got)
		}
	})
}

func TestPromptHelperIgnoresPATH(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"notify-send", "pkexec"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	for _, name := range []string{"notify-send", "pkexec"} {
		got, err := (execRunner{}).Resolve(name)
		want := ""
		for _, sysDir := range []string{"/usr/bin", "/bin", "/usr/local/bin"} {
			candidate := filepath.Join(sysDir, name)
			if permissions.TrustedHelper(candidate) {
				want = candidate
				break
			}
		}
		if got != want || (err != nil) != (want == "") {
			t.Fatalf("Resolve(%q) = %q, %v; want %q", name, got, err, want)
		}
		if permissions.TrustedHelper(filepath.Join(dir, name)) {
			t.Fatal("accepted helper under untrusted temporary directory")
		}
	}
}

func TestPermissionPromptBoundsActionOutput(t *testing.T) {
	for _, n := range []int{64, 65} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newPromptHarness(t, answer("always"+strings.Repeat(" ", n-7)))
				h.lookPath("notify-send", testNotifySend, nil)
				if n == 64 {
					h.lookPath("pkexec", testPkexec, nil)
				}
				h.deny(testExe, domain.CapCapture)
				<-time.After(promptGroupWindow)
				synctest.Wait()
				calls := h.stop()
				if n == 64 && (len(calls) != 2 || calls[1].path != testPkexec) {
					t.Fatalf("64-byte action not accepted: %v", calls)
				}
				if n == 65 && (len(calls) != 1 || !strings.Contains(h.log.String(), "output exceeded 64 bytes")) {
					t.Fatalf("oversized action not rejected: %v; %s", calls, h.log)
				}
			})
		})
	}
}

func TestPermissionPromptSuppressesProtectedAndStaleGroups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := portsmocks.NewMockSessionSecurity(t)
		var state atomic.Value
		state.Store(domain.SecurityState{Protected: true, Generation: 1})
		gate.EXPECT().Snapshot().RunAndReturn(func() domain.SecurityState { return state.Load().(domain.SecurityState) })
		h := newPromptHarness(t, answer("always"), func(p *PermissionPrompter) { p.security = gate })
		h.deny(testExe, domain.CapCapture)
		state.Store(domain.SecurityState{Generation: 1})
		h.deny("/usr/bin/other", domain.CapCapture)
		state.Store(domain.SecurityState{Protected: true, Generation: 2})
		<-time.After(promptGroupWindow)
		synctest.Wait()
		assertCalls(t, h.stop())
	})
}

func TestPermissionPromptRejectsActionAfterLockEpoch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := portsmocks.NewMockSessionSecurity(t)
		var state atomic.Value
		state.Store(domain.SecurityState{})
		gate.EXPECT().Snapshot().RunAndReturn(func() domain.SecurityState { return state.Load().(domain.SecurityState) })
		h := newPromptHarness(t, answer("1h"), func(p *PermissionPrompter) { p.security = gate })
		h.lookPath("notify-send", testNotifySend, nil)
		h.runner.EXPECT().Resolve("pkexec").RunAndReturn(func(string) (string, error) {
			// Lock and unlock while resolving pkexec. The last check must be
			// after resolution and compare epochs, not just Protected.
			state.Store(domain.SecurityState{Protected: true, Generation: 1})
			state.Store(domain.SecurityState{Generation: 1})
			return testPkexec, nil
		}).Once()
		h.deny(testExe, domain.CapCapture)
		<-time.After(promptGroupWindow)
		synctest.Wait()
		if calls := h.stop(); len(calls) != 1 || calls[0].path != testNotifySend {
			t.Fatalf("stale action reached a helper: %v", calls)
		}
	})
}

func TestPermissionPromptRestatsBeforeGrant(t *testing.T) {
	for _, tc := range []struct {
		name     string
		dev, ino uint64
		ok       bool
	}{
		{"device changed", 3, 2, true},
		{"inode changed", 1, 3, true},
		{"stat failed", 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				exe := newMockpromptExecutables(t)
				exe.EXPECT().Trust(testExe).Return(permissions.TrustTrusted).Once()
				h := newPromptHarness(t, answer("1h"), func(p *PermissionPrompter) { p.executables = exe })
				h.lookPath("notify-send", testNotifySend, nil)
				resolve := h.runner.EXPECT().Resolve("pkexec").Return(testPkexec, nil).Once()
				exe.EXPECT().Identity(testExe).Return(1, 2, true).Once()
				exe.EXPECT().Identity(testExe).Return(tc.dev, tc.ino, tc.ok).NotBefore(resolve).Once()
				h.deny(testExe, domain.CapCapture)
				<-time.After(promptGroupWindow)
				synctest.Wait()
				assertCalls(t, h.stop(), capturePrompt)
				if !strings.Contains(h.log.String(), `"level":"warn"`) || !strings.Contains(h.log.String(), "executable identity changed") {
					t.Fatalf("missing identity warning: %s", h.log)
				}
			})
		})
	}
}

func TestPermissionPromptPathOnlyAtDebug(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPromptHarness(t, answer(""))
		exe := "/private/project\u202e/app"
		h.deny(exe, domain.CapCapture)
		assertCalls(t, h.stop())
		var sawDebug, sawInfo bool
		for _, line := range strings.Split(h.log.String(), "\n") {
			if strings.Contains(line, `"level":"debug"`) && strings.Contains(line, `/private/project\\u202e/app`) {
				sawDebug = true
			}
			if strings.Contains(line, `"level":"info"`) && strings.Contains(line, `"exe":"app"`) {
				sawInfo = true
			}
			if strings.Contains(line, "/private/") && !strings.Contains(line, `"level":"debug"`) {
				t.Fatalf("path leaked to routine log: %s", line)
			}
		}
		if !sawDebug || !sawInfo {
			t.Fatalf("missing escaped debug path or routine basename: %s", h.log)
		}
	})
}

func TestPermissionPromptIdentityMismatchDoesNotChargeLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exe := newMockpromptExecutables(t)
		h := newPromptHarness(t, answer(""), func(p *PermissionPrompter) { p.executables = exe })
		exe.EXPECT().Identity(testExe).Return(1, 3, true).Times(promptRateLimit)
		for range promptRateLimit {
			h.deny(testExe, domain.CapAdmin)
			<-time.After(promptGroupWindow)
			synctest.Wait()
		}
		assertCalls(t, h.recorded())

		h.lookPath("notify-send", testNotifySend, nil)
		exe.EXPECT().Identity(testExe).Return(1, 2, true).Once()
		exe.EXPECT().Trust(testExe).Return(permissions.TrustTrusted).Once()
		h.deny(testExe, domain.CapCapture)
		<-time.After(promptGroupWindow)
		synctest.Wait()
		assertCalls(t, h.stop(), capturePrompt)
	})
}

func TestPermissionPromptSymlinkOnlyShowsIdentityBoundHint(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "app")
	if err := os.WriteFile(target, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "link")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	disk := diskPromptExecutables{}
	dev, ino, ok := disk.Identity(path)
	if !ok {
		t.Fatal("could not stat symlink target")
	}
	synctest.Test(t, func(t *testing.T) {
		h := newPromptHarness(t, answer("always"), func(p *PermissionPrompter) { p.executables = disk })
		h.lookPath("notify-send", testNotifySend, nil)
		h.denials <- domain.PermissionDenial{Exe: path, Dev: dev, Ino: ino, Cap: domain.CapCapture}
		synctest.Wait()
		<-time.After(promptGroupWindow)
		synctest.Wait()
		assertCalls(t, h.stop(), call{testNotifySend, plainArgv("Screen capture blocked", "link wants to capture the screen.\n"+shortPath(path, "")+"\n"+
			unverifiedPathWarning+"\nRun: "+
			sudoHint(grantArgs(promptKey{path, dev, ino}, "capture", "")))})
	})
}

func TestPermissionPromptRejectsActionWhenTrustDeteriorates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exe := newMockpromptExecutables(t)
		exe.EXPECT().Identity(testExe).Return(1, 2, true).Twice()
		initial := exe.EXPECT().Trust(testExe).Return(permissions.TrustTrusted).Once()
		h := newPromptHarness(t, answer("always"), func(p *PermissionPrompter) { p.executables = exe })
		h.lookPath("notify-send", testNotifySend, nil)
		resolve := h.runner.EXPECT().Resolve("pkexec").Return(testPkexec, nil).Once()
		exe.EXPECT().Trust(testExe).Return(permissions.TrustReplaceable).NotBefore(initial, resolve).Once()
		h.deny(testExe, domain.CapCapture)
		<-time.After(promptGroupWindow)
		synctest.Wait()
		assertCalls(t, h.stop(), capturePrompt)
	})
}

// Denials during the startup window share one notification whose buttons
// grant every program in a single pkexec call.
func TestPermissionPromptStartupBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPromptHarness(t, func(_ context.Context, _ *promptHarness, path string, args []string) (string, int, error) {
			if path == testPkexec {
				return "", 127, nil
			}
			if slices.Contains(args, "--wait") {
				return "always", 0, nil
			}
			return "", 0, nil
		}, func(p *PermissionPrompter) { p.startupWindow = promptStartupWindow })
		h.lookPath("notify-send", testNotifySend, nil)
		h.lookPath("pkexec", testPkexec, nil)
		h.deny("/usr/bin/a", domain.CapClipboard)
		<-time.After(5 * time.Second)
		h.deny("/usr/bin/b", domain.CapKeyboard)
		h.deny("/usr/bin/b", domain.CapInput)
		<-time.After(promptStartupWindow - 5*time.Second - time.Nanosecond)
		synctest.Wait()
		assertCalls(t, h.recorded())
		<-time.After(time.Nanosecond)
		synctest.Wait()
		args := []string{neferwlBin, "permission", "add", "--expect-id", "1:2", "--expect-id", "1:2", "--", "/usr/bin/a", "clipboard", "/usr/bin/b", "keyboard"}
		assertCalls(t, h.stop(),
			call{testNotifySend, batchArgv("2 programs blocked", "• Clipboard access: /usr/bin/a\n• Input injection, virtual keyboard: /usr/bin/b\nSome permissions need a terminal: run neferwl permission denied.")},
			call{testPkexec, args},
			call{testNotifySend, plainArgv("2 programs blocked", "Could not grant. Is a polkit authentication agent running? Run: "+sudoHint(args))},
		)
		if logs := h.log.String(); !strings.Contains(logs, "no polkit authentication agent") {
			t.Fatalf("missing polkit hint:\n%s", logs)
		}
	})
}

// After the startup window, denials go back to one notification per program.
func TestPermissionPromptAfterStartupWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPromptHarness(t, answer(""), func(p *PermissionPrompter) { p.startupWindow = promptStartupWindow })
		h.lookPath("notify-send", testNotifySend, nil)
		<-time.After(promptStartupWindow)
		h.deny(testExe, domain.CapCapture)
		<-time.After(promptGroupWindow)
		synctest.Wait()
		assertCalls(t, h.stop(), capturePrompt)
	})
}

// "Choose one by one" shows each program on its own without charging the
// limits again; "Allow all" skips files the user can modify.
func TestPermissionPromptBatchChooseEach(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exe := newMockpromptExecutables(t)
		exe.EXPECT().Identity(mock.Anything).Return(1, 2, true).Maybe()
		exe.EXPECT().Trust("/usr/bin/a").Return(permissions.TrustTrusted).Maybe()
		exe.EXPECT().Trust("/home/u/b").Return(permissions.TrustReplaceable).Maybe()
		var replies []string
		h := newPromptHarness(t, func(_ context.Context, _ *promptHarness, path string, args []string) (string, int, error) {
			if path == testNotifySend && slices.Contains(args, "--wait") {
				r := replies[0]
				replies = replies[1:]
				return r, 0, nil
			}
			return "", 0, nil
		}, func(p *PermissionPrompter) { p.executables = exe; p.startupWindow = promptStartupWindow })
		replies = []string{"each", "", "always"}
		h.lookPath("notify-send", testNotifySend, nil)
		h.lookPath("pkexec", testPkexec, nil)
		h.deny("/usr/bin/a", domain.CapClipboard)
		h.deny("/home/u/b", domain.CapKeyboard)
		<-time.After(promptStartupWindow)
		synctest.Wait()
		assertCalls(t, h.stop(),
			call{testNotifySend, batchArgv("2 programs blocked", "• Clipboard access: /usr/bin/a\n• Virtual keyboard: /home/u/b ⚠ user-writable file: choose one by one")},
			call{testNotifySend, promptArgv("Clipboard access blocked", "a wants to read and set the clipboard of every app.\n/usr/bin/a")},
			call{testNotifySend, promptArgv("Virtual keyboard blocked", "b wants to type as a virtual keyboard.\n/home/u/b\n"+writableWarning)},
			call{testPkexec, []string{neferwlBin, "permission", "add", "--expect-id", "1:2", "--", "/home/u/b", "keyboard"}},
		)
	})
}

// A long startup burst is split into notifications of promptBatchMax programs.
func TestPermissionPromptBatchSplits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPromptHarness(t, answer(""), func(p *PermissionPrompter) { p.startupWindow = promptStartupWindow })
		h.lookPath("notify-send", testNotifySend, nil)
		for i := range promptBatchMax + 1 {
			h.deny(fmt.Sprintf("/usr/bin/t%d", i), domain.CapCapture)
		}
		<-time.After(promptStartupWindow)
		synctest.Wait()
		got := h.stop()
		// Workers run concurrently: order the calls by title.
		title := func(c call) string { return c.args[len(c.args)-2] }
		slices.SortFunc(got, func(a, b call) int { return strings.Compare(title(a), title(b)) })
		if len(got) != 2 || title(got[0]) != fmt.Sprintf("%d programs blocked", promptBatchMax) ||
			got[1].args[len(got[1].args)-1] != "t8 wants to capture the screen.\n/usr/bin/t8" {
			t.Fatalf("unexpected split: %q", got)
		}
	})
}

// A file in the home directory shows its short path; one that cannot be
// verified gets no button, alone or with others.
func TestPermissionPromptShortAndUnverifiedPaths(t *testing.T) {
	const long = "/home/u/.bun/install/global/node_modules/vendor/bin/codex"
	for _, tc := range []struct {
		name  string
		trust permissions.Trust
		exes  []string
		want  []string
	}{
		{"replaceable", permissions.TrustReplaceable, []string{long},
			promptArgv("Clipboard access blocked", "codex wants to read and set the clipboard of every app.\n~/.bun/…/vendor/bin/codex\n"+writableWarning)},
		{"unverifiable", permissions.TrustUnverifiable, []string{long},
			plainArgv("Clipboard access blocked", "codex wants to read and set the clipboard of every app.\n~/.bun/…/vendor/bin/codex\n⚠ The executable could not be verified; no grant was offered.")},
		{"unverifiable batch", permissions.TrustUnverifiable, []string{long, "/usr/bin/b"},
			plainArgv("2 programs blocked", "• Clipboard access: ~/.bun/…/vendor/bin/codex ⚠ unverified path\n• Clipboard access: /usr/bin/b ⚠ unverified path\nSome permissions need a terminal: run neferwl permission denied.")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				exe := newMockpromptExecutables(t)
				exe.EXPECT().Identity(mock.Anything).Return(1, 2, true)
				exe.EXPECT().Trust(mock.Anything).Return(tc.trust)
				h := newPromptHarness(t, answer(""), func(p *PermissionPrompter) {
					p.executables, p.home, p.startupWindow = exe, "/home/u", promptStartupWindow
				})
				h.lookPath("notify-send", testNotifySend, nil)
				for _, path := range tc.exes {
					h.deny(path, domain.CapClipboard)
				}
				<-time.After(promptStartupWindow)
				synctest.Wait()
				assertCalls(t, h.stop(), call{testNotifySend, tc.want})
			})
		})
	}
}

// Every cap can be named in a title and described in a body.
func TestPermissionPromptNamesEveryCap(t *testing.T) {
	for _, name := range domain.CapsEvery.Names() {
		c, _ := domain.LookupCap(name)
		if capsLabel(c) == "" || len(c.Descriptions()) != 1 {
			t.Errorf("%s: label %q, descriptions %q", name, capsLabel(c), c.Descriptions())
		}
	}
}

func TestShortPath(t *testing.T) {
	const home = "/home/u"
	for _, tc := range []struct{ name, exe, home, want string }{
		{"system", "/usr/bin/grim", home, "/usr/bin/grim"},
		{"home", "/home/u/bin/tool", home, "~/bin/tool"},
		{"other user", "/home/u2/bin/tool", home, "/home/u2/bin/tool"},
		{"unknown home", "/home/u/bin/tool", "", "/home/u/bin/tool"},
		{"long in home", "/home/u/.bun/install/global/node_modules/@openai/codex-linux-x64/vendor/x86_64-unknown-linux-musl/bin/codex", home, "~/.bun/…/bin/codex"},
		{"long system", "/opt/vendor/some-application/releases/current/bin/tool", home, "/opt/…/releases/current/bin/tool"},
		{"long name", "/opt/a/b/" + strings.Repeat("n", 40), home, "/opt/…/" + strings.Repeat("n", 40)},
		{"no middle", "/opt/" + strings.Repeat("n", 40), home, "/opt/" + strings.Repeat("n", 40)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := shortPath(tc.exe, tc.home); got != tc.want {
				t.Fatalf("shortPath(%q) = %q, want %q", tc.exe, got, tc.want)
			}
		})
	}
}

// The prompter takes the home directory from the child environment.
func TestPermissionPromptHome(t *testing.T) {
	for env, want := range map[string]string{"HOME=/home/u/": "/home/u", "HOME=/": "", "HOME=rel": "", "X=1": ""} {
		if p := NewPermissionPrompter(zerowrap.Default(), clock.System{}, nil, []string{env}, nil); p.home != want {
			t.Errorf("%s: home %q, want %q", env, p.home, want)
		}
	}
}
