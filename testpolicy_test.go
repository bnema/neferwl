package main_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// This file enforces the "Mocks (hard rule)" and "Time and concurrency" sections
// of AGENTS.md on every *_test.go file in the module. It uses only the
// standard library: go/ast for the syntactic rules and go/types (fed by the
// export data reported by `go list -export`) for the double detection.
//
// Limits of rule 4 (hand-written doubles):
//   - generic interfaces and generic types are skipped;
//   - only mocked interfaces of the package under test and of its direct
//     imports are considered;
//   - packages are type-checked with the host GOOS and build tags, so files
//     for other platforms or tags are only syntax-checked (rules 1-3), never
//     type-checked for doubles.
//
// Rules 1-3 are syntactic: time functions are matched on the resolved import
// name of "time" (calls and plain value uses), dot-imports of "time" and
// "testing/synctest" are rejected, and rule 1 ignores selectors on packages
// other than testify's require and assert.

const (
	policyHint = "see AGENTS.md sections \"Mocks (hard rule)\" and \"Time and concurrency\""

	ruleNoPolling  = "no-polling-assertions"
	ruleNoSleep    = "no-sleep-outside-bubble"
	ruleNoRealtime = "no-realtime-wait-outside-bubble"
	ruleNoDoubles  = "no-hand-written-doubles"
)

// Timer sources: functions or methods declared in a package's test files
// whose results include a chan time.Time (any direction), *time.Timer or *time.Ticker.
// Matching is by name (type-light, per package directory and package name).
func isTimerType(e ast.Expr, timeName string) bool {
	isTime := func(x ast.Expr, name string) bool {
		sel, ok := x.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		id, ok := sel.X.(*ast.Ident)
		return ok && timeName != "" && id.Name == timeName && sel.Sel.Name == name
	}
	switch x := e.(type) {
	case *ast.ChanType:
		return isTime(x.Value, "Time")
	case *ast.StarExpr:
		return isTime(x.X, "Timer") || isTime(x.X, "Ticker")
	}
	return false
}

func timerSourceNames(file *ast.File) map[string]bool {
	out := make(map[string]bool)
	timeName := importName(file, "time", "time")
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Type.Results == nil {
			continue
		}
		for _, r := range fn.Type.Results.List {
			if isTimerType(r.Type, timeName) {
				out[fn.Name.Name] = true
			}
		}
	}
	return out
}

// packageTimerSources merges timer sources per directory and package name.
func packageTimerSources(files map[string]*ast.File) map[*ast.File]map[string]bool {
	groups := make(map[string]map[string]bool)
	key := func(path string, f *ast.File) string { return filepath.Dir(path) + "\x00" + f.Name.Name }
	for path, f := range files {
		k := key(path, f)
		if groups[k] == nil {
			groups[k] = make(map[string]bool)
		}
		for n := range timerSourceNames(f) {
			groups[k][n] = true
		}
	}
	out := make(map[*ast.File]map[string]bool, len(files))
	for path, f := range files {
		out[f] = groups[key(path, f)]
	}
	return out
}

var (
	generatedHeader = regexp.MustCompile(`^// Code generated .* DO NOT EDIT\.$`)

	pollingSelectors = map[string]bool{
		"Eventually": true, "Eventuallyf": true, "EventuallyWithT": true, "EventuallyWithTf": true,
		"Never": true, "Neverf": true,
	}
	realtimeFuncs = map[string]bool{
		"After": true, "NewTimer": true, "NewTicker": true, "Tick": true, "AfterFunc": true,
	}
	// contextTimeFuncs are context functions that arm a real timer.
	contextTimeFuncs = map[string]bool{
		"WithTimeout": true, "WithDeadline": true, "WithTimeoutCause": true, "WithDeadlineCause": true, "AfterFunc": true,
	}
	excludedMockDirs = []string{"internal/mocks/ports/"}
)

type policyViolation struct {
	rule string
	pos  token.Position
	msg  string
}

func (v policyViolation) String() string {
	return fmt.Sprintf("%s:%d:%d: %s", v.pos.Filename, v.pos.Line, v.pos.Column, v.msg)
}

func reportPolicy(t *testing.T, rule string, violations []policyViolation) {
	t.Helper()
	var lines []string
	for _, v := range violations {
		if v.rule == rule {
			lines = append(lines, v.String())
		}
	}
	if len(lines) == 0 {
		return
	}
	sort.Strings(lines)
	t.Errorf("%d violation(s) of %s (%s):\n%s", len(lines), rule, policyHint, strings.Join(lines, "\n"))
}

// policyExcludedPath reports whether a slash-separated, module-relative path
// is outside the policy by location or file name.
func policyExcludedPath(rel string) bool {
	rel = filepath.ToSlash(rel)
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".worktrees" || seg == "vendor" || seg == "testdata" {
			return true
		}
	}
	for _, dir := range excludedMockDirs {
		if strings.HasPrefix(rel, dir) {
			return true
		}
	}
	return false
}

func isGeneratedFile(file *ast.File) bool {
	for _, group := range file.Comments {
		if group.Pos() >= file.Package {
			break
		}
		for _, c := range group.List {
			if generatedHeader.MatchString(c.Text) {
				return true
			}
		}
	}
	return false
}

// directiveReason returns the reason of a `//testpolicy:<name> <reason>`
// comment line, and whether the directive is present with a non-empty reason.
func directiveReason(text, name string) bool {
	prefix := "//testpolicy:" + name
	if !strings.HasPrefix(text, prefix) {
		return false
	}
	rest := text[len(prefix):]
	if rest == "" || (rest[0] != ' ' && rest[0] != '\t') {
		return false
	}
	return strings.TrimSpace(rest) != ""
}

func docHasDirective(doc *ast.CommentGroup, name string) bool {
	if doc == nil {
		return false
	}
	for _, c := range doc.List {
		if directiveReason(c.Text, name) {
			return true
		}
	}
	return false
}

func importName(file *ast.File, path, def string) string {
	for _, spec := range file.Imports {
		p, err := strconv.Unquote(spec.Path.Value)
		if err != nil || p != path {
			continue
		}
		if spec.Name != nil {
			return spec.Name.Name
		}
		return def
	}
	return ""
}

// importedPackages maps each named import of file to its path, using the last
// path element as the default name. Blank and dot imports are omitted.
func importedPackages(file *ast.File) map[string]string {
	out := make(map[string]string)
	for _, spec := range file.Imports {
		p, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		name := p[strings.LastIndex(p, "/")+1:]
		if spec.Name != nil {
			name = spec.Name.Name
		}
		if name == "_" || name == "." {
			continue
		}
		out[name] = p
	}
	return out
}

func isTestifyAssertPath(p string) bool {
	return p == "github.com/stretchr/testify/require" || p == "github.com/stretchr/testify/assert"
}

// checkPolicySyntax applies rules 1-3 to one parsed file.
func checkPolicySyntax(fset *token.FileSet, file *ast.File) []policyViolation {
	return checkPolicySyntaxPkg(fset, file, timerSourceNames(file))
}

// checkPolicySyntaxPkg is checkPolicySyntax with the package's timer sources.
func checkPolicySyntaxPkg(fset *token.FileSet, file *ast.File, sources map[string]bool) []policyViolation {
	timeName := importName(file, "time", "time")
	synctestName := importName(file, "testing/synctest", "synctest")
	runtimeName := importName(file, "runtime", "runtime")
	contextName := importName(file, "context", "context")

	sleepDirectiveLines := make(map[int]token.Pos)
	usedSleepDirectives := make(map[int]bool)
	for _, group := range file.Comments {
		for _, c := range group.List {
			if directiveReason(c.Text, "sleep") {
				sleepDirectiveLines[fset.Position(c.Pos()).Line] = c.Pos()
			}
		}
	}

	imported := importedPackages(file)

	isPkgSel := func(sel *ast.SelectorExpr, pkg string) (string, bool) {
		if pkg == "" || pkg == "_" || pkg == "." {
			return "", false
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok || id.Name != pkg {
			return "", false
		}
		return sel.Sel.Name, true
	}

	isPkgCall := func(call *ast.CallExpr, pkg string) (string, bool) {
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return "", false
		}
		return isPkgSel(sel, pkg)
	}

	var out []policyViolation
	add := func(rule string, pos token.Pos, format string, args ...any) {
		out = append(out, policyViolation{rule: rule, pos: fset.Position(pos), msg: fmt.Sprintf(format, args...)})
	}

	for _, spec := range file.Imports {
		p, err := strconv.Unquote(spec.Path.Value)
		if err != nil || spec.Name == nil || spec.Name.Name != "." {
			continue
		}
		if p == "time" || p == "testing/synctest" {
			add(ruleNoSleep, spec.Pos(), "dot-import of %q hides time and bubble use from the policy; use a named import", p)
		}
	}

	type scope struct {
		bubble   bool
		realtime bool // enclosing top-level func allows real-time waits
	}
	usedRealtime := false
	var walk func(node ast.Node, sc scope)
	walk = func(node ast.Node, sc scope) {
		ast.Inspect(node, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if pollingSelectors[sel.Sel.Name] {
					other := false
					if id, ok := sel.X.(*ast.Ident); ok {
						if path, isPkg := imported[id.Name]; isPkg && !isTestifyAssertPath(path) {
							other = true
						}
					}
					if !other {
						add(ruleNoPolling, sel.Pos(), "%s is a polling assertion; use synctest.Test with synctest.Wait", sel.Sel.Name)
					}
				}
				if name, ok := isPkgSel(sel, contextName); ok && contextTimeFuncs[name] && !sc.bubble {
					if sc.realtime {
						usedRealtime = true
					} else {
						add(ruleNoRealtime, sel.Pos(), "context.%s outside a synctest bubble (mark the func `//testpolicy:realtime <reason>`)", name)
					}
				}
				if name, ok := isPkgSel(sel, timeName); ok {
					switch {
					case name == "Sleep":
						line := fset.Position(sel.Pos()).Line
						if !sc.bubble {
							covered := false
							for _, l := range []int{line, line - 1} {
								if sleepDirectiveLines[l].IsValid() {
									covered, usedSleepDirectives[l] = true, true
								}
							}
							if !covered {
								add(ruleNoSleep, sel.Pos(), "time.Sleep outside a synctest bubble (add a `//testpolicy:sleep <reason>` directive only for fake-time helpers)")
							}
						}
					case realtimeFuncs[name]:
						if !sc.bubble && sc.realtime {
							usedRealtime = true
						} else if !sc.bubble {
							add(ruleNoRealtime, sel.Pos(), "time.%s outside a synctest bubble (mark the func `//testpolicy:realtime <reason>`)", name)
						}
					}
				}
				return true
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if callee := calleeName(call); callee != "" && sources[callee] && !isPkgCallTo(call, timeName) && !sc.bubble {
				if sc.realtime {
					usedRealtime = true
				} else {
					add(ruleNoRealtime, call.Pos(), "call to timer-returning helper %s outside a synctest bubble (annotate the calling func `//testpolicy:realtime <reason>`; annotating the helper does not cover callers)", callee)
				}
			}
			if name, ok := isPkgCall(call, synctestName); ok && name == "Test" {
				walk(call.Fun, sc)
				for _, arg := range call.Args {
					if lit, ok := arg.(*ast.FuncLit); ok {
						walk(lit.Body, scope{bubble: true, realtime: sc.realtime})
					} else {
						walk(arg, sc)
					}
				}
				return false
			}
			return true
		})
	}

	for _, decl := range file.Decls {
		sc := scope{}
		directive := false
		var fn *ast.FuncDecl
		if f, ok := decl.(*ast.FuncDecl); ok {
			fn = f
			n := fn.Name.Name
			directive = docHasDirective(fn.Doc, "realtime")
			sc.realtime = directive ||
				strings.HasPrefix(n, "Benchmark") || strings.HasPrefix(n, "Fuzz") || strings.HasPrefix(n, "Example")
		}
		usedRealtime = false
		walk(decl, sc)
		if directive && !usedRealtime {
			add(ruleNoRealtime, fn.Doc.Pos(), "//testpolicy:realtime on %s, which has no real-time wait outside a bubble; remove the unused directive", fn.Name.Name)
		}
		checkBusyPoll(decl, timeName, runtimeName, sources, add)
		checkDeadlineLoops(decl, timeName, add)
		checkTickerLoops(decl, timeName, synctestName, sources, add)
	}
	for _, line := range slices.Sorted(maps.Keys(sleepDirectiveLines)) {
		if !usedSleepDirectives[line] {
			add(ruleNoSleep, sleepDirectiveLines[line], "//testpolicy:sleep covers no time.Sleep outside a synctest bubble; remove the unused directive")
		}
	}
	return out
}

func calleeName(call *ast.CallExpr) string {
	switch f := call.Fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}

// isPkgCallTo reports whether call is pkg.Fn(...), so that e.g. time.After is
// not treated as a call to a same-named test helper.
func isPkgCallTo(call *ast.CallExpr, pkg string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && pkg != "" && id.Name == pkg
}

// timeValues returns the names of variables and parameters in decl that are
// syntactically time.Time values: typed time.Time, or assigned from a time
// expression (see isTimeExpr). Matching is by name, not by scope.
func timeValues(decl ast.Decl, timeName string) map[string]bool {
	vars := make(map[string]bool)
	isTimeType := func(e ast.Expr) bool {
		sel, ok := e.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		id, ok := sel.X.(*ast.Ident)
		return ok && timeName != "" && id.Name == timeName && sel.Sel.Name == "Time"
	}
	for range 3 {
		ast.Inspect(decl, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Field:
				if isTimeType(x.Type) {
					for _, name := range x.Names {
						vars[name.Name] = true
					}
				}
			case *ast.AssignStmt:
				if len(x.Lhs) == len(x.Rhs) {
					for i, r := range x.Rhs {
						if id, ok := x.Lhs[i].(*ast.Ident); ok && isTimeExpr(r, timeName, vars) {
							vars[id.Name] = true
						}
					}
				}
			case *ast.ValueSpec:
				for i, name := range x.Names {
					if (x.Type != nil && isTimeType(x.Type)) || (len(x.Names) == len(x.Values) && isTimeExpr(x.Values[i], timeName, vars)) {
						vars[name.Name] = true
					}
				}
			}
			return true
		})
	}
	return vars
}

// timeChainMethods are time.Time methods that return a time.Time.
var timeChainMethods = map[string]bool{
	"Add": true, "AddDate": true, "Truncate": true, "Round": true, "UTC": true, "Local": true, "In": true,
}

// isTimeExpr reports whether e is syntactically a time.Time: a known time
// variable, time.Now()/Unix/Date/..., a time.Time literal, or a chain of
// time-returning methods on one of those.
func isTimeExpr(e ast.Expr, timeName string, vars map[string]bool) bool {
	switch x := e.(type) {
	case *ast.ParenExpr:
		return isTimeExpr(x.X, timeName, vars)
	case *ast.Ident:
		return vars[x.Name]
	case *ast.CompositeLit:
		sel, ok := x.Type.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		id, ok := sel.X.(*ast.Ident)
		return ok && timeName != "" && id.Name == timeName && sel.Sel.Name == "Time"
	case *ast.CallExpr:
		sel, ok := x.Fun.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		if id, ok := sel.X.(*ast.Ident); ok && timeName != "" && id.Name == timeName {
			switch sel.Sel.Name {
			case "Now", "Unix", "UnixMilli", "UnixMicro", "Date", "Parse":
				return true
			}
			return false
		}
		return timeChainMethods[sel.Sel.Name] && isTimeExpr(sel.X, timeName, vars)
	}
	return false
}

// checkDeadlineLoops flags for and range loops that poll the wall clock:
// their condition, post statement or body (outside nested func literals)
// calls time.Now/Since/Until, or compares a time.Time (Before/After/Compare/
// Equal/Sub on a receiver that is syntactically a time value, so timestamp
// order assertions on other types are not flagged). In range loops (a fixed
// bound, not a wait) only the comparisons count: time.Now/Since there
// measure durations.
func checkDeadlineLoops(decl ast.Decl, timeName string, add func(string, token.Pos, string, ...any)) {
	vars := timeValues(decl, timeName)
	ast.Inspect(decl, func(n ast.Node) bool {
		var parts []ast.Node
		var pos token.Pos
		rangeLoop := false
		switch loop := n.(type) {
		case *ast.ForStmt:
			pos = loop.Pos()
			if loop.Cond != nil {
				parts = append(parts, loop.Cond)
			}
			if loop.Post != nil {
				parts = append(parts, loop.Post)
			}
			parts = append(parts, loop.Body)
		case *ast.RangeStmt:
			parts, pos, rangeLoop = []ast.Node{loop.Body}, loop.Pos(), true
		default:
			return true
		}
		found := ""
		for _, part := range parts {
			if found != "" {
				continue
			}
			ast.Inspect(part, func(m ast.Node) bool {
				if _, ok := m.(*ast.FuncLit); ok || found != "" {
					return false
				}
				call, ok := m.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if id, ok := sel.X.(*ast.Ident); ok && timeName != "" && id.Name == timeName {
					switch sel.Sel.Name {
					case "Now", "Since", "Until":
						if !rangeLoop {
							found = "time." + sel.Sel.Name
						}
					}
				} else {
					switch sel.Sel.Name {
					case "Before", "After", "Compare", "Equal", "Sub":
						if isTimeExpr(sel.X, timeName, vars) {
							found = "." + sel.Sel.Name
						}
					}
				}
				return true
			})
		}
		if found != "" {
			add(ruleNoPolling, pos, "loop polls the wall clock (%s) for a deadline; wait on a real event, use one bounded channel deadline, or synctest.Wait in a bubble", found)
		}
		return true
	})
}

// checkTickerLoops flags loops (outside synctest.Test func literals) whose
// select pairs a ticker case with a deadline case (time.After, a timer or
// timer-source value, ctx.Done()) and has no event receive or send case: that
// re-checks state on every tick, which is polling. A select with any other
// case waits for a real event and is not flagged.
func checkTickerLoops(decl ast.Decl, timeName, synctestName string, sources map[string]bool, add func(string, token.Pos, string, ...any)) {
	timePkgCall := func(e ast.Expr, names ...string) bool {
		call, ok := e.(*ast.CallExpr)
		if !ok {
			return false
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		id, ok := sel.X.(*ast.Ident)
		return ok && timeName != "" && id.Name == timeName && slices.Contains(names, sel.Sel.Name)
	}
	tickers, deadlines := make(map[string]bool), make(map[string]bool)
	isTicker := func(e ast.Expr) bool {
		return timePkgCall(e, "NewTicker", "Tick")
	}
	isDeadline := func(e ast.Expr) bool {
		if timePkgCall(e, "After", "NewTimer") {
			return true
		}
		call, ok := e.(*ast.CallExpr)
		if !ok || timePkgCall(e, "Now") {
			return false
		}
		return sources[calleeName(call)]
	}
	for range 2 {
		ast.Inspect(decl, func(n ast.Node) bool {
			assign := func(name string, v ast.Expr) {
				if isTicker(v) {
					tickers[name] = true
				}
				if isDeadline(v) {
					deadlines[name] = true
				}
			}
			switch x := n.(type) {
			case *ast.AssignStmt:
				if len(x.Lhs) == len(x.Rhs) {
					for i, r := range x.Rhs {
						if id, ok := x.Lhs[i].(*ast.Ident); ok {
							assign(id.Name, r)
						}
					}
				}
			case *ast.ValueSpec:
				if len(x.Names) == len(x.Values) {
					for i, r := range x.Values {
						assign(x.Names[i].Name, r)
					}
				}
			}
			return true
		})
	}
	// classify returns "ticker", "deadline" or "" for a received expression.
	classify := func(e ast.Expr) string {
		for {
			p, ok := e.(*ast.ParenExpr)
			if !ok {
				break
			}
			e = p.X
		}
		switch x := e.(type) {
		case *ast.Ident:
			if tickers[x.Name] {
				return "ticker"
			}
			if deadlines[x.Name] {
				return "deadline"
			}
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && x.Sel.Name == "C" {
				if tickers[id.Name] {
					return "ticker"
				}
				if deadlines[id.Name] {
					return "deadline"
				}
			}
			if x.Sel.Name == "C" && isTicker(x.X) {
				return "ticker"
			}
			if x.Sel.Name == "C" && isDeadline(x.X) {
				return "deadline"
			}
		case *ast.CallExpr:
			if isTicker(x) {
				return "ticker"
			}
			if isDeadline(x) {
				return "deadline"
			}
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Done" && len(x.Args) == 0 {
				return "deadline"
			}
		}
		return ""
	}
	commKind := func(c ast.Stmt) string {
		var e ast.Expr
		switch x := c.(type) {
		case *ast.SendStmt:
			return "event"
		case *ast.ExprStmt:
			e = x.X
		case *ast.AssignStmt:
			if len(x.Rhs) == 1 {
				e = x.Rhs[0]
			}
		}
		u, ok := e.(*ast.UnaryExpr)
		if !ok || u.Op != token.ARROW {
			return "event"
		}
		if k := classify(u.X); k != "" {
			return k
		}
		return "event"
	}
	flagged := make(map[token.Pos]bool)
	ast.Inspect(decl, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Test" {
				if id, ok := sel.X.(*ast.Ident); ok && synctestName != "" && id.Name == synctestName {
					return false // bubbles run on fake time
				}
			}
		}
		var body *ast.BlockStmt
		switch x := n.(type) {
		case *ast.ForStmt:
			body = x.Body
		case *ast.RangeStmt:
			body = x.Body
		default:
			return true
		}
		ast.Inspect(body, func(m ast.Node) bool {
			if _, ok := m.(*ast.FuncLit); ok {
				return false
			}
			sel, ok := m.(*ast.SelectStmt)
			if !ok || flagged[sel.Pos()] {
				return true
			}
			ticker, deadline, event := false, false, false
			for _, cl := range sel.Body.List {
				cc := cl.(*ast.CommClause)
				if cc.Comm == nil {
					continue
				}
				switch commKind(cc.Comm) {
				case "ticker":
					ticker = true
				case "deadline":
					deadline = true
				default:
					event = true
				}
			}
			if ticker && deadline && !event {
				flagged[sel.Pos()] = true
				add(ruleNoPolling, sel.Pos(), "loop selects on a ticker and a deadline with no event case: that re-checks state on every tick; wait on a real event, or use synctest.Wait in a bubble")
			}
			return true
		})
		return true
	})
}

// checkBusyPoll implements ruleNoPolling for spin loops in one declaration.
func checkBusyPoll(decl ast.Decl, timeName, runtimeName string, sources map[string]bool, add func(string, token.Pos, string, ...any)) {
	timerVars := make(map[string]bool)
	var isTimer func(e ast.Expr) bool
	isTimer = func(e ast.Expr) bool {
		switch x := e.(type) {
		case *ast.ParenExpr:
			return isTimer(x.X)
		case *ast.Ident:
			return timerVars[x.Name]
		case *ast.SelectorExpr:
			return x.Sel.Name == "C"
		case *ast.CallExpr:
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && timeName != "" && id.Name == timeName {
					switch sel.Sel.Name {
					case "After", "NewTimer", "NewTicker", "Tick":
						return true
					}
					return false
				}
			}
			return sources[calleeName(x)]
		}
		return false
	}
	// Variables assigned from timer expressions; iterate to propagate.
	for range 3 {
		ast.Inspect(decl, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				if len(x.Lhs) == len(x.Rhs) {
					for i, r := range x.Rhs {
						if id, ok := x.Lhs[i].(*ast.Ident); ok && isTimer(r) {
							timerVars[id.Name] = true
						}
					}
				}
			case *ast.ValueSpec:
				if len(x.Names) == len(x.Values) {
					for i, r := range x.Values {
						if isTimer(r) {
							timerVars[x.Names[i].Name] = true
						}
					}
				}
			}
			return true
		})
	}
	flagged := make(map[token.Pos]bool)
	recvTimer := func(c ast.Stmt) bool {
		var e ast.Expr
		switch x := c.(type) {
		case *ast.ExprStmt:
			e = x.X
		case *ast.AssignStmt:
			if len(x.Rhs) == 1 {
				e = x.Rhs[0]
			}
		}
		u, ok := e.(*ast.UnaryExpr)
		return ok && u.Op == token.ARROW && isTimer(u.X)
	}
	ast.Inspect(decl, func(n ast.Node) bool {
		var body *ast.BlockStmt
		switch x := n.(type) {
		case *ast.ForStmt:
			body = x.Body
		case *ast.RangeStmt:
			body = x.Body
		default:
			return true
		}
		ast.Inspect(body, func(m ast.Node) bool {
			switch x := m.(type) {
			case *ast.FuncLit:
				return false
			case *ast.CallExpr:
				if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Gosched" {
					if id, ok := sel.X.(*ast.Ident); ok && runtimeName != "" && id.Name == runtimeName && !flagged[x.Pos()] {
						flagged[x.Pos()] = true
						add(ruleNoPolling, x.Pos(), "runtime.Gosched in a loop is a busy-poll; wait on a real event, or use synctest.Wait in a bubble")
					}
				}
			case *ast.SelectStmt:
				hasDefault, hasTimer := false, false
				for _, cl := range x.Body.List {
					cc := cl.(*ast.CommClause)
					if cc.Comm == nil {
						hasDefault = true
					} else if recvTimer(cc.Comm) {
						hasTimer = true
					}
				}
				if hasDefault && hasTimer && !flagged[x.Pos()] {
					flagged[x.Pos()] = true
					add(ruleNoPolling, x.Pos(), "loop with select-default and a timer deadline is a busy-poll; wait on a real event, or use synctest.Wait in a bubble")
				}
			}
			return true
		})
		return true
	})
}

func parsePolicyFile(fset *token.FileSet, path string, src any) (*ast.File, error) {
	return parser.ParseFile(fset, path, src, parser.ParseComments|parser.SkipObjectResolution)
}

// policyTestFiles lists the module's non-excluded, non-generated test files.
func policyTestFiles(t *testing.T) (*token.FileSet, map[string]*ast.File) {
	t.Helper()
	fset := token.NewFileSet()
	files := make(map[string]*ast.File)
	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			name := entry.Name()
			if name == ".git" || name == ".worktrees" || name == "vendor" || name == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") || policyExcludedPath(path) {
			return nil
		}
		file, err := parsePolicyFile(fset, path, nil)
		if err != nil {
			return err
		}
		if isGeneratedFile(file) {
			return nil
		}
		files[path] = file
		return nil
	})
	if err != nil {
		t.Fatalf("walking repository: %v", err)
	}
	return fset, files
}

func syntacticViolations(t *testing.T) []policyViolation {
	t.Helper()
	fset, files := policyTestFiles(t)
	var all []policyViolation
	sources := packageTimerSources(files)
	for _, file := range files {
		all = append(all, checkPolicySyntaxPkg(fset, file, sources[file])...)
	}
	return all
}

func TestTestPolicyNoPollingAssertions(t *testing.T) {
	reportPolicy(t, ruleNoPolling, syntacticViolations(t))
}

func TestTestPolicyNoSleepOutsideBubble(t *testing.T) {
	reportPolicy(t, ruleNoSleep, syntacticViolations(t))
}

func TestTestPolicyNoRealtimeWaits(t *testing.T) {
	reportPolicy(t, ruleNoRealtime, syntacticViolations(t))
}

func TestTestPolicyNegativeFixtures(t *testing.T) {
	const header = "package p\n\nimport (\n\t\"context\"\n\t\"runtime\"\n\t\"testing\"\n\t\"testing/synctest\"\n\t\"time\"\n\n\t\"github.com/stretchr/testify/require\"\n)\n\nvar _ = require.True\nvar _ = synctest.Wait\nvar _ = time.Second\nvar _ = runtime.Gosched\nvar _ = context.Background\n\n"
	tests := []struct {
		name string
		src  string
		want []string // rule names, one per expected violation
	}{
		{"eventually", "func TestX(t *testing.T) { require.Eventually(t, nil, 0, 0) }", []string{ruleNoPolling}},
		{"never-f via assert alias", "func TestX(t *testing.T) { a := require.New(t); a.Neverf(nil, 0, 0, \"x\") }", []string{ruleNoPolling}},
		{"sleep violation", "func TestX(t *testing.T) { time.Sleep(time.Second) }", []string{ruleNoSleep}},
		{"sleep in bubble", "func TestX(t *testing.T) { synctest.Test(t, func(t *testing.T) { t.Run(\"a\", func(t *testing.T) { time.Sleep(1) }) }) }", nil},
		{"sleep after bubble", "func TestX(t *testing.T) { synctest.Test(t, func(t *testing.T) {}); time.Sleep(1) }", []string{ruleNoSleep}},
		{"sleep directive line above", "func h() {\n\t//testpolicy:sleep fake-time helper called from bubbles\n\ttime.Sleep(1)\n}", nil},
		{"sleep directive same line", "func h() {\n\ttime.Sleep(1) //testpolicy:sleep subprocess body\n}", nil},
		{"sleep directive without reason", "func h() {\n\t//testpolicy:sleep\n\ttime.Sleep(1)\n}", []string{ruleNoSleep}},
		{"sleep directive blank reason", "func h() {\n\t//testpolicy:sleep   \n\ttime.Sleep(1)\n}", []string{ruleNoSleep}},
		{"sleep directive two lines away", "func h() {\n\t//testpolicy:sleep reason\n\n\ttime.Sleep(1)\n}", []string{ruleNoSleep, ruleNoSleep}},
		{"sleep directive unused without sleep", "func h() {\n\t//testpolicy:sleep reason\n}", []string{ruleNoSleep}},
		{"sleep directive unused in bubble", "func TestX(t *testing.T) { synctest.Test(t, func(t *testing.T) {\n\ttime.Sleep(1) //testpolicy:sleep reason\n}) }", []string{ruleNoSleep}},
		{"timer violation", "func h() { <-time.After(1); time.NewTimer(1); time.NewTicker(1); time.Tick(1); time.AfterFunc(1, nil) }", []string{ruleNoRealtime, ruleNoRealtime, ruleNoRealtime, ruleNoRealtime, ruleNoRealtime}},
		{"timer in bubble", "func TestX(t *testing.T) { synctest.Test(t, func(t *testing.T) { <-time.After(1) }) }", nil},
		{"timer in realtime directive func", "// pollUntil polls.\n//testpolicy:realtime shared helper for real-I/O tests\nfunc pollUntil() { time.NewTicker(1) }", nil},
		{"realtime directive without reason", "//testpolicy:realtime\nfunc pollUntil() { time.NewTicker(1) }", []string{ruleNoRealtime}},
		{"timer in benchmark", "func BenchmarkX(b *testing.B) { <-time.After(1) }", nil},
		{"timer in fuzz and example", "func FuzzX(f *testing.F) { time.Tick(1) }\nfunc ExampleX() { time.Tick(1) }", nil},
		{"time.After as value", "func h() { f := time.After; _ = f }", []string{ruleNoRealtime}},
		{"time.Sleep as value", "func h() { run(time.Sleep) }\nfunc run(func(time.Duration)) {}", []string{ruleNoSleep}},
		{"time.After value in bubble", "func TestX(t *testing.T) { synctest.Test(t, func(t *testing.T) { f := time.After; _ = f }) }", nil},
		{"polling on other package", "func h() { _ = testing.Eventually }", nil},
		{"polling on non-package receiver", "func h(r interface{ Eventually() }) { r.Eventually() }", []string{ruleNoPolling}},
		{"polling via assert package", "func h() { _ = require.Never }", []string{ruleNoPolling}},
		{"sleep not allowed by real I/O", "func TestX(t *testing.T) { time.Sleep(1) }", []string{ruleNoSleep}},
		{"wrapper caller flagged", "func dl(d time.Duration) <-chan time.Time { return nil }\nfunc h() { <-dl(1) }", []string{ruleNoRealtime}},
		{"wrapper method and timer results", "type s struct{}\nfunc (s) tm() *time.Timer { return nil }\nfunc (s) tk() (int, *time.Ticker) { return 0, nil }\nfunc h(x s) { x.tm(); x.tk() }", []string{ruleNoRealtime, ruleNoRealtime}},
		{"wrapper caller in annotated func", "func dl() <-chan time.Time { return nil }\n//testpolicy:realtime waits on socket\nfunc h() { <-dl() }", nil},
		{"wrapper caller in bubble", "func dl() <-chan time.Time { return nil }\nfunc TestX(t *testing.T) { synctest.Test(t, func(t *testing.T) { <-dl() }) }", nil},
		{"wrapper annotation does not cover callers", "//testpolicy:realtime helper\nfunc dl() <-chan time.Time { return time.After(1) }\nfunc h() { <-dl() }", []string{ruleNoRealtime}},
		{"helper without timer result ok", "//testpolicy:realtime waits on socket\nfunc until() { time.AfterFunc(1, nil) }\nfunc h() { until() }", nil},
		{"gosched loop flagged", "func h(c func() bool) { for !c() { runtime.Gosched() } }", []string{ruleNoPolling}},
		{"gosched loop in bubble flagged", "func TestX(t *testing.T) { synctest.Test(t, func(t *testing.T) { for { runtime.Gosched() } }) }", []string{ruleNoPolling}},
		{"select default deadline loop flagged", "//testpolicy:realtime x\nfunc h(c func() bool) {\n\tdl := time.After(1)\n\tfor !c() {\n\t\tselect {\n\t\tcase <-dl:\n\t\t\treturn\n\t\tdefault:\n\t\t}\n\t}\n}", []string{ruleNoPolling}},
		{"select default ticker loop flagged", "func TestX(t *testing.T) { synctest.Test(t, func(t *testing.T) { tk := time.NewTicker(1); for { select { case <-tk.C: default: } } }) }", []string{ruleNoPolling}},
		{"select default helper deadline flagged", "func dl() <-chan time.Time { return nil }\n//testpolicy:realtime x\nfunc h() { d := dl(); for { select { case <-d: default: } } }", []string{ruleNoPolling}},
		{"non-blocking drain not flagged", "func h(ch chan int) { for { select { case <-ch: default: return } } }", nil},
		{"deadline loop time.Now", "func h(c func() bool) { for !c() { if time.Now().After(time.Time{}) { return } } }", []string{ruleNoPolling}},
		{"deadline loop time.Since in cond", "func h() { for time.Since(time.Time{}) < 1 { } }", []string{ruleNoPolling}},
		{"deadline loop in bubble", "func TestX(t *testing.T) { synctest.Test(t, func(t *testing.T) { for time.Until(time.Time{}) > 0 { } }) }", []string{ruleNoPolling}},
		{"deadline loop Before on variable", "func h(dl time.Time, c func() bool) { for !c() { if dl.Before(time.Time{}) { return } } }", []string{ruleNoPolling}},
		{"time.Now in func lit inside loop ok", "func h() { for i := 0; i < 2; i++ { _ = func() { _ = time.Now() } } }", nil},
		{"time.Now outside loop ok", "func h() { _ = time.Now() }", nil},
		{"context.WithTimeout flagged", "func h(c context.Context) { context.WithTimeout(c, 1); context.WithDeadline(c, time.Time{}); context.AfterFunc(c, nil) }", []string{ruleNoRealtime, ruleNoRealtime, ruleNoRealtime}},
		{"context.WithTimeout in bubble", "func TestX(t *testing.T) { synctest.Test(t, func(t *testing.T) { context.WithTimeout(context.Background(), 1) }) }", nil},
		{"context.WithTimeout in realtime func", "//testpolicy:realtime socket\nfunc h() { context.WithTimeout(context.Background(), 1) }", nil},
		{"bidirectional time chan helper", "func dl() chan time.Time { return nil }\nfunc h() { <-dl() }", []string{ruleNoRealtime}},
		{"send-only time chan helper", "func dl() chan<- time.Time { return nil }\nfunc h() { dl() }", []string{ruleNoRealtime}},
		{"select default field timer chain", "//testpolicy:realtime x\nfunc h(x struct{ timer *time.Timer }) { _ = time.After(1); for { select { case <-x.timer.C: default: } } }", []string{ruleNoPolling}},
		{"named func passed to synctest.Test is not a bubble", "func body(t *testing.T) { <-time.After(1) }\nfunc TestX(t *testing.T) { synctest.Test(t, body) }", []string{ruleNoRealtime}},
		{"unused realtime directive", "//testpolicy:realtime nothing waits\nfunc h() {}", []string{ruleNoRealtime}},
		{"realtime directive only used in bubble", "//testpolicy:realtime x\nfunc TestX(t *testing.T) { synctest.Test(t, func(t *testing.T) { <-time.After(1) }) }", []string{ruleNoRealtime}},
		{"realtime directive used by timer helper", "func dl() <-chan time.Time { return nil }\n//testpolicy:realtime x\nfunc h() { <-dl() }", nil},
		{"ticker+timeout loop flagged", "//testpolicy:realtime x\nfunc h(c func() bool) {\n\ttk := time.NewTicker(1)\n\tdl := time.After(1)\n\tfor {\n\t\tselect {\n\t\tcase <-tk.C:\n\t\t\tif c() { return }\n\t\tcase <-dl:\n\t\t\treturn\n\t\t}\n\t}\n}", []string{ruleNoPolling}},
		{"ticker+ctx.Done loop flagged", "//testpolicy:realtime x\nfunc h(ctx context.Context, c func() bool) {\n\ttk := time.NewTicker(1)\n\tfor {\n\t\tselect {\n\t\tcase <-tk.C:\n\t\t\tif c() { return }\n\t\tcase <-ctx.Done():\n\t\t\treturn\n\t\t}\n\t}\n}", []string{ruleNoPolling}},
		{"ticker+timer.C loop in range flagged", "//testpolicy:realtime x\nfunc h(c func() bool) {\n\ttk := time.NewTicker(1)\n\ttm := time.NewTimer(1)\n\tfor range 3 {\n\t\tselect {\n\t\tcase <-tk.C:\n\t\tcase <-tm.C:\n\t\t}\n\t}\n}", []string{ruleNoPolling}},
		{"ticker+deadline+event loop ok", "//testpolicy:realtime x\nfunc h(ev chan int) {\n\ttk := time.NewTicker(1)\n\tdl := time.After(1)\n\tfor {\n\t\tselect {\n\t\tcase <-tk.C:\n\t\tcase <-dl:\n\t\t\treturn\n\t\tcase <-ev:\n\t\t}\n\t}\n}", nil},
		{"ticker+ctx+send producer loop ok", "//testpolicy:realtime x\nfunc h(ctx context.Context, out chan int) {\n\ttk := time.NewTicker(1)\n\tfor {\n\t\tselect {\n\t\tcase <-tk.C:\n\t\tcase out <- 1:\n\t\tcase <-ctx.Done():\n\t\t\treturn\n\t\t}\n\t}\n}", nil},
		{"ticker+deadline loop in bubble ok", "func TestX(t *testing.T) { synctest.Test(t, func(t *testing.T) { tk := time.NewTicker(1); dl := time.After(1); for { select { case <-tk.C: case <-dl: return } } }) }", nil},
		{"ticker only loop ok", "//testpolicy:realtime x\nfunc h() { tk := time.NewTicker(1); for { select { case <-tk.C: } } }", nil},
		{"timestamp order Before on non-time ok", "type ev struct{ at int }\nfunc (ev) Before(ev) bool { return true }\nfunc h(evs []ev) { for i := 1; i < len(evs); i++ { if !evs[i-1].Before(evs[i]) { return } } }", nil},
		{"time param After in loop flagged", "func h(dl time.Time, c func() bool) { for !c() { if dl.After(dl) { return } } }", []string{ruleNoPolling}},
		{"time var from Now().Add Equal flagged", "func h(c func() bool) { dl := time.Now().Add(1); for !c() { _ = dl.Equal(dl) } }", []string{ruleNoPolling}},
		{"time Compare and Sub flagged", "func h(a, b time.Time) { for i := 0; i < 2; i++ { _ = a.Compare(b) }; for i := 0; i < 2; i++ { _ = a.Sub(b) } }", []string{ruleNoPolling, ruleNoPolling}},
		{"range loop time.Now measurement ok", "func h(xs []int) { for range xs { _ = time.Since(time.Now()) } }", nil},
		{"range loop time After flagged", "func h(xs []int, d time.Time) { for range xs { _ = d.After(d) } }", []string{ruleNoPolling}},
		{"gosched outside loop not flagged", "func h() { runtime.Gosched() }", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fset := token.NewFileSet()
			file, err := parsePolicyFile(fset, "fixture_test.go", header+tt.src)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			var got []string
			for _, v := range checkPolicySyntax(fset, file) {
				got = append(got, v.rule)
			}
			sort.Strings(got)
			want := append([]string(nil), tt.want...)
			sort.Strings(want)
			if strings.Join(got, ",") != strings.Join(want, ",") {
				t.Fatalf("violations = %v, want %v", got, want)
			}
		})
	}

	t.Run("renamed imports", func(t *testing.T) {
		src := "package p\nimport (\n\tclk \"time\"\n\tsyn \"testing/synctest\"\n\t\"testing\"\n)\nfunc TestX(t *testing.T) {\n\tclk.Sleep(1)\n\tsyn.Test(t, func(t *testing.T) { clk.Sleep(1) })\n}\n"
		fset := token.NewFileSet()
		file, err := parsePolicyFile(fset, "fixture_test.go", src)
		if err != nil {
			t.Fatal(err)
		}
		vs := checkPolicySyntax(fset, file)
		if len(vs) != 1 || vs[0].rule != ruleNoSleep || vs[0].pos.Line != 8 {
			t.Fatalf("violations = %v, want one sleep violation on line 8", vs)
		}
	})

	t.Run("dot imports", func(t *testing.T) {
		src := "package p\nimport (\n\t. \"time\"\n\t. \"testing/synctest\"\n)\n"
		fset := token.NewFileSet()
		file, err := parsePolicyFile(fset, "fixture_test.go", src)
		if err != nil {
			t.Fatal(err)
		}
		vs := checkPolicySyntax(fset, file)
		if len(vs) != 2 || vs[0].rule != ruleNoSleep || vs[1].rule != ruleNoSleep {
			t.Fatalf("violations = %v, want two %s violations", vs, ruleNoSleep)
		}
	})

	t.Run("hand-written mock-named test file is scanned", func(t *testing.T) {
		src := "package p\nimport \"time\"\nfunc h() { time.Sleep(1) }\n"
		if policyExcludedPath("internal/app/foo_mock_test.go") {
			t.Fatal("foo_mock_test.go must not be excluded by name")
		}
		fset := token.NewFileSet()
		file, err := parsePolicyFile(fset, "foo_mock_test.go", src)
		if err != nil {
			t.Fatal(err)
		}
		if isGeneratedFile(file) {
			t.Fatal("file without generated header reported as generated")
		}
		vs := checkPolicySyntax(fset, file)
		if len(vs) != 1 || vs[0].rule != ruleNoSleep {
			t.Fatalf("violations = %v, want one sleep violation", vs)
		}
	})

	t.Run("excluded paths", func(t *testing.T) {
		for path, want := range map[string]bool{
			"internal/app/x_test.go":                 false,
			"internal/app/lifecycle_mock_test.go":    false,
			"internal/mocks/ports/x_test.go":         true,
			".worktrees/feat/internal/app/x_test.go": true,
			"internal/foo/testdata/x_test.go":        true,
			"vendor/x/x_test.go":                     true,
			"internal/mocks/ports_test.go":           false,
		} {
			if got := policyExcludedPath(path); got != want {
				t.Errorf("policyExcludedPath(%q) = %t, want %t", path, got, want)
			}
		}
		fset := token.NewFileSet()
		file, err := parsePolicyFile(fset, "gen_test.go", "// Code generated by mockery. DO NOT EDIT.\n\npackage p\n")
		if err != nil {
			t.Fatal(err)
		}
		if !isGeneratedFile(file) {
			t.Error("generated header not recognised")
		}
	})
}

// ---- Rule 4: hand-written doubles of mocked interfaces -------------------

type mockeryPackage struct {
	all        bool
	interfaces map[string]bool
}

// parseMockeryConfig extracts, for each package under `packages:`, whether
// `config.all` is true and the interface names listed under `interfaces:`.
// It is a deliberately minimal indentation-based reader of .mockery.yml.
func parseMockeryConfig(data []byte) map[string]*mockeryPackage {
	result := make(map[string]*mockeryPackage)
	var cur *mockeryPackage
	inPackages := false
	section := ""
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		raw := scanner.Text()
		if i := strings.Index(raw, " #"); i >= 0 {
			raw = raw[:i]
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(raw) - len(strings.TrimLeft(raw, " "))
		key, value, _ := strings.Cut(trimmed, ":")
		key = strings.Trim(key, `"'`)
		value = strings.TrimSpace(value)
		switch {
		case indent == 0:
			inPackages = key == "packages"
			cur, section = nil, ""
		case !inPackages:
		case indent == 2:
			cur = &mockeryPackage{interfaces: make(map[string]bool)}
			result[key] = cur
			section = ""
		case cur == nil:
		case indent == 4:
			section = key
		case indent == 6 && section == "config" && key == "all":
			cur.all = value == "true"
		case indent == 6 && section == "interfaces":
			cur.interfaces[key] = true
		}
	}
	return result
}

type listedPackage struct {
	ImportPath string
	Dir        string
	Name       string
	Export     string
	ForTest    string
	DepOnly    bool
	Standard   bool
	GoFiles    []string
	CgoFiles   []string
	ImportMap  map[string]string
	Deps       []string
	Module     *struct{ Path string }
}

func stripVariant(importPath string) string {
	before, _, _ := strings.Cut(importPath, " [")
	return before
}

//testpolicy:realtime runs the real go list subprocess, bounded by a context deadline
func goListExport(t *testing.T) []listedPackage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "list", "-export", "-deps", "-test", "-json", "./...")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -export: %v\n%s", err, stderr.String())
	}
	var pkgs []listedPackage
	dec := json.NewDecoder(bytes.NewReader(stdout))
	for {
		var p listedPackage
		if err := dec.Decode(&p); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("decoding go list output: %v", err)
		}
		pkgs = append(pkgs, p)
	}
	return pkgs
}

// mockedInterfaces returns the named interfaces of pkg that mockery mocks
// according to cfg: all non-generic ones, or only the listed ones.
func mockedInterfaces(pkg *types.Package, cfg *mockeryPackage) map[string]*types.Named {
	out := make(map[string]*types.Named)
	scope := pkg.Scope()
	for _, name := range scope.Names() {
		if !cfg.all && !cfg.interfaces[name] {
			continue
		}
		tn, ok := scope.Lookup(name).(*types.TypeName)
		if !ok || tn.IsAlias() {
			continue
		}
		named, ok := tn.Type().(*types.Named)
		if !ok || named.TypeParams().Len() != 0 {
			continue
		}
		if iface, ok := named.Underlying().(*types.Interface); ok && iface.NumMethods() > 0 {
			out[name] = named
		}
	}
	return out
}

// directlyDeclaredMethods returns the methods of iface that are declared
// directly on named (value or pointer receiver), not merely promoted from an
// embedded field.
func directlyDeclaredMethods(named *types.Named, iface *types.Interface) []string {
	want := make(map[string]bool, iface.NumMethods())
	for i := 0; i < iface.NumMethods(); i++ {
		want[iface.Method(i).Name()] = true
	}
	var got []string
	for i := 0; i < named.NumMethods(); i++ {
		if name := named.Method(i).Name(); want[name] {
			got = append(got, name)
		}
	}
	sort.Strings(got)
	return got
}

func implementsEither(named *types.Named, iface *types.Interface) bool {
	return types.Implements(named, iface) || types.Implements(types.NewPointer(named), iface)
}

// doubleExemptions collects the type names whose declaration doc carries a
// `//testpolicy:double <reason>` directive, keyed by the identifier position.
func doubleExemptions(files []*ast.File) map[token.Pos]bool {
	exempt := make(map[token.Pos]bool)
	for _, file := range files {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, spec := range gen.Specs {
				ts := spec.(*ast.TypeSpec)
				if docHasDirective(gen.Doc, "double") || docHasDirective(ts.Doc, "double") {
					exempt[ts.Name.Pos()] = true
				}
			}
		}
	}
	return exempt
}

// checkPackageDoubles type-checks one package variant and reports hand-written
// doubles of mocked interfaces declared in its non-excluded test files.
func checkPackageDoubles(fset *token.FileSet, pkgPath string, files []*ast.File, imp types.Importer, cfg map[string]*mockeryPackage, root string) ([]policyViolation, []error) {
	var typeErrs []error
	info := &types.Info{Defs: make(map[*ast.Ident]types.Object)}
	conf := types.Config{
		Importer: imp,
		Error:    func(err error) { typeErrs = append(typeErrs, err) },
	}
	pkg, _ := conf.Check(pkgPath, fset, files, info)
	if pkg == nil {
		return nil, typeErrs
	}

	// Mocked interfaces visible to this package: its own, plus those of
	// directly imported packages.
	type mocked struct {
		pkgName, name string
		named         *types.Named
		iface         *types.Interface
	}
	var visible []mocked
	consider := func(p *types.Package) {
		c, ok := cfg[stripVariant(p.Path())]
		if !ok {
			return
		}
		ifaces := mockedInterfaces(p, c)
		names := make([]string, 0, len(ifaces))
		for n := range ifaces {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			visible = append(visible, mocked{p.Name(), n, ifaces[n], ifaces[n].Underlying().(*types.Interface)})
		}
	}
	consider(pkg)
	for _, p := range pkg.Imports() {
		consider(p)
	}
	if len(visible) == 0 {
		return nil, typeErrs
	}

	exempt := doubleExemptions(files)
	var out []policyViolation
	for ident, obj := range info.Defs {
		tn, ok := obj.(*types.TypeName)
		if !ok || tn.IsAlias() || exempt[ident.Pos()] {
			continue
		}
		pos := fset.Position(tn.Pos())
		rel, err := filepath.Rel(root, pos.Filename)
		if err != nil || !strings.HasSuffix(rel, "_test.go") || policyExcludedPath(rel) {
			continue
		}
		named, ok := tn.Type().(*types.Named)
		if !ok || named.TypeParams().Len() != 0 {
			continue
		}
		if _, isIface := named.Underlying().(*types.Interface); isIface {
			continue
		}
		pos.Filename = filepath.ToSlash(rel)
		for _, m := range visible {
			if named == m.named || !implementsEither(named, m.iface) {
				continue
			}
			direct := directlyDeclaredMethods(named, m.iface)
			if len(direct) == 0 {
				continue
			}
			out = append(out, policyViolation{
				rule: ruleNoDoubles,
				pos:  pos,
				msg: fmt.Sprintf("type %s is a hand-written double of %s.%s (declares %s); use the generated mock or add `//testpolicy:double <reason>`",
					tn.Name(), m.pkgName, m.name, strings.Join(direct, ", ")),
			})
		}
	}
	return out, typeErrs
}

func TestTestPolicyNoHandWrittenDoubles(t *testing.T) {
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(".mockery.yml")
	if err != nil {
		t.Fatalf("reading .mockery.yml: %v", err)
	}
	cfg := parseMockeryConfig(data)
	if len(cfg) == 0 {
		t.Fatal(".mockery.yml lists no packages")
	}

	listed := goListExport(t)
	byImportPath := make(map[string]string, len(listed))
	for _, q := range listed {
		byImportPath[q.ImportPath] = q.Export
	}
	var violations []policyViolation
	// A mock-like filename is not proof of generation: require the header.
	fsetSyntax, testFiles := policyTestFiles(t)
	for path, file := range testFiles {
		if strings.HasSuffix(path, "_mock_test.go") {
			violations = append(violations, policyViolation{
				rule: ruleNoDoubles, pos: fsetSyntax.Position(file.Package),
				msg: "hand-written *_mock_test.go file; generate it with Mockery",
			})
		}
	}
	var loadErrs []string
	for _, p := range listed {
		if p.ForTest == "" || p.DepOnly || p.Standard || !strings.Contains(p.ImportPath, " [") || p.Module == nil || !strings.HasPrefix(p.Dir, root) {
			continue
		}
		hasTest := false
		for _, f := range p.GoFiles {
			if strings.HasSuffix(f, "_test.go") {
				hasTest = true
			}
		}
		if !hasTest {
			continue
		}

		// Resolve imports to the export data of the exact variant this
		// package was built against.
		exports := make(map[string]string)
		for _, d := range p.Deps {
			if exp := byImportPath[d]; exp != "" {
				exports[stripVariant(d)] = exp
			}
		}
		lookup := func(path string) (io.ReadCloser, error) {
			exp, ok := exports[path]
			if !ok {
				return nil, fmt.Errorf("no export data for %q", path)
			}
			return os.Open(exp)
		}
		fset := token.NewFileSet()
		imp := importer.ForCompiler(fset, "gc", lookup)

		var files []*ast.File
		for _, name := range p.GoFiles {
			file, err := parsePolicyFile(fset, filepath.Join(p.Dir, name), nil)
			if err != nil {
				t.Fatalf("parse %s: %v", name, err)
			}
			if strings.HasSuffix(name, "_test.go") && isGeneratedFile(file) {
				// Still type-checked, but its types are not reported.
				markGenerated(fset, file)
			}
			files = append(files, file)
		}
		// Rewrite ImportMap-ed paths by wrapping the importer.
		wrapped := importerFunc(func(path string) (*types.Package, error) {
			if mapped, ok := p.ImportMap[path]; ok {
				path = stripVariant(mapped)
			}
			return imp.Import(path)
		})
		vs, errs := checkPackageDoubles(fset, stripVariant(p.ImportPath), files, wrapped, cfg, root)
		violations = append(violations, vs...)
		for _, e := range errs {
			loadErrs = append(loadErrs, fmt.Sprintf("%s: %v", p.ImportPath, e))
		}
	}
	if len(loadErrs) > 0 {
		sort.Strings(loadErrs)
		if len(loadErrs) > 20 {
			loadErrs = append(loadErrs[:20], fmt.Sprintf("... and %d more", len(loadErrs)-20))
		}
		t.Errorf("type-checking test packages failed:\n%s", strings.Join(loadErrs, "\n"))
	}
	reportPolicy(t, ruleNoDoubles, dropGenerated(violations))
}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

// generatedFiles records absolute paths of generated test files so that their
// declared types are not reported.
var generatedFiles = map[string]bool{}

func markGenerated(fset *token.FileSet, file *ast.File) {
	generatedFiles[fset.Position(file.Package).Filename] = true
}

func dropGenerated(vs []policyViolation) []policyViolation {
	var out []policyViolation
	for _, v := range vs {
		abs, _ := filepath.Abs(v.pos.Filename)
		if !generatedFiles[abs] {
			out = append(out, v)
		}
	}
	return out
}

func TestTestPolicyDoubleFixtures(t *testing.T) {
	const src = `package p

type I interface{ A(); B() }

type base struct{}

func (base) A() {}
func (base) B() {}

// Embedder only inherits the methods by promotion.
type Embedder struct{ base }

// Direct declares one method itself and promotes the other.
type Direct struct{ base }

func (*Direct) A() {}

type Partial struct{}

func (Partial) A() {}
`
	fset := token.NewFileSet()
	file, err := parsePolicyFile(fset, "p.go", src)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := (&types.Config{}).Check("p", fset, []*ast.File{file}, nil)
	if err != nil {
		t.Fatal(err)
	}
	iface := pkg.Scope().Lookup("I").Type().Underlying().(*types.Interface)
	ifaces := mockedInterfaces(pkg, &mockeryPackage{all: true})
	if _, ok := ifaces["I"]; !ok || len(ifaces) != 1 {
		t.Fatalf("mockedInterfaces = %v, want only I", ifaces)
	}
	tests := []struct {
		name       string
		implements bool
		direct     string
	}{
		{"Embedder", true, ""},
		{"Direct", true, "A"},
		{"Partial", false, "A"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			named := pkg.Scope().Lookup(tt.name).Type().(*types.Named)
			if got := implementsEither(named, iface); got != tt.implements {
				t.Errorf("implements = %t, want %t", got, tt.implements)
			}
			if got := strings.Join(directlyDeclaredMethods(named, iface), ","); got != tt.direct {
				t.Errorf("directlyDeclaredMethods = %q, want %q", got, tt.direct)
			}
		})
	}

	cfg := parseMockeryConfig([]byte("all: false\npackages:\n  example.com/a:\n    config:\n      all: true\n  example.com/b:\n    config:\n      dir: x\n    interfaces:\n      Foo:\n      Bar:\n        config:\n          dir: y\n"))
	if !cfg["example.com/a"].all || cfg["example.com/b"].all || !cfg["example.com/b"].interfaces["Foo"] || !cfg["example.com/b"].interfaces["Bar"] || len(cfg["example.com/b"].interfaces) != 2 {
		t.Errorf("parseMockeryConfig = %+v", cfg)
	}
}
