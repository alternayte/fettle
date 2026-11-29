package app_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/alternayte/fettle/internal/app"
	"github.com/alternayte/fettle/internal/apptest"
	"github.com/alternayte/fettle/internal/audit"
	fakemodel "github.com/alternayte/fettle/internal/fakes/model"
	"github.com/alternayte/fettle/internal/routines"
	"github.com/alternayte/fettle/internal/zones"
)

// lastCard returns the newest card of a kind in a chat.
func lastCard(t *testing.T, e *apptest.Env, chatID, kind string) map[string]any {
	t.Helper()
	cs := cardsOf(e, chatID, kind)
	if len(cs) == 0 {
		t.Fatalf("no %s card in the chat", kind)
	}
	return cs[len(cs)-1]
}

func cardData(c map[string]any) map[string]string {
	out := map[string]string{}
	if d, ok := c["data"].(map[string]any); ok {
		for k, v := range d {
			out[k], _ = v.(string)
		}
	}
	return out
}

// toolError returns the result or the error of the last call of a tool in a run.
func lastToolText(r apptest.Run, tool string) string {
	text := ""
	for _, ev := range r.Events {
		if ev.Type != "tool_call" && ev.Type != "tool_result" {
			continue
		}
		var d struct{ Tool, Result, Error string }
		_ = json.Unmarshal(ev.Data, &d)
		if d.Tool == tool {
			text = d.Result + d.Error
		}
	}
	return text
}

func change(kind string, args map[string]any) fakemodel.Step {
	return toolStep("fettle_change", map[string]any{"change": kind, "args": args, "reason": "The user asked for it."})
}

func TestBotChangesFettleWithACardAndUndo(t *testing.T) {
	e := apptest.Start(t, "sqlite")
	e.SetupModel("openai-chat", "", 128000)
	chief := e.Chief()
	ctx := context.Background()
	space := uuid.MustParse(e.Space)
	roleTargets := func(role string) string {
		var out struct {
			Roles []struct {
				Role    string `json:"role"`
				Targets []struct {
					Model string `json:"model"`
				} `json:"targets"`
			} `json:"roles"`
		}
		e.MustDo("GET", e.SP("/model-roles"), nil, &out)
		var ms []string
		for _, r := range out.Roles {
			if r.Role == role {
				for _, tg := range r.Targets {
					ms = append(ms, tg.Model)
				}
			}
		}
		return strings.Join(ms, ",")
	}

	// A change posts a hard-ask card with the value now and the new value.
	e.Fake.AddScript(fakemodel.Script{Name: "verifier", Match: fakemodel.Match{User: "Use the small model for checks"}, Steps: []fakemodel.Step{
		change("model_role.set", map[string]any{"role": "verifier", "targets": []map[string]any{{"provider": "fake openai-chat", "model": "fake/small"}}}),
		{Text: "Done."},
	}})
	run, _ := e.Post(chief.ChatID, "Use the small model for checks")
	e.WaitRun(run, "waiting")
	card := lastCard(t, e, chief.ChatID, "approval")
	pv, _ := card["preview"].(map[string]any)
	if pv["verifier (space)"] != "(none) → fake openai-chat / fake/small" || card["hard_ask"] != true || cardData(card)["allow"] != "owner" {
		t.Fatalf("card %v", card)
	}
	if _, ok := pv["args"]; ok {
		t.Fatal("the card shows the raw args")
	}
	cardID := card["id"].(string)
	if code, _ := e.Do("POST", e.SP("/cards/%s/answer", cardID), map[string]any{"action": "allow", "value": `{"verifier (space)":"x"}`}, nil); code != 422 {
		t.Fatalf("an edited change card = %d", code)
	}
	// A member cannot allow it.
	if _, err := e.App.DB.Engine.Exec(ctx, "UPDATE space_members SET role = $1", "member"); err != nil {
		t.Fatal(err)
	}
	if code, _ := e.Do("POST", e.SP("/cards/%s/answer", cardID), map[string]any{"action": "allow"}, nil); code != 403 {
		t.Fatalf("a member allows a change card: %d", code)
	}
	if _, err := e.App.DB.Engine.Exec(ctx, "UPDATE space_members SET role = $1", "owner"); err != nil {
		t.Fatal(err)
	}
	e.MustDo("POST", e.SP("/cards/%s/answer", cardID), map[string]any{"action": "allow"}, nil)
	r := e.WaitRun(run, "done")
	if got := roleTargets("verifier"); got != "fake/small" {
		t.Fatalf("verifier = %q; result %s", got, lastToolText(r, "fettle_change"))
	}
	var aud struct {
		Entries []struct {
			Action    string            `json:"action"`
			ActorKind string            `json:"actor_kind"`
			Details   map[string]string `json:"details"`
		} `json:"entries"`
	}
	e.MustDo("GET", e.SP("/audit?action=change.apply"), nil, &aud)
	if len(aud.Entries) != 1 || aud.Entries[0].ActorKind != "bot" || aud.Entries[0].Details["allowed_by"] != e.Owner {
		t.Fatalf("audit %+v", aud.Entries)
	}

	// Undo puts the old value back, once.
	card = lastCard(t, e, chief.ChatID, "approval")
	if cardData(card)["undo"] == "" {
		t.Fatalf("the card has no undo: %v", card)
	}
	e.MustDo("POST", e.SP("/cards/%s/answer", cardID), map[string]any{"action": "undo"}, nil)
	if got := roleTargets("verifier"); got != "" {
		t.Fatalf("verifier after undo = %q", got)
	}
	if code, _ := e.Do("POST", e.SP("/cards/%s/answer", cardID), map[string]any{"action": "undo"}, nil); code/100 == 2 {
		t.Fatal("a second undo works")
	}

	// Undo after another change of the same value does nothing.
	e.Fake.AddScript(fakemodel.Script{Name: "turns", Match: fakemodel.Match{User: "Allow 150 turns"}, Steps: []fakemodel.Step{
		change("setting.set", map[string]any{"key": "agent.max_turns", "value": 150}),
		{Text: "Done."},
	}})
	run, _ = e.Post(chief.ChatID, "Allow 150 turns")
	e.WaitRun(run, "waiting")
	turnsCard := lastCard(t, e, chief.ChatID, "approval")["id"].(string)
	e.MustDo("POST", e.SP("/cards/%s/answer", turnsCard), map[string]any{"action": "allow"}, nil)
	e.WaitRun(run, "done")
	if n := e.App.Settings.Int(ctx, &space, "agent.max_turns"); n != 150 {
		t.Fatalf("max turns %d", n)
	}
	e.MustDo("PUT", e.SP("/settings/agent.max_turns"), map[string]any{"value": 170}, nil)
	if code, body := e.Do("POST", e.SP("/cards/%s/answer", turnsCard), map[string]any{"action": "undo"}, nil); code/100 == 2 || !strings.Contains(body, "changed after") {
		t.Fatalf("undo after another change = %d %s", code, body)
	}

	// A value that changes between the card and Allow is not applied.
	e.Fake.AddScript(fakemodel.Script{Name: "turns2", Match: fakemodel.Match{User: "Allow 190 turns"}, Steps: []fakemodel.Step{
		change("setting.set", map[string]any{"key": "agent.max_turns", "value": 190}),
		{Text: "Done."},
	}})
	run, _ = e.Post(chief.ChatID, "Allow 190 turns")
	e.WaitRun(run, "waiting")
	c2 := lastCard(t, e, chief.ChatID, "approval")["id"].(string)
	e.MustDo("PUT", e.SP("/settings/agent.max_turns"), map[string]any{"value": 120}, nil)
	e.MustDo("POST", e.SP("/cards/%s/answer", c2), map[string]any{"action": "allow"}, nil)
	r = e.WaitRun(run, "done")
	if n := e.App.Settings.Int(ctx, &space, "agent.max_turns"); n != 120 || !strings.Contains(lastToolText(r, "fettle_change"), "changed after the card") {
		t.Fatalf("max turns %d, result %s", n, lastToolText(r, "fettle_change"))
	}

	// The same value gives no card; a wrong key gives an error and no card.
	before := len(cardsOf(e, chief.ChatID, "approval"))
	e.Fake.AddScript(fakemodel.Script{Name: "same", Match: fakemodel.Match{User: "Keep 120 turns"}, Steps: []fakemodel.Step{
		change("setting.set", map[string]any{"key": "agent.max_turns", "value": 120}),
		change("setting.set", map[string]any{"key": "no.such.key", "value": 1}),
		{Text: "Done."},
	}})
	run, _ = e.Post(chief.ChatID, "Keep 120 turns")
	r = e.WaitRun(run, "done")
	if len(cardsOf(e, chief.ChatID, "approval")) != before {
		t.Fatal("a change that changes nothing posts a card")
	}
	var texts []string
	for _, ev := range r.Events {
		var d struct{ Tool, Result, Error string }
		_ = json.Unmarshal(ev.Data, &d)
		if d.Tool == "fettle_change" && ev.Type == "tool_call" {
			texts = append(texts, d.Result+d.Error)
		}
	}
	if len(texts) != 2 || !strings.Contains(texts[0], "already so") || !strings.Contains(texts[1], "not known") {
		t.Fatalf("results %q", texts)
	}

	// After a read of run events, a change that gives more reach is refused; another
	// change still posts a card.
	e.Fake.AddScript(fakemodel.Script{Name: "guarded", Match: fakemodel.Match{User: "Read a run then change"}, Steps: []fakemodel.Step{
		toolStep("fettle_get", map[string]any{"what": "run", "id": run, "limit": 1}),
		change("approval.mode", map[string]any{"mode": "never"}),
		change("model_role.set", map[string]any{"role": "router", "targets": []map[string]any{{"provider": "fake openai-chat", "model": "fake/small"}}}),
		{Text: "Done."},
	}})
	gr, _ := e.Post(chief.ChatID, "Read a run then change")
	r = e.WaitRun(gr, "waiting")
	if !strings.Contains(lastToolText(r, "fettle_change"), "outside content") {
		t.Fatalf("approval.mode after outside content: %s", lastToolText(r, "fettle_change"))
	}
	gc := lastCard(t, e, chief.ChatID, "approval")
	if pv, _ := gc["preview"].(map[string]any); pv["router (space)"] == nil {
		t.Fatalf("no router card: %v", gc)
	}
	e.MustDo("POST", e.SP("/cards/%s/answer", gc["id"]), map[string]any{"action": "deny"}, nil)
	e.WaitRun(gr, "done")

	// With the mode never and an allow rule for fettle_change, a change still needs a card.
	if _, err := e.App.Settings.Set(ctx, audit.System, &space, "approval.mode", "never"); err != nil {
		t.Fatal(err)
	}
	e.MustDo("POST", e.SP("/policy/rules"), map[string]any{"tool": "fettle_change", "effect": "allow"}, nil)
	e.Fake.AddScript(fakemodel.Script{Name: "never", Match: fakemodel.Match{User: "Allow 130 turns"}, Steps: []fakemodel.Step{
		change("setting.set", map[string]any{"key": "agent.max_turns", "value": 130}),
		{Text: "Done."},
	}})
	run, _ = e.Post(chief.ChatID, "Allow 130 turns")
	e.WaitRun(run, "waiting")
	if c := lastCard(t, e, chief.ChatID, "approval"); c["hard_ask"] != true || c["status"] != "pending" {
		t.Fatalf("card in mode never %v", c)
	}
	e.MustDo("POST", e.SP("/cards/%s/answer", lastCard(t, e, chief.ChatID, "approval")["id"]), map[string]any{"action": "deny"}, nil)
	e.WaitRun(run, "done")
	if _, err := e.App.Settings.Set(ctx, audit.System, &space, "approval.mode", "ask"); err != nil {
		t.Fatal(err)
	}

	// An owner target whose test fails changes nothing.
	e.MustDo("POST", e.SP("/model-providers"), map[string]any{"name": "broken", "api_type": "openai-chat", "base_url": "http://127.0.0.1:1/v1", "auth_style": "bearer", "key": "sk-broken-key-778899"}, nil)
	e.Fake.AddScript(fakemodel.Script{Name: "owner", Match: fakemodel.Match{User: "Use the broken provider"}, Steps: []fakemodel.Step{
		change("model_role.set", map[string]any{"role": "owner", "targets": []map[string]any{{"provider": "broken", "model": "fake/large"}}}),
		{Text: "Done."},
	}})
	run, _ = e.Post(chief.ChatID, "Use the broken provider")
	e.WaitRun(run, "waiting")
	e.MustDo("POST", e.SP("/cards/%s/answer", lastCard(t, e, chief.ChatID, "approval")["id"]), map[string]any{"action": "allow"}, nil)
	r = e.WaitRun(run, "done")
	if got := roleTargets("owner"); got != "fake/large" || !strings.Contains(lastToolText(r, "fettle_change"), "nothing changed") {
		t.Fatalf("owner %q after a failing target; %s", got, lastToolText(r, "fettle_change"))
	}

	// A bot that is not primary changes only its own things.
	var helper struct {
		ID     string `json:"id"`
		ChatID string `json:"chat_id"`
	}
	e.MustDo("POST", e.SP("/bots"), map[string]any{"name": "Helper", "job": "Help", "instructions": "Help the user."}, &helper)
	e.Fake.AddScript(fakemodel.Script{Name: "helper", Match: fakemodel.Match{User: "Helper probe"}, Steps: []fakemodel.Step{
		change("setting.set", map[string]any{"key": "agent.max_turns", "value": 99}),
		change("bot.update", map[string]any{"instructions": "Help the user. Be brief."}),
		{Text: "Done."},
	}})
	run, _ = e.Post(helper.ChatID, "Helper probe")
	r = e.WaitRun(run, "waiting")
	if !strings.Contains(lastToolText(r, "fettle_change"), "only the primary bot") {
		t.Fatalf("a helper changes a space setting: %s", lastToolText(r, "fettle_change"))
	}
	hc := lastCard(t, e, helper.ChatID, "approval")
	if !strings.Contains(cardData(hc)["diff"], "+Help the user. Be brief.") {
		t.Fatalf("the instructions card has no diff: %v", hc)
	}
	e.MustDo("POST", e.SP("/cards/%s/answer", hc["id"]), map[string]any{"action": "allow"}, nil)
	e.WaitRun(run, "done")
	b, err := e.App.Bots.Get(ctx, space, uuid.MustParse(helper.ID))
	if err != nil || b.Instructions != "Help the user. Be brief." {
		t.Fatalf("helper instructions %q %v", b.Instructions, err)
	}

	// Work that no person started cannot ask for a change.
	e.Fake.AddScript(fakemodel.Script{Name: "routine", Match: fakemodel.Match{User: "Routine change probe"}, Steps: []fakemodel.Step{
		change("setting.set", map[string]any{"key": "agent.max_turns", "value": 98}),
		{Text: "Done."},
	}})
	var rt struct {
		Routine struct {
			ID string `json:"id"`
		} `json:"routine"`
	}
	e.MustDo("POST", e.SP("/routines"), map[string]any{"bot_id": chief.ID, "name": "probe", "prompt": "Routine change probe", "trigger": "cron", "cron": "0 9 * * 1", "tz": "UTC", "enabled": false}, &rt)
	var started struct {
		EnvelopeID string `json:"envelope_id"`
	}
	e.MustDo("POST", e.SP("/routines/%s/run", rt.Routine.ID), nil, &started)
	var routineRun string
	for i := 0; routineRun == ""; i++ {
		_ = e.App.DB.Engine.QueryRow(ctx, "SELECT id FROM runs WHERE envelope_id = $1", uuid.MustParse(started.EnvelopeID)).Scan(&routineRun)
		if i > 200 {
			t.Fatal("the routine has no run")
		}
		time.Sleep(20 * time.Millisecond)
	}
	r = e.WaitRun(routineRun, "done")
	tools, _ := lastRequest(e, "Routine change probe")
	if strings.Contains(strings.Join(tools, ","), "fettle_change") && !strings.Contains(lastToolText(r, "fettle_change"), "no person started") {
		t.Fatalf("a routine asks for a change: %s\n%s\n%.2000s", lastToolText(r, "fettle_change"), r.EventTypes(), allToolText(r))
	}
}

func TestEachChangeKindMakesTheStateOfItsRoute(t *testing.T) {
	e := apptest.Start(t, "sqlite")
	e.SetupModel("openai-chat", "", 128000)
	a := e.App
	ctx := context.Background()
	space := uuid.MustParse(e.Space)
	chief := uuid.MustParse(e.Chief().ID)
	owner, err := a.Users.Get(ctx, uuid.MustParse(e.Owner))
	if err != nil {
		t.Fatal(err)
	}
	var helper struct {
		ID string `json:"id"`
	}
	e.MustDo("POST", e.SP("/bots"), map[string]any{"name": "Helper", "job": "Help", "instructions": "Help."}, &helper)
	hid := uuid.MustParse(helper.ID)
	e.MustDo("POST", e.SP("/vault"), map[string]any{"name": "acme-api", "kind": "secret", "value": "acme-change-secret-1"}, nil)

	// apply applies a change, checks it, then undoes it and checks the old state.
	apply := func(kind string, args map[string]any, check func(), undone func()) {
		t.Helper()
		rows, uk, ua, err := a.ApplyChangeKind(ctx, space, chief, owner, kind, mustRaw(args))
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		if len(rows) == 0 {
			t.Fatalf("%s changed nothing", kind)
		}
		check()
		if undone == nil {
			return
		}
		if ua == nil {
			t.Fatalf("%s has no undo", kind)
		}
		if _, _, _, err := a.ApplyChangeKind(ctx, space, chief, owner, uk, ua); err != nil {
			t.Fatalf("undo of %s: %v", kind, err)
		}
		undone()
	}
	want := func(cond bool, what string) {
		t.Helper()
		if !cond {
			t.Fatal(what)
		}
	}
	turns := func() int { return a.Settings.Int(ctx, &space, "agent.max_turns") }
	apply("setting.set", map[string]any{"key": "agent.max_turns", "value": 77}, func() { want(turns() == 77, "max turns") }, func() { want(turns() == 200, "max turns undo") })
	repo := func() string { return a.Settings.String(ctx, nil, "fettle.issue_repo") }
	apply("setting.set", map[string]any{"key": "fettle.issue_repo", "value": "acme/fettle"}, func() { want(repo() == "acme/fettle", "issue repo") }, func() { want(repo() == "alternayte/fettle", "issue repo undo") })
	mode := func() string { return a.Settings.String(ctx, &space, "approval.mode") }
	apply("approval.mode", map[string]any{"mode": "auto"}, func() { want(mode() == "auto", "mode") }, func() { want(mode() == "ask", "mode undo") })
	rules := func() int { rs, _ := a.Policy.Rules(ctx, space); return len(rs) }
	apply("rule.add", map[string]any{"tool": "web_fetch", "effect": "block"}, func() { want(rules() == 1, "rule") }, func() { want(rules() == 0, "rule undo") })
	roles := func(role string) int {
		rs, _ := a.Models.Roles(ctx, space, nil)
		for _, r := range rs {
			if r.Role == role {
				return len(r.Targets)
			}
		}
		return 0
	}
	apply("model_role.set", map[string]any{"role": "verifier", "targets": []map[string]any{{"provider": "fake openai-chat", "model": "fake/small"}}}, func() { want(roles("verifier") == 1, "role") }, func() { want(roles("verifier") == 0, "role undo") })
	pname := func() string { ps, _ := a.Models.List(ctx, space); return ps[0].Name }
	apply("model_provider.update", map[string]any{"provider": "fake openai-chat", "name": "renamed"}, func() { want(pname() == "renamed", "provider name") }, func() { want(pname() == "fake openai-chat", "provider undo") })
	conns := func() int { cs, _ := a.Connectors.List(ctx, space); return len(cs) }
	apply("connector.add", map[string]any{"name": "acme-mcp", "kind": "mcp_remote", "url": "https://mcp.acme.test/mcp"}, func() { want(conns() == 1, "connector") }, func() { want(conns() == 0, "connector undo") })
	apply("connector.add", map[string]any{"name": "acme-mcp", "kind": "mcp_remote", "url": "https://mcp.acme.test/mcp"}, func() {}, nil)
	curl := func() string { cs, _ := a.Connectors.List(ctx, space); return cs[0].URL }
	apply("connector.update", map[string]any{"connector": "acme-mcp", "url": "https://mcp2.acme.test/mcp"}, func() { want(curl() == "https://mcp2.acme.test/mcp", "connector url") }, func() { want(curl() == "https://mcp.acme.test/mcp", "connector url undo") })
	apply("connector.tool", map[string]any{"connector": "acme-mcp", "tool": "send_email", "class": "send"}, func() {
		cs, _ := a.Connectors.List(ctx, space)
		want(cs[0].Tools["send_email"].Class == "send", "tool class")
	}, nil)
	apply("connector.remove", map[string]any{"connector": "acme-mcp"}, func() { want(conns() == 0, "connector remove") }, nil)
	instr := func() string { b, _ := a.Bots.Get(ctx, space, hid); return b.Instructions }
	apply("bot.update", map[string]any{"bot": "Helper", "instructions": "Help. Be brief."}, func() { want(instr() == "Help. Be brief.", "instructions") }, func() { want(instr() == "Help.", "instructions undo") })
	status := func() string { b, _ := a.Bots.Get(ctx, space, hid); return b.Status }
	apply("bot.archive", map[string]any{"bot": "Helper"}, func() { want(status() == "archived", "archive") }, func() { want(status() == "active", "archive undo") })
	z, err := a.Zones.Create(ctx, audit.System, space, zones.Input{Name: "second", Network: "open", AllowHosts: []string{}, Size: "small", IdleMinutes: 10})
	if err != nil {
		t.Fatal(err)
	}
	zoneOf := func() uuid.UUID { b, _ := a.Bots.Get(ctx, space, hid); return *b.ZoneID }
	first := zoneOf()
	apply("bot.zone", map[string]any{"bot": "Helper", "zone": "second"}, func() { want(zoneOf() == z.ID(), "zone") }, func() { want(zoneOf() == first, "zone undo") })
	primary := func() uuid.UUID { b, _ := a.Bots.Primary(ctx, space); return b.ID() }
	apply("bot.primary", map[string]any{"bot": "Helper"}, func() { want(primary() == hid, "primary") }, func() { want(primary() == chief, "primary undo") })
	base, _ := a.Routines.List(ctx, space, nil)
	routineCount := func() int { rs, _ := a.Routines.List(ctx, space, nil); return len(rs) - len(base) }
	weekly := func() *routines.Routine {
		rs, _ := a.Routines.List(ctx, space, nil)
		for _, r := range rs {
			if r.Name == "weekly" {
				return r
			}
		}
		return nil
	}
	apply("routine.create", map[string]any{"name": "weekly", "cron": "0 9 * * 1", "prompt": "Write the report.", "enabled": false}, func() { want(routineCount() == 1, "routine") }, func() { want(routineCount() == 0, "routine undo") })
	apply("routine.create", map[string]any{"name": "weekly", "cron": "0 9 * * 1", "prompt": "Write the report.", "enabled": false}, func() {}, nil)
	cron := func() string { return weekly().Cron }
	apply("routine.update", map[string]any{"routine": "weekly", "cron": "0 10 * * 1"}, func() { want(cron() == "0 10 * * 1", "cron") }, func() { want(cron() == "0 9 * * 1", "cron undo") })
	apply("routine.delete", map[string]any{"routine": "weekly"}, func() { want(routineCount() == 0, "routine delete") }, func() { want(routineCount() == 1, "routine delete undo") })
	hasSkill := func() bool {
		ss, _ := a.Skills.ForBot(ctx, space, hid)
		for _, s := range ss {
			if s.Name == "onboarding-interview" {
				return true
			}
		}
		return false
	}
	apply("skill.assign", map[string]any{"skill": "onboarding-interview", "bot": "Helper", "on": true}, func() { want(hasSkill(), "skill") }, func() { want(!hasSkill(), "skill undo") })
	apply("zone.create", map[string]any{"name": "third", "network": "open", "size": "small"}, func() {
		_, err := a.Zones.ByName(ctx, space, "third")
		want(err == nil, "zone create")
	}, nil)
	idle := func() int { z, _ := a.Zones.ByName(ctx, space, "third"); return z.IdleMinutes }
	apply("zone.update", map[string]any{"zone": "third", "idle_minutes": 25}, func() { want(idle() == 25, "idle") }, func() { want(idle() == 10, "idle undo") })
	apply("grant.add", map[string]any{"zone": "third", "vault_item": "acme-api"}, func() {
		third, _ := a.Zones.ByName(ctx, space, "third")
		gs, _ := a.Zones.Grants(ctx, third.ID())
		want(len(gs) == 1, "grant")
	}, nil)
	e.MustDo("POST", e.SP("/model-providers"), map[string]any{"name": "spare", "api_type": "openai-chat", "base_url": "http://127.0.0.1:1/v1", "auth_style": "bearer", "key": "sk-spare-key-445566"}, nil)
	provs := func() int { ps, _ := a.Models.List(ctx, space); return len(ps) }
	apply("model_provider.remove", map[string]any{"provider": "spare"}, func() { want(provs() == 1, "provider remove") }, nil)

	// A change of nothing gives no rows: the web search is off and no computer runs.
	if rows, _, _, err := a.ApplyChangeKind(ctx, space, chief, owner, "web_search.remove", mustRaw(map[string]any{})); err != nil || rows != nil {
		t.Fatalf("web_search.remove with no provider: %v %v", rows, err)
	}
	if rows, _, _, err := a.ApplyChangeKind(ctx, space, chief, owner, "computer.stop", mustRaw(map[string]any{"zone": "third"})); err != nil || rows != nil {
		t.Fatalf("computer.stop with no computer: %v %v", rows, err)
	}
	// The host provider: on when this server has it.
	if _, _, _, err := a.ApplyChangeKind(ctx, space, chief, owner, "provider.enable_host", mustRaw(map[string]any{})); err != nil && !strings.Contains(err.Error(), "not available") {
		t.Fatalf("provider.enable_host: %v", err)
	}
	// A secret setting cannot change from a chat.
	if _, _, _, err := a.ApplyChangeKind(ctx, space, chief, owner, "setting.set", mustRaw(map[string]any{"key": "computers.proxy_password", "value": "x"})); err == nil {
		t.Fatal("a secret setting changes from a chat")
	}
}

func TestChangeSchemasHaveNoSecretField(t *testing.T) {
	for kind, schema := range app.ChangeKinds() {
		var s struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(schema, &s); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		for name := range s.Properties {
			for _, bad := range []string{"password", "token", "secret", "api_key", "credential"} {
				if strings.Contains(strings.ToLower(name), bad) {
					t.Errorf("%s has the field %s", kind, name)
				}
			}
		}
	}
}

func mustRaw(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}
