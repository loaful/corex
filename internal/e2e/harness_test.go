// Package e2e drives the adapter's real binary against a real Rex server and
// real amq wakers. The agents are scripts in real terminals that report OSC
// 7501 and draw Claude Code's input box, so faults can be scripted without a
// model. Every test gets its own server, home, and state, and never touches
// the machine's Rex or AMQ.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq/amqtest"
)

// agentScript is a scripted agent: of the harness its second argument names,
// claude (the default), agy, or codex, whose hooks it fires and, but for
// codex, whose input box it draws. It adopts itself with a real hook, reports idle, draws an empty box, and for each line typed reports working, appends
// the line to <name>.got, and reports idle again. Sending it `quit` runs
// SessionEnd; `crash` exits without running any hook; a line that starts
// with a noun (`agent ARGS`, `epic ARGS`, `mail ARGS`) runs corex
// with those words from its shell, its output and exit to <name>.join. With <name>.obey present, a typed AMQ doorbell is obeyed:
// the command after its "Run " runs from the agent's shell, its output to
// <name>.drained. Before it reports ready, the guard's answer to `epic list`
// in its tool shell (the reason it is refused, or "ok") goes to
// <name>.probe and the output of corex agent env --sh to <name>.env.
const agentScript = `name=$1
harness=${2:-claude}
glyph='❯'
if [ "$harness" = agy ]; then glyph='>'; fi
status() { printf '\033]7501;state=%s:app=claude-code\033\\' "$1"; }
rule() { printf '%s\r\n' '────────────────────────────────────────'; }
draw() { printf '\033[2J\033[H'; printf 'scripted agent %s\r\n' "$name"; rule; printf '%s \r\n' "$glyph"; rule; printf '\033[3;3H'; }
hook() {
	if [ "$harness" = agy ]; then
		printf '{"conversationId":"%s"}' "$name" | "$ADAPTER" hook "$1" --agent agy >>"$DIR/$name.hook" 2>&1
	else
		printf '{"session_id":"%s"}' "$name" | "$ADAPTER" hook "$1" --agent "$harness" >>"$DIR/$name.hook" 2>&1
	fi
}
stty -echo
hook session-start
probe() {
	out=$("$ADAPTER" epic list 2>&1); code=$?
	if [ "$code" = 0 ]; then echo ok; return; fi
	reason=$(printf '%s' "$out" | sed -n 's/.*"reason":"\([a-z_]*\)".*/\1/p' | head -1)
	echo "${reason:-exit-$code}"
}
probe >"$DIR/$name.probe"
"$ADAPTER" agent env --sh >"$DIR/$name.env" 2>&1
status idle
draw
: >"$DIR/$name.ready"
while read -r line; do
	status working
	printf '%s\n' "$line" >>"$DIR/$name.got"
	case "$line" in
	"run "*) set -- ${line#run }; /bin/sh "$1" >"$2" 2>&1; echo $? >"$2.tmp"; mv "$2.tmp" "$2.exit" ;;
	"ask "*) # <seconds> <kind> <message in base64>: a dialog that stands so long
		set -- $line
		: >"$DIR/$name.asked"
		printf '\033]7501;state=blocked:kind=%s:msg=%s:app=claude-code\033\\' "$3" "$4"
		sleep "$2"
		status working
		rm -f "$DIR/$name.asked" ;;
	*quit*) hook session-end; exit 0 ;;
	*crash*) exit 1 ;;
	"agent "*|"epic "*|"mail "*) "$ADAPTER" $line >>"$DIR/$name.join" 2>&1; echo "exit=$?" >>"$DIR/$name.join" ;;
	*"AMQ: "*" unread"*)
		if [ -e "$DIR/$name.obey" ]; then
			esc=$(printf '\033')
			run=${line#*Run }
			run=${run%%"$esc"*}
			eval "$run" >>"$DIR/$name.drained" 2>&1
			echo "exit=$?" >>"$DIR/$name.drained"
		fi ;;
	esac
	sleep 0.3
	status idle
	draw
done
`

// world is one isolated Rex server, adapter state, and amq root.
type world struct {
	t       *testing.T
	dir     string // short: a Unix socket lives below it
	server  string
	rexBin  string
	amqBin  string
	adapter string
	home    string // COREX_HOME
	env     []string
	// lastBlock is shown when a test fails.
	lastBlock string
	// restore: the server saves its sessions and restores them when it starts
	// again (restartServer); otherwise it starts empty and saves nothing.
	restore bool
	// desktop: the world has a desktop notifier of its own (desktopShown);
	// otherwise COREX_NO_DESKTOP turns notices off. Neither reaches the user's.
	desktop bool
	// cwd is where the agents started next work; the world's directory at
	// first.
	cwd string
	srv *exec.Cmd // the Rex server this world runs; the only one it stops
	// standsStillAfter: the world's adapter is a build of its own, whose Epics
	// stand still after this long (app.StandsStillAfter); "" for the one every
	// other world runs.
	standsStillAfter string
	// taskWaitsFor is the same for app.TaskWaitsFor.
	taskWaitsFor string
	// observeEvery is the same for app.ObserveEvery.
	observeEvery string
	// source is another checkout of corex to build the world's adapter from.
	source string
}

// runs numbers the commands adapterIn has scripted agents run, two at a time
// for some.
var runs atomic.Int64

// adapterBin is built once per test binary.
var (
	adapterBin string
	adapterErr error
	buildOnce  sync.Once
	// fenceRoot is the adapter's build-time FenceRoot: its consult and agent
	// registries, removed when the tests end.
	fenceRoot string
)

func TestMain(m *testing.M) {
	reaped, err := amqtest.ReapWakers()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	if adapterBin != "" {
		_ = os.Remove(adapterBin)
	}
	_ = os.RemoveAll(fenceRoot)
	reaped()
	os.Exit(code)
}

func newWorld(t *testing.T) *world {
	t.Helper()
	return newWorldWith(t, world{})
}

// newDesktopWorld is a world whose desktop notices desktopShown reads.
func newDesktopWorld(t *testing.T) *world {
	t.Helper()
	return newWorldWith(t, world{desktop: true})
}

// newRestartableWorld is a world whose server saves its sessions, so a
// restart on the same state directory restores them.
func newRestartableWorld(t *testing.T) *world {
	t.Helper()
	return newWorldWith(t, world{restore: true})
}

// newWorldWith is a world with the options (restore, desktop,
// standsStillAfter, taskWaitsFor, observeEvery, source) of o.
func newWorldWith(t *testing.T, o world) *world {
	t.Helper()
	if testing.Short() {
		t.Skip("needs real Rex and amq servers")
	}
	// Each world is private. Its scripted agents run SessionStart once and
	// never retry adoption as a real harness does on its next hook, so a hook
	// that gives up at its budget fails the test: about four suites at once
	// on one machine (60-odd Rex servers) are enough. Run one suite at a time.
	t.Parallel()
	rexBin, err := exec.LookPath("rex")
	if err != nil {
		t.Skip("rex is not installed: these tests need a real, throwaway Rex server")
	}
	amqBin, err := exec.LookPath("amq")
	if err != nil {
		t.Skip("amq is not installed: these tests need real amq wakers")
	}
	dir, err := os.MkdirTemp("/tmp", "rae") // t.TempDir is too long for a socket path
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	buildOnce.Do(func() {
		adapterBin = filepath.Join(os.TempDir(), fmt.Sprintf("rae-adapter-%d", os.Getpid()))
		// The worlds' agents and consults go to a fence root of their own,
		// never the user's per-UID registries.
		fenceRoot = filepath.Join(os.TempDir(), fmt.Sprintf("rae-fence-%d", os.Getpid()))
		adapterErr = buildAdapter(adapterBin, "")
	})
	if adapterErr != nil {
		t.Fatal(adapterErr)
	}
	// Each world runs the adapter under a path of its own: a process is then
	// known to be this world's by the program it runs, whatever its arguments
	// (the supervisor of a world with no Hub has none that tell), and the
	// adapter names itself by that path, which a symbolic link would not do.
	adapter := filepath.Join(t.TempDir(), "corex")
	flags := ""
	for name, v := range map[string]string{"StandsStillAfter": o.standsStillAfter, "TaskWaitsFor": o.taskWaitsFor, "ObserveEvery": o.observeEvery} {
		if v != "" {
			flags += " -X github.com/loaful/corex/internal/app." + name + "=" + v
		}
	}
	if flags != "" || o.source != "" {
		if err := buildAdapterFrom(o.source, adapter, flags); err != nil {
			t.Fatal(err)
		}
	} else if err := os.Link(adapterBin, adapter); err != nil {
		t.Fatal(err)
	}
	w := &world{
		t: t, dir: dir, server: "unix://" + filepath.Join(dir, "s"),
		rexBin: rexBin, amqBin: amqBin, adapter: adapter,
		home:    filepath.Join(t.TempDir(), "state"), // amq refuses an injector under /tmp
		restore: o.restore, desktop: o.desktop, cwd: dir,
	}
	config := filepath.Join(dir, "init.lua")
	script := filepath.Join(dir, "agent.sh")
	w.write(config, "")
	for _, kv := range filterHostEnv(os.Environ(), filepath.Join(dir, "bin")) {
		w.env = append(w.env, kv)
	}
	// A command the adapter launches (summon, epic) runs through the
	// account's login shell, which rebuilds PATH from the system profile and
	// then reads this home's startup files: each puts bin/ first again. The
	// user's own config directory stays out of the world.
	bin := filepath.Join(dir, "bin")
	for _, f := range []struct{ path, text string }{
		{".profile", "PATH='" + bin + "':$PATH; export PATH\n"},
		{".bash_profile", ". ~/.profile\n"},
		{".zprofile", ". ~/.profile\n"},
		{".config/fish/config.fish", "set -gx PATH '" + bin + "' $PATH\n"},
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, f.path)), 0o700); err != nil {
			t.Fatal(err)
		}
		w.write(filepath.Join(dir, f.path), f.text)
	}
	// The user's desktop is no part of the test world.
	noDesktop := "COREX_NO_DESKTOP=1"
	if w.desktop {
		noDesktop = "COREX_NO_DESKTOP="
	}
	w.env = append(w.env, noDesktop, "HOME="+dir, "XDG_CONFIG_HOME="+filepath.Join(dir, ".config"), "REX_CONFIG="+config, "COREX_HOME="+w.home,
		"COREX_AMQ="+amqBin, "COREX_REX="+rexBin, "ADAPTER="+adapter, "DIR="+dir, "AMQ_NO_UPDATE_CHECK=1")
	// A terminal starts from Rex's own environment, so the script carries its own.
	preamble := "#!/bin/sh\n"
	for _, kv := range []string{noDesktop, "HOME=" + dir, "COREX_HOME=" + w.home, "COREX_AMQ=" + amqBin, "COREX_REX=" + rexBin, "ADAPTER=" + adapter, "DIR=" + dir, "REX_SERVER=" + w.server} {
		preamble += "export '" + kv + "'\n"
	}
	if w.desktop {
		// The stand-in notifier, wherever a process of the agent looks.
		preamble += "PATH='" + bin + "':$PATH; export PATH\n"
	}
	w.write(script, preamble+agentScript)
	// A launched "claude" or "agy" is a scripted agent of that harness named
	// by its brief: a brief naming e2e-worker starts the worker, anything
	// else is an Epic's lead; a
	// resume (claude --resume, agy --conversation) takes back the session it
	// names, which is the agent's name.
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	// The adapter is on the world's PATH as corex, as an installed one is,
	// so a doorbell names the bare command and fits one row (core.Doorbell);
	// the build's own path in the temporary directory would not.
	if err := os.Symlink(adapter, filepath.Join(dir, "bin", "corex")); err != nil {
		t.Fatal(err)
	}
	if w.desktop {
		for _, n := range []string{"osascript", "notify-send"} {
			w.write(filepath.Join(dir, "bin", n), "#!/bin/sh\nshift $(($# - 2))\nprintf '%s | %s\\0' \"$1\" \"$2\" >>'"+filepath.Join(dir, "desktop")+"'\n")
		}
	}
	for h, resume := range map[string]string{"claude": "--resume", "agy": "--conversation"} {
		w.write(filepath.Join(dir, "bin", h), "#!/bin/sh\ncase \"$*\" in *e2e-worker*) n=worker ;; *) n=lead ;; esac\n"+
			"prev=\nfor a in \"$@\"; do [ \"$prev\" = "+resume+" ] && n=$a; prev=$a; done\n"+
			"exec /bin/sh '"+script+"' \"$n\" "+h+"\n")
	}
	t.Cleanup(func() {
		w.stopServer() // first: an agent's hook starts wakers
		w.stopWakers()
	})
	w.startServer(w.restore)
	return w
}

// buildAdapter builds the adapter at path with the tests' fence root and more
// linker flags.
func buildAdapter(path, flags string) error { return buildAdapterFrom("", path, flags) }

// buildAdapterFrom is buildAdapter from the checkout source, "" for this one.
func buildAdapterFrom(source, path, flags string) error {
	cmd := exec.Command("go", "build", "-ldflags", "-X github.com/loaful/corex/internal/app.FenceRoot="+fenceRoot+flags, "-o", path, "github.com/loaful/corex/cmd/corex")
	cmd.Dir = source
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("build adapter: %w\n%s", err, out)
	}
	return nil
}

// desktopShown is what the world's desktop showed, each "<title> | <text>".
func (w *world) desktopShown() []string {
	b, _ := os.ReadFile(filepath.Join(w.dir, "desktop"))
	return strings.FieldsFunc(string(b), func(r rune) bool { return r == 0 })
}

func (w *world) write(path, text string) {
	w.t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o700); err != nil {
		w.t.Fatal(err)
	}
}

// startServer runs the world's Rex server on its state directory: with
// restore, it brings back the sessions it saved when it last stopped.
func (w *world) startServer(restore bool) {
	w.t.Helper()
	cmd := exec.Command(w.rexBin, "--autostart=false", "server", "run", "--listen", w.server,
		"--state-dir", filepath.Join(w.dir, "rex"), fmt.Sprintf("--restore=%v", restore))
	cmd.Env = w.env
	log, err := os.OpenFile(filepath.Join(w.dir, "server.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		w.t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		log.Close()
		w.t.Fatal(err)
	}
	// The child holds its own copy of the log; the server is this cmd itself,
	// never a shell around it, so stopping it stops the server.
	log.Close()
	w.srv = cmd
	w.until("the Rex server to answer", 10*time.Second, func() bool {
		_, err := w.rexErr("whoami", "--json")
		return err == nil
	})
}

// stopServer stops the server this world started, as a restart does: SIGTERM,
// then SIGKILL if it outlives the grace period.
func (w *world) stopServer() {
	if w.srv == nil {
		return
	}
	cmd := w.srv
	w.srv = nil
	_ = cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
}

// restartServer stops the server and starts it again on the same socket and
// state directory: restore brings its sessions back (a normal restart);
// without it the server starts empty (sessions must be rebuilt).
func (w *world) restartServer(restore bool) {
	w.t.Helper()
	w.stopServer()
	w.startServer(restore)
}

// stopWakers kills what the agents started, so nothing outlives the test or
// writes to its directory as that goes. A waker still starting holds no lock
// yet, so each is found by its command line, which names the world's root.
func (w *world) stopWakers() {
	for _, p := range []string{w.watcherPattern(), "__internal desk-keep .*" + filepath.Base(w.dir) + "/", "wake --root " + w.root() + " ", "inject .* " + w.root()} {
		w.until("what matches "+p+" to end", 10*time.Second, func() bool {
			return exec.Command("pkill", "-KILL", "-f", p).Run() != nil // none left
		})
	}
}

// watcherPattern is the command line of the world's supervisors, which watch
// the sessions of a Hub, or those of no Hub ("-"), and of the watcher per
// session that an adapter older than they are starts (the worlds that go back
// to one).
func (w *world) watcherPattern() string {
	return regexp.QuoteMeta(w.adapter) + " __internal (supervise|watch) "
}

func (w *world) watcherRuns() bool {
	return exec.Command("pgrep", "-f", w.watcherPattern()).Run() == nil
}

// amq is an amq command with a deadline: one that does not return would hang
// the whole suite.
func (w *world) amq(args ...string) *exec.Cmd {
	return exec.CommandContext(w.shortly(), w.amqBin, append([]string{"--no-update-check"}, args...)...)
}

func (w *world) shortly() context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	w.t.Cleanup(cancel)
	return ctx
}

func (w *world) wakerPID(handle string) int {
	out, _ := w.amq("wake", "check", "--root", w.root(), "--me", handle, "--json", "--json-schema", "2").Output()
	var doc struct {
		Wake struct {
			PID int `json:"pid"`
		} `json:"wake"`
	}
	if json.Unmarshal(out, &doc) != nil {
		return 0
	}
	return doc.Wake.PID
}

// killWaker is a waker dying on its own, its lock left behind. An agent is
// ready before its waker holds one.
func (w *world) killWaker(handle string) {
	w.t.Helper()
	pid := 0
	w.until("the waker of "+handle, 20*time.Second, func() bool {
		pid = w.wakerPID(handle)
		return pid > 0
	})
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		w.t.Fatal(err)
	}
	w.until("the waker to die", 5*time.Second, func() bool { return syscall.Kill(pid, 0) != nil })
}

// adapterIn runs the adapter as the agent in block would.
func (w *world) adapterIn(block string, args ...string) (string, int) {
	w.t.Helper()
	// The scripted agent in block runs it, as an agent runs a command in its
	// tool shell: under its own process, with its pane's REX_BLOCK. A
	// command the test runs with that REX_BLOCK set is no agent's: the
	// adapter refuses it the pane's identity.
	return w.execIn(block, `exec "$ADAPTER"`+shellQuoted(args...))
}

// shellQuoted is args as words of a shell command line, each after a space.
func shellQuoted(args ...string) string {
	var line string
	for _, a := range args {
		line += " '" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return line
}

// execIn has the scripted agent in block run the shell command line from its
// tool shell, and returns its output, stderr included, and its exit code.
func (w *world) execIn(block, line string) (string, int) {
	w.t.Helper()
	script := filepath.Join(w.dir, fmt.Sprintf("run-%d.sh", runs.Add(1)))
	out := script + ".out"
	w.write(script, line+"\n")
	w.typeInto(block, "run "+script+" "+out)
	code := -1
	w.until("the agent in "+block+" to run "+line, 60*time.Second, func() bool {
		b, err := os.ReadFile(out + ".exit")
		if err != nil {
			return false
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(b)))
		code = n
		return err == nil
	})
	b, err := os.ReadFile(out)
	if err != nil {
		w.t.Fatal(err)
	}
	return string(b), code
}

func (w *world) root() string { return filepath.Join(w.home, "amq-root") }

func (w *world) rexErr(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, w.rexBin, append([]string{"--autostart=false", "-S", w.server}, args...)...)
	cmd.Env = w.env
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("rex %s: %w: %s", strings.Join(args, " "), err, errb.String())
	}
	return out.String(), nil
}

func (w *world) rex(args ...string) string {
	w.t.Helper()
	out, err := w.rexErr(args...)
	if err != nil {
		w.t.Fatal(err)
	}
	return out
}

// until fails the test when cond stays false for d.
func (w *world) until(what string, d time.Duration, cond func() bool) {
	w.t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			w.t.Fatalf("timed out waiting for %s\n%s", what, w.dump())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (w *world) dump() string {
	var b strings.Builder
	sessions, _ := w.rexErr("ls", "--json")
	fmt.Fprintf(&b, "--- sessions\n%s\n", sessions)
	if w.lastBlock != "" {
		screen, err := w.rexErr("capture", "-b", w.lastBlock)
		fmt.Fprintf(&b, "--- screen of %s (%v)\n%s\n", w.lastBlock, err, screen)
	}
	files, _ := filepath.Glob(filepath.Join(w.dir, "*.hook"))
	more, _ := filepath.Glob(filepath.Join(w.home, "logs", "*"))
	inject, _ := filepath.Glob(filepath.Join(w.home, "inject", "*"))
	for _, f := range append(append(files, more...), inject...) {
		text, _ := os.ReadFile(f)
		fmt.Fprintf(&b, "--- %s\n%s\n", f, text)
	}
	return b.String()
}

// tab is one Rex tab with its first agent running.
type tab struct {
	w       *world
	session string
	first   string
}

func firstBlock(w *world, out []byte) string {
	w.t.Helper()
	var doc struct {
		Blocks []string `json:"block_ids"`
	}
	if err := json.Unmarshal(out, &doc); err != nil || len(doc.Blocks) != 1 {
		w.t.Fatalf("decode %q: %v", out, err)
	}
	return doc.Blocks[0]
}

// newTab opens a tab with an agent called name in a pane labelled role.
func (w *world) newTab(name, role string) *tab {
	w.t.Helper()
	var doc struct {
		Session string `json:"session_id"`
	}
	if err := json.Unmarshal([]byte(w.rex("new", "e2e-"+name, "-c", w.cwd, "--json")), &doc); err != nil {
		w.t.Fatal(err)
	}
	w.lastBlock = firstBlock(w, []byte(w.rex(w.start("run", name, role, "-s", doc.Session)...)))
	return &tab{w: w, session: doc.Session, first: w.lastBlock}
}

// start is the rex command line that puts an agent in a new block. Rex would
// otherwise start it through the user's login shell, in this empty home.
func (w *world) start(verb, name, role string, where ...string) []string {
	args := append([]string{verb}, where...)
	return append(args, "--shell=none", "--focus=false", "--label", role, "-c", w.cwd, "--json", "--", "/bin/sh", filepath.Join(w.dir, "agent.sh"), name)
}

// split adds an agent called name beside the tab's first one.
func (tb *tab) split(name, role string) string {
	tb.w.t.Helper()
	return firstBlock(tb.w, []byte(tb.w.rex(tb.w.start("split", name, role, "-b", tb.first, "--split=right")...)))
}

// otherTab starts an agent called name in a new tab of the same session.
func (tb *tab) otherTab(name, role string) string {
	tb.w.t.Helper()
	return firstBlock(tb.w, []byte(tb.w.rex(tb.w.start("run", name, role, "-s", tb.session)...)))
}

// move puts block beside anchor, in anchor's tab.
func (tb *tab) move(block, anchor string) {
	tb.w.t.Helper()
	tb.w.rex("move", block, "right", anchor, "-s", tb.session)
}

func (w *world) ready(name string) {
	w.t.Helper()
	w.until(name+" to adopt", 15*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(w.dir, name+".ready"))
		return err == nil
	})
}

func (w *world) got(name string) string {
	b, _ := os.ReadFile(filepath.Join(w.dir, name+".got"))
	return string(b)
}

// send mails to from a peer's handle through real amq.
func (w *world) send(from, to, body string) {
	w.t.Helper()
	cmd := w.amq("send", "--root", w.root(), "--me", from, "--to", to, "--subject", "e2e", "--body", body)
	cmd.Env = w.env
	if out, err := cmd.CombinedOutput(); err != nil {
		w.t.Fatalf("amq send: %v\n%s\n%s", err, out, w.dump())
	}
}

// envelopeData decodes the data of the v:2 envelope on line into v.
func envelopeData(line string, v any) error {
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(line), &env); err != nil {
		return err
	}
	return json.Unmarshal(env.Data, v)
}

// adapterRun runs the adapter from outside any block.
func (w *world) adapterRun(args ...string) (string, int) {
	w.t.Helper()
	return w.adapterRunEnv(nil, args...)
}

// adapterRunEnv is adapterRun with extra variables (NAME=VALUE) in its
// environment, overriding the world's.
func (w *world) adapterRunEnv(extra []string, args ...string) (string, int) {
	w.t.Helper()
	cmd := exec.Command(w.adapter, args...)
	cmd.Env = append(append(w.env[:len(w.env):len(w.env)], "REX_SERVER="+w.server), extra...)
	out, err := cmd.Output()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return string(out), 0
	case errors.As(err, &exit):
		return string(out), exit.ExitCode()
	}
	w.t.Fatal(err)
	return "", 0
}

// program starts a script that is no agent, in a new tab of the first session.
func (w *world) program(script string) string {
	w.t.Helper()
	var doc struct {
		Sessions []struct {
			ID string `json:"session_id"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(w.rex("ls", "--json")), &doc); err != nil {
		w.t.Fatal(err)
	}
	args := []string{"new", "e2e-program", "-c", w.dir, "--json"}
	session := ""
	if len(doc.Sessions) > 0 {
		session = doc.Sessions[0].ID
	} else {
		var created struct {
			Session string `json:"session_id"`
		}
		if err := json.Unmarshal([]byte(w.rex(args...)), &created); err != nil {
			w.t.Fatal(err)
		}
		session = created.Session
	}
	return firstBlock(w, []byte(w.rex("run", "-s", session, "--shell=none", "--focus=false", "-c", w.dir, "--json", "--", "/bin/sh", "-c", script)))
}

// typeInto gives a scripted agent a line, as a person would.
func (w *world) typeInto(block, line string) {
	w.t.Helper()
	w.rex("block", "call", "-b", block, "write", fmt.Sprintf(`{"data":%q}`, line+"\r"))
}

// filterHostEnv strips host harness, Rex, AMQ, and corex variables before
// entering an isolated e2e world, and prepends binDir to PATH.
func filterHostEnv(environ []string, binDir string) []string {
	var out []string
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		// CLAUDE* and the other harnesses' session ids: the agent running the
		// tests may be a harness session, whose pid and session id must not
		// stand for the scripted agents'.
		// The retired markers: the agent running the tests may be an
		// Epic's, and nothing in an agent's shell may come from it.
		switch name {
		case "HOME", "SHELL", "XDG_CONFIG_HOME", "CODEX_THREAD_ID", "PI_SESSION_ID", "ANTIGRAVITY_CONVERSATION_ID",
			"AGY_UNATTENDED":
			continue
		}
		if name == "PATH" {
			// The adapter launches agents by their CLI's name (summon,
			// epic): bin/claude is a scripted agent, never the real one.
			kv = "PATH=" + binDir + ":" + strings.TrimPrefix(kv, "PATH=")
		}
		if !strings.HasPrefix(name, "REX_") && !strings.HasPrefix(name, "AM_") && !strings.HasPrefix(name, "CLAUDE") && !strings.HasPrefix(name, "COREX_") {
			out = append(out, kv)
		}
	}
	return out
}

func TestFilterHostEnvDropsCorexVars(t *testing.T) {
	in := []string{
		"USER=est9",
		"PATH=/usr/bin:/bin",
		"COREX_HOME=/tmp/host-state",
		"COREX_SUMMON=tok-1",
		"COREX_RESERVATION=res-1",
		"COREX_CONSULT=rcpt-1",
		"COREX_TRACE_ID=trace-1",
		"COREX_MODEL=opus",
		"COREX_EFFORT=high",
		"COREX_NO_DESKTOP=1",
		"COREX_REAL=1",
		"REX_BLOCK=block:1",
		"AM_ME=claude-01",
		"CLAUDE_CODE_SESSION_ID=s1",
	}
	got := filterHostEnv(in, "/world/bin")
	want := []string{"USER=est9", "PATH=/world/bin:/usr/bin:/bin"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("filterHostEnv =\n%v\nwant:\n%v", got, want)
	}
}
