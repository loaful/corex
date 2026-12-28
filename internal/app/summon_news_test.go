package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

func within5m(r *SummonRequest) { r.NewsWithin = 5 * time.Minute }

// armed reports whether the newest unread mail of h carries a reminder.
func armed(t *testing.T, e Env, h core.Handle) bool {
	t.Helper()
	ids := unread(t, e, string(h))
	if len(ids) == 0 {
		t.Fatalf("%s has no mail", h)
	}
	b, err := os.ReadFile(filepath.Join(e.Paths.Extensions(), "provenance", ids[len(ids)-1]+".json"))
	var p store.Provenance
	if err != nil || json.Unmarshal(b, &p) != nil {
		t.Fatalf("the provenance of %s's mail: %s %v", h, b, err)
	}
	return p.HasNewsWithin
}

// A summon's --news-within is on the request it mails, however that reaches
// the agent: to a live one, to a departed one before its resume, to a started
// one once it is adopted, and to each seat of a council. Without it none is.
func TestASummonArmsNewsWithinOnTheRequestItMails(t *testing.T) {
	peer := seed{Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock", BlockID: "block:b", SessionID: "session:s", Role: "reviewer", AgentPID: 2, AgentSessionID: "thread-2"}
	t.Run("a live peer", func(t *testing.T) {
		e, _, loc := summonWorld(t)
		peer := peer
		peer.AdoptedAt, peer.Cwd = e.Now(), workDir(t, e, "app")
		add(t, e, peer)
		if summon(t, e, loc, "codex-02"); armed(t, e, "codex-02") {
			t.Error("a summon without it armed a reminder")
		}
		if res := summon(t, e, loc, "codex-02", within5m); res.Action != "deliver" || !armed(t, e, "codex-02") {
			t.Errorf("not armed: %+v", res)
		}
	})
	t.Run("a departed peer", func(t *testing.T) {
		e, _, loc := summonWorld(t)
		peer := peer
		peer.AdoptedAt, peer.Cwd = e.Now(), workDir(t, e, "app")
		add(t, e, departed(peer, e.Now()))
		if res := summon(t, e, loc, "codex-02", within5m); res.Action != "resume" || !armed(t, e, "codex-02") {
			t.Errorf("not armed: %+v", res)
		}
	})
	t.Run("a started peer", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		req := SummonRequest{Target: "reviewer", Kind: "todo", Subject: "s", Body: "b", Asked: "review it", NewsWithin: 5 * time.Minute}
		res, err := e.Summon(context.Background(), loc, req)
		if err != nil || res.Action != "start" {
			t.Fatalf("%+v %v", res, err)
		}
		rec := adoptLaunch(t, e, term, term.launches[0], res.Harness, "thread-9")
		must(t, e.Deliver(context.Background(), loc, rec.Handle, req))
		if !armed(t, e, rec.Handle) {
			t.Error("not armed")
		}
	})
	t.Run("a council", func(t *testing.T) {
		e, _, loc := summonWorld(t)
		e.LookPath = installedOnly(core.Codex, core.Agy, core.Claude)
		wt := workDir(t, e, "app")
		for i, k := range []core.Kind{core.Codex, core.Agy, core.Claude} {
			add(t, e, seed{Handle: core.Handle(string(k) + "-11"), Kind: k, Server: "unix:///fake.sock", BlockID: "block:" + string(k), SessionID: "session:s", Role: "reviewer", AgentPID: 20 + i, AgentSessionID: "seat-" + string(k), AdoptedAt: e.Now(), Cwd: wt})
		}
		res := summon(t, e, loc, "reviewer", councilOf(within5m, func(r *SummonRequest) { r.Cwd = wt }))
		if len(res.Handles) != 3 {
			t.Fatalf("%+v", res)
		}
		for _, h := range res.Handles {
			if !armed(t, e, h) {
				t.Errorf("%s: not armed", h)
			}
		}
	})
}

// amq itself tells the caller of a summoned peer that stays silent.
func TestASummonedPeersSilenceIsTold(t *testing.T) {
	e, _, loc := summonWorld(t)
	useRealAmq(t, &e)
	add(t, e, seed{Handle: "claude-01", Kind: core.Claude, Server: "unix:///fake.sock", BlockID: block, SessionID: "session:s", WindowID: "window:1", AgentPID: e.Rex.(*fakeTerm).fgPID, AdoptedAt: e.Now(), Cwd: workDir(t, e, "app")})
	add(t, e, seed{Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock", BlockID: "block:b", SessionID: "session:s", Role: "reviewer", AgentPID: 2, AdoptedAt: e.Now()})
	summon(t, e, loc, "codex-02", func(r *SummonRequest) { r.NewsWithin = time.Millisecond })
	asked := unread(t, e, "codex-02")[0]
	promoteDueFollowUps(t, e, "claude-01", 1)
	if body := lastBody(t, e, "claude-01"); !strings.Contains(body, asked) {
		t.Errorf("the notice does not name %s:\n%s", asked, body)
	}
}

// A caller amq cannot remind is told so before anything is mailed or
// launched, by a dry run too.
func TestASummonRefusesAReminderNobodyWouldBring(t *testing.T) {
	for _, dry := range []bool{false, true} {
		e, term, loc := summonWorld(t)
		s := seedOf(recordNamed(t, e, "claude-01"))
		s.Kind = core.Pi
		plant(t, e, s)
		_, err := e.Summon(context.Background(), loc, SummonRequest{Target: "reviewer", Kind: "todo", Subject: "s", Body: "b", Asked: "review it", NewsWithin: time.Minute, DryRun: dry})
		if err == nil || !strings.Contains(err.Error(), "without an amq wake daemon") || len(term.launches) != 0 {
			t.Errorf("dry run %v: %v, %d launches", dry, err, len(term.launches))
		}
	}
}
