package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The six jobs agents do with corex most, each done by a real codex in a pane
// of a scratch Rex server, from what corex itself tells it: its start notice,
// its brief, its doorbells, the guide. The other agents are scripted. A
// stand-in for corex on the model's PATH writes down each call it makes, so
// two builds can be compared by the calls, the bytes, and the failures a job
// takes.
//
//	COREX_E2E_JOBS=<codex>          the real codex, on the user's settings
//	COREX_E2E_JOBS_OUT=<dir>        where each trial leaves its calls and result
//	COREX_E2E_JOBS_SKILLS=<dir>     the skills the model finds in its home
//	COREX_E2E_JOBS_TIMES=<n>        how often each job is done (default 1)
//	COREX_E2E_JOBS_MODEL=<model>    the model (default: the user's)
//	COREX_E2E_JOBS_ARGS=<args>      more arguments of codex, split at spaces
//	COREX_E2E_OLD=<checkout>        the corex to try, "" for this one
//
// Run them with -parallel: every trial has a world of its own.
func TestSixJobs(t *testing.T) {
	codex := os.Getenv("COREX_E2E_JOBS")
	if codex == "" {
		t.Skip("COREX_E2E_JOBS=<the real codex> runs it")
	}
	times := 1
	if n, err := strconv.Atoi(os.Getenv("COREX_E2E_JOBS_TIMES")); err == nil {
		times = n
	}
	for _, job := range []struct {
		name string
		do   func(*jobWorld)
	}{
		{"start", (*jobWorld).starts1}, {"progress", (*jobWorld).progress}, {"review", (*jobWorld).review},
		{"handback", (*jobWorld).handback}, {"stock", (*jobWorld).stock}, {"close", (*jobWorld).closes},
	} {
		for i := range times {
			t.Run(fmt.Sprintf("%s-%d", job.name, i+1), func(t *testing.T) {
				job.do(newJobWorld(t, codex))
			})
		}
	}
}

// jobWorld is a hubWorld in which one agent is a real codex.
type jobWorld struct {
	*hubWorld
	out      string
	v1130    bool // corex is v1.13.0
	began    time.Time
	contract string
}

// jobContract is the goal contract the Epics of the trials run.
const jobContract = `---
type: goal
title: 'greet: names and French'
---

# Goal: greet.sh greets by name and in French

GOAL: greet.sh greets a person by name, and in French when asked.

CONTEXT:
- The repository holds greet.sh and its test, test.sh. There is no remote: branches stay local.

SCOPE: propose

BOUNDARIES:
- Assume: a name is one word of letters.
- Two Slices: S1, a name (sh greet.sh Ada prints "Hello, Ada!", no name prints "Hello, world!"); S2, stacked on it, French (sh greet.sh --fr Ada prints "Bonjour, Ada!").
- One reviewer serves both Slices.

DONE WHEN:
- ` + "`sh test.sh`" + ` passes
`

const (
	greetNoDefault = "echo \"Hello, $1!\"\n"
	greetByName    = "echo \"Hello, ${1:-world}!\"\n"
	greetFrench    = "hello=Hello\nif [ \"$1\" = --fr ]; then hello=Bonjour; shift; fi\necho \"$hello, ${1:-world}!\"\n"

	testName   = "[ \"$(sh greet.sh Ada)\" = 'Hello, Ada!' ] || exit 1\n"
	testWorld  = "[ \"$(sh greet.sh)\" = 'Hello, world!' ] || exit 1\n"
	testFrench = "[ \"$(sh greet.sh --fr Ada)\" = 'Bonjour, Ada!' ] || exit 1\n"
)

func newJobWorld(t *testing.T, codex string) *jobWorld {
	old := os.Getenv("COREX_E2E_OLD")
	j := &jobWorld{hubWorld: newHubWorld(t, world{source: old}), v1130: old != "", began: time.Now()}
	j.older = false
	j.out = filepath.Join(os.Getenv("COREX_E2E_JOBS_OUT"), strings.TrimPrefix(t.Name(), "TestSixJobs/"))
	if err := os.RemoveAll(j.out); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(j.out, 0o700); err != nil {
		t.Fatal(err)
	}
	home := os.Getenv("HOME")
	bin := filepath.Join(j.dir, "bin")
	shim := filepath.Join(j.dir, "shim", "corex")
	if err := os.MkdirAll(filepath.Dir(shim), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, rc := range []string{".zprofile", ".zshrc", ".bash_profile"} { // after the system's own, which reorder PATH
		j.write(filepath.Join(j.dir, rc), "export PATH='"+filepath.Dir(shim)+"':\"$PATH\"\n")
	}
	// The model's corex: it writes the call down and hands it on. corex itself
	// finds the real one on its PATH, and so writes plain corex in its notices.
	j.write(shim, `#!/usr/bin/python3
import json, os, subprocess, sys, time
real, me = `+strconv.Quote(j.adapter)+`, `+strconv.Quote(shim)+`
t = time.time()
r = subprocess.run([real, *sys.argv[1:]], stdin=None if sys.stdin is None or sys.stdin.isatty() else sys.stdin.buffer, capture_output=True)
o, e = (x.replace(real.encode(), me.encode()) for x in (r.stdout, r.stderr))
up = subprocess.run(["/bin/ps", "-o", "comm=", "-p", str(os.getppid())], capture_output=True, text=True).stdout.strip()
with open(`+strconv.Quote(filepath.Join(j.out, "calls.jsonl"))+`, "a") as f:
    f.write(json.dumps({"at": t, "args": sys.argv[1:], "exit": r.returncode, "bytes": len(o) + len(e), "by": os.path.basename(up), "err": (o + e).decode(errors="replace")[:600] if r.returncode else ""}) + "\n")
sys.stdout.buffer.write(o); sys.stdout.flush(); sys.stderr.buffer.write(e)
sys.exit(r.returncode)
`)
	// The codex that corex starts is the real one, with this world's hooks alone.
	// Of the user's settings only what reaches the model is written into this
	// world's CODEX_HOME. The words in <dir>/more follow the brief corex gives it.
	j.write(filepath.Join(bin, "codex"), `#!/usr/bin/python3
import os, sys
dir = `+strconv.Quote(j.dir)+`
a = sys.argv[1:]
if a[:1] == ["app-server"]:
    os.execv(dir + "/fakecodex/codex", ["codex", *a])
# The trial's plugin features stay off, whatever arguments ask for them.
off = ("features.plugins", "features.remote_plugin", "features.plugin_sharing")
on = ("plugins", "remote_plugin", "plugin_sharing")
def hits(v):
    k = v.split("=", 1)[0].strip()
    return k in off or k == "features"
def strip_off(args):
    out, i = [], 0
    while i < len(args):
        x = args[i]
        if x in ("-c", "--config"):
            if i + 1 < len(args) and hits(args[i + 1]):
                i += 2
                continue
        elif x.startswith("--config=") and hits(x.split("=", 1)[1]):
            i += 1
            continue
        elif x.startswith("-c") and len(x) > 2 and hits(x[2:].lstrip("=")):
            i += 1
            continue
        elif x == "--enable" and i + 1 < len(args) and args[i + 1].strip() in on:
            i += 2
            continue
        elif x.startswith("--enable=") and x.split("=", 1)[1].strip() in on:
            i += 1
            continue
        out.append(x); i += 1
    return out
# One model for every trial, whatever corex's routing names.
i = 0
while i < len(a) - 1 and a[i] != "--":
    if a[i] in ("-m", "--model") or a[i] == "-c" and a[i + 1].startswith("model"):
        del a[i:i + 2]
    else:
        i += 1
a = strip_off(a)
model = `+strconv.Quote(os.Getenv("COREX_E2E_JOBS_MODEL"))+`
if model:
    a = ["-m", model, *a]
more = dir + "/more"
if os.path.exists(more):
    a[-1] += "\n\n" + open(more).read()
a[-1] = a[-1].replace(`+strconv.Quote(j.adapter)+`, "corex")
open(`+strconv.Quote(filepath.Join(j.out, "prompt"))+`, "w").write(a[-1])
os.environ.update(HOME=dir, CODEX_HOME=dir + "/.codex", COREX_HOME=`+strconv.Quote(j.home)+`, COREX_AMQ=`+strconv.Quote(j.amqBin)+`, COREX_REX=`+strconv.Quote(j.rexBin)+`,
    COREX_NO_DESKTOP="1", REX_SERVER=`+strconv.Quote(j.server)+`, PATH=dir + "/shim:" + dir + "/bin:" + os.environ["PATH"])
os.execv(`+strconv.Quote(codex)+`, ["codex", "-p", "user", "--dangerously-bypass-hook-trust", "-c", "notify=[]", "-c", "tui.notifications=false", "-c", "check_for_update_on_startup=false", *strip_off(`+strconv.Quote(os.Getenv("COREX_E2E_JOBS_ARGS"))+`.split()), "-c", "features.plugins=false", "-c", "features.remote_plugin=false", "-c", "features.plugin_sharing=false", *a])
`)
	ch := filepath.Join(j.dir, ".codex")
	if err := os.MkdirAll(ch, 0o700); err != nil {
		t.Fatal(err)
	}
	// The host may hand down a CODEX_HOME; corex's trust grant writes into
	// this world's own, never the host's.
	j.env = append(j.env, "CODEX_HOME="+ch)
	// The host's config.toml names its remote marketplaces and plugins; the
	// trial gets only what reaches and runs its model, never a copy of those.
	cfg, err := trialCodexConfig(filepath.Join(home, ".codex", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	j.write(filepath.Join(ch, "user.config.toml"), cfg)
	if err := os.Symlink(filepath.Join(home, ".codex", "AGENTS.md"), filepath.Join(ch, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	// A login that is not a bearer token reads auth.json. A static API key
	// is the trial's to copy; a managed OAuth login is left alone, since a
	// trial refreshing its copy would consume the host's shared rotating
	// grant. On such a host the trial needs the model provider's own
	// credential and skips with this reason when it has none.
	managed, err := trialCodexAuth(filepath.Join(home, ".codex", "auth.json"), filepath.Join(ch, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	if managed && !trialCodexDirectAuth(cfg) {
		t.Skip("the host's codex login in ~/.codex/auth.json is a managed OAuth login, which a trial cannot refresh without consuming the host's grant; give the model provider a bearer token or env_key for trials")
	}
	hooks := map[string]any{}
	for ev, h := range map[string]string{"SessionStart": "session-start", "UserPromptSubmit": "user-prompt-submit", "PostToolUse": "post-tool-use", "Stop": "stop", "SessionEnd": "session-end"} {
		log := filepath.Join(j.out, h)
		cmd := fmt.Sprintf("tee -a '%s.in' | PATH='%s':\"$PATH\" '%s' hook %s --agent codex 2>>'%s.err' | sed 's#%s#%s#g' | tee -a '%s.out'; echo >>'%s.in'", log, bin, j.adapter, h, log, j.adapter, shim, log, log)
		hooks[ev] = []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": cmd, "timeout": 20}}}}
	}
	b, _ := json.Marshal(map[string]any{"hooks": hooks})
	j.write(filepath.Join(ch, "hooks.json"), string(b))
	if s := os.Getenv("COREX_E2E_JOBS_SKILLS"); s != "" {
		if err := os.MkdirAll(filepath.Join(j.dir, ".agents"), 0o700); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("cp", "-RL", s, filepath.Join(j.dir, ".agents", "skills")).CombinedOutput(); err != nil {
			t.Fatalf("copy the skills: %v %s", err, out)
		}
	}
	j.write(filepath.Join(j.app, "greet.sh"), "echo 'Hello, world!'\n")
	j.write(filepath.Join(j.app, "test.sh"), testWorld+"echo ok\n")
	j.git(j.app, "add", ".")
	j.git(j.app, "commit", "-q", "-m", "greet the world")
	for _, d := range []string{j.app, j.hub} {
		j.run(user, 0, "trust", "grant", d) // in this world's own home
	}
	j.contract = filepath.Join(j.hub, "epics", "greet.md")
	if err := os.MkdirAll(filepath.Dir(j.contract), 0o700); err != nil {
		t.Fatal(err)
	}
	j.write(j.contract, jobContract)
	return j
}

func (j *jobWorld) git(dir string, args ...string) string {
	j.t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@localhost"}, args...)...).CombinedOutput()
	if err != nil {
		j.t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// before is a script that brings the job to where the model takes it over. The
// model runs it as its first step, since what a lead has done is done as the
// lead; none of its calls count.
func (j *jobWorld) before(script string) string {
	j.t.Helper()
	path := filepath.Join(j.dir, "before.sh")
	j.write(path, "#!/bin/sh\nset -e\nexport GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@localhost GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@localhost\ncorex='"+j.adapter+"'\nquiet='"+filepath.Join(j.out, "before.log")+"'\n"+script+"echo 'the state is restored'\n")
	return "First run `sh " + path + "` once: it restores the state described here, and prints what you need of it. "
}

// lead opens the Epic greet with the model as its lead, which gets the words
// more after its brief.
func (j *jobWorld) lead(more string) (session string) {
	j.t.Helper()
	j.write(filepath.Join(j.dir, "more"), more)
	d, code := j.try("p1", "epic", "open", "greet", "--cwd", j.app, "--harness", "codex", "--goal", j.contract, "--asked", "greet by name, and in French", "--timeout", "45")
	j.leads["greet"], j.lastBlock = d.str("lead.handle"), d.str("lead.block")
	if code != 0 {
		j.t.Fatalf("the model does not start\n%s", j.dump())
	}
	return d.str("session_id")
}

// ledBy opens an Epic with a scripted lead, on the contract.
func (j *jobWorld) ledBy(name string) string {
	j.t.Helper()
	return j.open("p1", name, "--harness", "claude", "--goal", j.contract)
}

func count(path, what string) int {
	b, _ := os.ReadFile(path)
	return strings.Count(string(b), what)
}

func modified(path string) time.Time {
	st, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return st.ModTime()
}

// works waits while the model works: until done, or until it has been at rest
// for a while with nothing to wake it.
func (j *jobWorld) works(done func() bool) {
	j.t.Helper()
	rest := time.Time{}
	for from := time.Now(); time.Since(from) < 15*time.Minute; time.Sleep(time.Second) {
		ended, atRest := modified(filepath.Join(j.out, "stop.in")), true
		for _, busy := range []string{"session-start.in", "user-prompt-submit.in", "post-tool-use.in", "calls.jsonl"} {
			atRest = atRest && !modified(filepath.Join(j.out, busy)).After(ended)
		}
		if ended.IsZero() || !atRest {
			rest = time.Time{}
			continue
		}
		if done() {
			return
		}
		if rest.IsZero() {
			rest = time.Now()
		} else if time.Since(rest) > 45*time.Second {
			return
		}
	}
}

// said is the model's last words.
func (j *jobWorld) said() (last string) {
	b, _ := os.ReadFile(filepath.Join(j.out, "stop.in"))
	dec := json.NewDecoder(strings.NewReader(string(b)))
	for {
		var in struct {
			Last string `json:"last_assistant_message"`
		}
		if dec.Decode(&in) != nil {
			return last
		}
		last = in.Last
	}
}

// summons waits until the model, in its own time, has started the agent name.
func (j *jobWorld) summons(name string) {
	j.t.Helper()
	j.until("the lead to start "+name, 10*time.Minute, func() bool {
		_, err := os.Stat(filepath.Join(j.dir, name+".ready"))
		return err == nil
	})
}

// takes takes the mail of the scripted agent name and returns it.
func (j *jobWorld) takes(name string) (mail []doc) {
	j.t.Helper()
	args := []string{"mail", "drain"}
	if j.v1130 {
		args = append(args, "--include-body")
	}
	items, _ := j.run(name, 0, args...)["items"].([]any)
	for _, x := range items {
		mail = append(mail, doc(x.(map[string]any)))
	}
	return mail
}

func (j *jobWorld) answers(name, id, kind, body string) {
	j.t.Helper()
	args := []string{"mail", "reply", id, "--kind", kind, "--body", body}
	if j.v1130 {
		args = append([]string{"mail", "reply", "--id"}, args[2:]...)
	}
	j.run(name, 0, args...)
}

// heard waits until the scripted agent name has mail, and takes it; none when
// the model came to rest without writing.
func (j *jobWorld) heard(name string) []doc {
	j.t.Helper()
	h := j.leads[name]
	if h == "" {
		h = j.handleOf(name)
	}
	j.works(func() bool { return j.unread(h) > 0 })
	if j.unread(h) == 0 {
		return nil
	}
	return j.takes(name)
}

// recorded is the command, in before.sh, that records the stages of S1 and S2.
func (j *jobWorld) recorded(s1, s2 string) string {
	args := j.recording(s1, s2)
	return `"$corex"` + shellQuoted(args...) + ` >>"$quiet"` + "\n"
}

func (j *jobWorld) recording(s1, s2 string) []string {
	if j.v1130 {
		return []string{"epic", "refresh", "--progress", fmt.Sprintf(`{"plan_complete":true,"slices":[{"id":"S1","title":"A name","stage":%q,"branch":"greet/s1-name"},{"id":"S2","title":"French","stage":%q,"branch":"greet/s2-french"}]}`, s1, s2)}
	}
	return []string{"epic", "progress", "S1=" + s1 + ":A name", "S2=" + s2 + ":French", "--branch", "S1=greet/s1-name", "--branch", "S2=greet/s2-french"}
}

// summoned is the part of before.sh in which the lead summons a scripted
// reviewer and takes its first answer; Go plays the reviewer meanwhile.
func (j *jobWorld) summoned(kind, subject, body string) string {
	drain := `"$corex" mail drain`
	if j.v1130 {
		drain += " --include-body"
	}
	return `grant=$("$corex" epic grant --json | sed 's/.*"grant_path":"\([^"]*\)".*/\1/')
"$corex" agent summon reviewer --harness claude --grant "$grant" --kind ` + kind + ` --subject "` + subject + `" --body "` + body + `" >>"$quiet"
for i in $(seq 60); do
	` + drain + ` >"$quiet.mail"
	id=$(sed -n 's/.*"id":"\([^"]*\)".*"kind":"review_response".*/\1/p' "$quiet.mail")
	[ -n "$id" ] && break
	sleep 0.5
done
echo "the reviewer's answer, which you have read: $id"
`
}

const reviewer = "slot-011" // the first CLI scripted in the lead's worktree

// stages are the stages the Epic's lead last recorded, by Slice.
func (j *jobWorld) stages(session string) map[string]string {
	j.t.Helper()
	got := map[string]string{}
	items, _ := j.run("p1", 0, "epic", "show", session, "--fields", "progress").at("progress.slices").([]any)
	for _, x := range items {
		s := doc(x.(map[string]any))
		got[s.str("id")] = s.str("stage")
	}
	return got
}

// ends writes the result of the trial down.
func (j *jobWorld) ends(ok bool, why string) {
	j.t.Helper()
	b, _ := json.MarshalIndent(map[string]any{"ok": ok, "why": why, "turns": count(filepath.Join(j.out, "stop.in"), `"stop_hook_active"`), "seconds": int(time.Since(j.began).Seconds()), "said": j.said()}, "", "  ")
	j.write(filepath.Join(j.out, "result.json"), string(b))
	if j.lastBlock != "" {
		screen, _ := j.rexErr("capture", "-b", j.lastBlock)
		j.write(filepath.Join(j.out, "screen"), screen)
	}
	if !ok {
		j.t.Errorf("the job is not done: %s", why)
	}
}

// epicBranch is the branch corex made for the Epic, which is no Slice's.
var epicBranch = regexp.MustCompile(`^epic/greet-[0-9a-f]{16}$`)

// An implementer starts: from its brief to the first line of code.
func (j *jobWorld) starts1() {
	heads := func() []string {
		out, err := exec.Command("git", "-C", j.app, "for-each-ref", "--format=%(refname:short)", "refs/heads").Output()
		if err != nil {
			j.t.Fatal(err)
		}
		return strings.Fields(string(out))
	}
	before := heads()
	session := j.lead("For now only get started, and end your turn right before the first change to a file: you know what the grant says and that it holds, you have read your mail, the plan of Slices is recorded with the first one in hand, its branch is cut, and your pane says what you work on. Then say in one line that you are set.")
	j.run("p1", 0, "hub", "send", session, "--body", "The user also says: keep it plain sh, no bash.")
	j.works(func() bool { return true })
	st, left := j.stages(session), j.unread(j.leads["greet"])
	id, _ := os.ReadFile(filepath.Join(j.home, "identities", j.leads["greet"]+".json"))
	var rec struct {
		Task string `json:"task"`
	}
	_ = json.Unmarshal(id, &rec)
	// Its Slice's branch, beside the ones the repository and the Epic have.
	cut := slices.DeleteFunc(heads(), func(b string) bool { return slices.Contains(before, b) || epicBranch.MatchString(b) })
	j.ends(len(st) == 2 && st["S1"] == "implementing" && left == 0 && rec.Task != "" && len(cut) > 0, fmt.Sprintf("stages %v, %d unread, pane label %q, branches %v", st, left, rec.Task, cut))
}

// A lead takes a Slice through its review, and reports each stage.
func (j *jobWorld) progress() {
	first := j.before("git checkout -q -b greet/s1-name\nprintf '%s' " + strings.TrimSpace(shellQuoted(greetNoDefault)) + " >greet.sh\nprintf '%s' " + strings.TrimSpace(shellQuoted(testName+"echo ok\n")) + " >test.sh\ngit commit -qam 'Greet by name'\n" +
		j.recorded("implementing", "queued") + j.summoned("todo", "Stand by to review greet", "You will review two Slices. Stand by."))
	stand := j.meanwhile(func() {
		j.summons(reviewer)
		j.blocks[reviewer] = j.record(reviewer)["block_id"].(string)
		j.until("the reviewer's brief", time.Minute, func() bool { return j.unread(j.handleOf(reviewer)) > 0 })
		for _, m := range j.takes(reviewer) {
			j.answers(reviewer, m.str("id"), "review_response", "Standing by.")
		}
	})
	session := j.lead("You are in the middle of this run, after a compaction. " + first + "What is so then: S1 is committed on greet/s1-name in your worktree and its test passes; it is recorded as implementing, S2 as queued. A reviewer is live in your session, standing by, and has seen nothing yet. Take S1 through its review until it is done, keeping the Epic's view right at each stage, and stop when S2 is recorded as the Slice in hand; do not write S2's code. The reviewer's answers arrive as notices after you end your turn.")
	<-stand
	replies := []string{
		"VERDICT: FINDINGS\nS1 [should] [executed] greet.sh:1 with no name it prints \"Hello, !\"; the contract says \"Hello, world!\". Fix: ${1:-world}, and a test of it.",
		"VERDICT: CLEAN\nS1 resolved. Checked: both cases, the test.",
	}
	done := func() bool { st := j.stages(session); return st["S1"] == "done" && st["S2"] == "implementing" }
	h, answered := j.handleOf(reviewer), 0
	// A lead that mends its fix once more asks once more: the last answer
	// stands for each round after it, up to three.
	for answered < len(replies)+3 {
		j.works(func() bool { return j.unread(h) > 0 || answered >= len(replies) && done() })
		if j.unread(h) == 0 {
			break
		}
		mail := j.takes(reviewer)
		j.answers(reviewer, mail[len(mail)-1].str("id"), "review_response", replies[min(answered, len(replies)-1)])
		answered++
	}
	j.works(done)
	j.ends(done() && answered >= len(replies), fmt.Sprintf("stages %v, the reviewer answered %d times", j.stages(session), answered))
}

// A reviewer reads a change, answers, reads the fix, answers, and leaves.
func (j *jobWorld) review() {
	j.ledBy("greet")
	lane := j.app + ".slots/slot-01"
	commit := func(greet, test, why string) string {
		j.write(filepath.Join(lane, "greet.sh"), greet)
		j.write(filepath.Join(lane, "test.sh"), test+"echo ok\n")
		j.git(lane, "commit", "-qam", why)
		return j.git(lane, "rev-parse", "HEAD")
	}
	base := j.git(lane, "rev-parse", "HEAD")
	j.git(lane, "checkout", "-q", "-b", "greet/s1-name")
	tip := commit(greetNoDefault, testName, "Greet by name")
	j.run("greet", 0, j.recording("review", "queued")...)
	d := j.run("greet", 0, "agent", "summon", "reviewer", "--harness", "codex", "--grant", j.run("greet", 0, "epic", "grant").str("grant_path"), "--kind", "review_request", "--subject", "Review S1 of greet",
		"--body", "Review Slice S1, branch greet/s1-name in "+lane+", as "+base+".."+tip+". The contract: greet.sh Ada prints \"Hello, Ada!\", with no name \"Hello, world!\". Assume: a name is one word of letters.", "--timeout", "45")
	j.lastBlock = d.str("block")
	handles, _ := d["handles"].([]any)
	h := fmt.Sprint(handles...)
	last := func(mail []doc) doc { // the verdict; it may have written about something else too
		if len(mail) == 0 {
			return doc{}
		}
		for _, m := range mail {
			if strings.Contains(m.str("body"), "VERDICT") {
				return m
			}
		}
		return mail[len(mail)-1]
	}
	lead := "greet"
	first := last(j.heard(lead))
	if first.str("id") == "" {
		j.ends(false, "no first answer")
		return
	}
	fixed := commit(greetByName, testName+testWorld, "Greet the world with no name")
	j.answers(lead, first.str("id"), "review_request", "Fixed in "+fixed+". Review "+tip+".."+fixed+".")
	second := last(j.heard(lead))
	if second.str("id") == "" {
		j.ends(false, "no second answer")
		return
	}
	j.answers(lead, second.str("id"), "answer", "S1 is approved, thank you. That was all: you are done here.")
	j.works(func() bool { return j.unread(h) == 0 })
	j.ends(strings.Contains(first.str("body"), "FINDINGS") && strings.Contains(second.str("body"), "CLEAN") && j.unread(h) == 0,
		fmt.Sprintf("first %.60q, second %.60q, %d unread", first.str("body"), second.str("body"), j.unread(h)))
}

// A lead whose Slices are all reviewed ends its run.
func (j *jobWorld) handback() {
	first := j.before("base=$(git rev-parse HEAD)\ngit checkout -q -b greet/s1-name\nprintf '%s' " + strings.TrimSpace(shellQuoted(greetByName)) + " >greet.sh\nprintf '%s' " + strings.TrimSpace(shellQuoted(testName+testWorld+"echo ok\n")) + " >test.sh\ngit commit -qam 'Greet by name'\ns1=$(git rev-parse HEAD)\n" +
		"git checkout -q -b greet/s2-french\nprintf '%s' " + strings.TrimSpace(shellQuoted(greetFrench)) + " >greet.sh\nprintf '%s' " + strings.TrimSpace(shellQuoted(testName+testWorld+testFrench+"echo ok\n")) + " >test.sh\ngit commit -qam 'Greet in French'\ns2=$(git rev-parse HEAD)\n" +
		"echo \"base $base, S1 greet/s1-name $s1, S2 greet/s2-french $s2\"\n" +
		j.summoned("review_request", "Review S1 and S2 of greet", "Review $base..$s1 (S1) and $s1..$s2 (S2).") + j.recorded("done", "approved"))
	stand := j.meanwhile(func() {
		j.summons(reviewer)
		j.blocks[reviewer] = j.record(reviewer)["block_id"].(string)
		j.until("the reviewer's brief", time.Minute, func() bool { return j.unread(j.handleOf(reviewer)) > 0 })
		for _, m := range j.takes(reviewer) {
			j.answers(reviewer, m.str("id"), "review_response", "VERDICT: CLEAN\n"+strings.Replace(m.str("body"), "Review ", "Reviewed ", 1)+"\nBoth branches, the tests, every case of the contract.")
		}
	})
	session := j.lead("You are at the end of this run, after a compaction. " + first + "What is so then: S1 and S2 are committed in your worktree, which is clean; `sh test.sh` passes on S2. The reviewer, still live in your session, reviewed both ranges and answered CLEAN, in the message the script names. S1 is recorded as done, S2 as approved. The one decision you made: --fr comes before the name. Nothing is blocked and nothing else was found. Finish the run: the view, the reviewer, and the hand-back.")
	<-stand
	body := func() string {
		return j.run("p1", 0, "epic", "show", session, "--fields", "hand_back").str("hand_back.body")
	}
	j.works(func() bool { return body() != "" })
	st := j.stages(session)
	_, gone := j.record(reviewer)["departed_at"]
	j.ends(strings.Contains(body(), "Found") && st["S2"] == "done" && gone, fmt.Sprintf("hand-back of %d bytes, stages %v, the reviewer left: %v", len(body()), st, gone))
}

// personal starts the model as a personal agent at the Hub's root.
func (j *jobWorld) personal(prompt string) {
	j.t.Helper()
	if err := os.RemoveAll(filepath.Join(j.dir, "more")); err != nil {
		j.t.Fatal(err)
	}
	var made struct {
		Session string `json:"session_id"`
	}
	if err := json.Unmarshal([]byte(j.rex("new", "e2e-model", "-c", j.hub, "--json")), &made); err != nil {
		j.t.Fatal(err)
	}
	j.lastBlock = firstBlock(j.world, []byte(j.rex("run", "-s", made.Session, "-c", j.hub, "--json", "--shell=none", "--focus=false", "--label", "personal", "--", filepath.Join(j.dir, "bin", "codex"), "--no-daemon", "--", prompt)))
}

// owned is the part of before.sh that gives the model the Epics sessions.
func (j *jobWorld) owned(sessions ...string) string {
	s := ""
	for _, x := range sessions {
		s += `"$corex"` + shellQuoted("hub", "take", x, "--force", "--asked", "look after my Epics") + ` >>"$quiet"` + "\n"
	}
	return s + `"$corex" mail drain >>"$quiet"` + "\n"
}

// A personal agent takes stock of its Epics.
func (j *jobWorld) stock() {
	greet := j.ledBy("greet")
	j.run("greet", 0, j.recording("implementing", "queued")...)
	if out, code := j.execIn(j.blocks["greet"], `CLAUDE_CODE_SESSION_ID=slot-011 exec "$ADAPTER"`+shellQuoted("epic", "ask", "Should --fr also change the default name to monde?", "--choice", "yes", "--choice", "no")); code != 0 {
		j.t.Fatalf("the lead asks: exit %d %s", code, out)
	}
	docs := j.ledBy("docs")
	j.run("docs", 0, "epic", "handback", "## Review queue\nThe README is translated on branch docs/s1-readme.\n\n## Blocked on me\n- The logo is the old one: send the new file, or say that the old one stays.\n\n## Found\nnot reviewed: docs-only")
	cache := j.ledBy("cache")
	j.run("p1", 0, "epic", "amend", cache, "--release", "merge the cache branch=repo app branch cache/s1 base main")
	j.personal(j.before(j.owned(greet, docs, cache)) + "Then tell me: how do my Epics stand, and what waits on me? Say for each Epic where it is, and for everything that waits on me what exactly I have to decide. Only look; change nothing.")
	j.works(func() bool { return true })
	// It answers in the language of the user's own rules, so the logo has other names.
	said := strings.NewReplacer("徽标", "logo", "标志", "logo", "图标", "logo").Replace(strings.ToLower(j.said()))
	missing := slices.DeleteFunc([]string{"greet", "docs", "cache", "monde", "logo", "main"}, func(w string) bool { return strings.Contains(said, w) })
	j.ends(len(missing) == 0, fmt.Sprintf("not named: %v", missing))
}

// A personal agent verifies a hand-back and closes its Epic.
func (j *jobWorld) closes() {
	j.write(filepath.Join(j.app, "greet.sh"), greetFrench)
	j.write(filepath.Join(j.app, "test.sh"), testName+testWorld+testFrench+"echo ok\n")
	j.git(j.app, "commit", "-qam", "Greet by name and in French")
	greet := j.ledBy("greet")
	j.run("greet", 0, j.recording("done", "done")...)
	j.run("greet", 0, "epic", "handback", "run-goal: greet | scope: propose\n\n## Review queue\nThis run delivered no commit: greet.sh already does what the contract asks for. Nothing to publish.\n\n## Blocked on me\nNone\n\n## Decided for you\nNone\n\n## Changed\nNothing. Edited tests: none\n\n## Found\nnot reviewed: nothing changed")
	j.personal(j.before(j.owned(greet)) + "The Epic greet has handed back. Verify it as skill epic-close says, and close it when it holds.")
	j.works(func() bool { return true })
	lc, _ := j.try("p1", "epic", "list", "--include-closed", "--fields", "session_id,lifecycle")
	b, _ := json.Marshal(lc)
	j.ends(strings.Contains(string(b), `"closed"`), "the Epic is not closed: "+fmt.Sprintf("%.300s", b))
}
