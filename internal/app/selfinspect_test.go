package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/alternayte/fettle/internal/app"
	"github.com/alternayte/fettle/internal/apptest"
	"github.com/alternayte/fettle/internal/audit"
	"github.com/alternayte/fettle/internal/bots"
	"github.com/alternayte/fettle/internal/envelopes"
	fakemodel "github.com/alternayte/fettle/internal/fakes/model"
	"github.com/alternayte/fettle/internal/runs"
	"github.com/alternayte/fettle/internal/spaces"
	"github.com/alternayte/fettle/internal/zones"
)

// sideResults returns the results and errors of the tool_result events of a run in order,
// for tools with side effects such as fettle_test.
func sideResults(r apptest.Run, tool string) []string {
	var out []string
	for _, ev := range r.Events {
		if ev.Type != "tool_result" {
			continue
		}
		var d struct{ Tool, Result, Error string }
		_ = json.Unmarshal(ev.Data, &d)
		if d.Tool == tool {
			out = append(out, d.Result+d.Error)
		}
	}
	return out
}

// allToolText returns the text of every tool result of a run.
func allToolText(r apptest.Run) string {
	var b strings.Builder
	for _, ev := range r.Events {
		if ev.Type == "tool_call" || ev.Type == "tool_result" {
			var d struct{ Result, Error string }
			_ = json.Unmarshal(ev.Data, &d)
			b.WriteString(d.Result + d.Error + "\n")
		}
	}
	return b.String()
}

func TestBotReadsFettleWithTheRightsOfThePerson(t *testing.T) {
	e := apptest.Start(t, "sqlite")
	e.SetupModel("openai-chat", "", 128000)
	chief := e.Chief()
	ctx := context.Background()
	const secret = "acme-vault-secret-9931"
	e.MustDo("POST", e.SP("/vault"), map[string]any{"name": "acme-api", "kind": "secret", "value": secret}, nil)
	// A log record that holds a vault value: the log keeps it without the value.
	space := uuid.MustParse(e.Space)
	e.App.Vault.Redactor.Register(space, "acme-api", secret)
	e.App.Log.Warn("acme probe for the log test", "token", secret)

	e.Fake.AddScript(fakemodel.Script{Name: "get", Match: fakemodel.Match{User: "Which model do you use"}, Steps: []fakemodel.Step{
		toolStep("fettle_get", map[string]any{}),
		toolStep("fettle_get", map[string]any{"what": "models"}),
		toolStep("fettle_get", map[string]any{"what": "vault"}),
		toolStep("fettle_get", map[string]any{"what": "settings"}),
		toolStep("fettle_get", map[string]any{"what": "logs", "query": "acme probe"}),
		{Text: "fake/large."},
	}})
	run1, _ := e.Post(chief.ChatID, "Which model do you use for checks?")
	r := e.WaitRun(run1, "done")
	tools, system := lastRequest(e, "Which model do you use")
	if !strings.Contains(strings.Join(tools, ","), "fettle_get") || !strings.Contains(strings.Join(tools, ","), "fettle_test") {
		t.Fatalf("the bot has no fettle_get or fettle_test: %v", tools)
	}
	if !strings.Contains(system, "read the failed run with fettle_get") {
		t.Fatal("the base rules do not name fettle_get")
	}
	text := allToolText(r)
	for _, want := range []string{"models:", "fake/large", "acme-api", "agent.max_turns", `"server"`, "acme probe for the log test"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the results have no %q:\n%.4000s", want, text)
		}
	}
	for _, bad := range []string{secret, "sk-fake-test-key-123456", "last4"} {
		if strings.Contains(text, bad) {
			t.Fatalf("a result holds %q", bad)
		}
	}

	// The bot reads its own run with the data of each event. After that read, a memory
	// write needs a card (§11.3).
	e.Fake.AddScript(fakemodel.Script{Name: "run", Match: fakemodel.Match{User: "Look at the last run"}, Steps: []fakemodel.Step{
		toolStep("fettle_get", map[string]any{"what": "run", "id": run1, "limit": 4}),
		toolStep("remember", map[string]any{"fact": "The user asks about models."}),
		{Text: "Done."},
	}})
	run2, _ := e.Post(chief.ChatID, "Look at the last run")
	r2 := e.WaitRun(run2, "waiting")
	got := toolResults(t, r2)["fettle_get"]
	if !strings.Contains(got, `"data"`) || !strings.Contains(got, `"model_turn"`) {
		t.Fatalf("the own run has no event data: %.800s\n%s\n%.2000s", got, r2.EventTypes(), allToolText(r2))
	}
	if len(cardsOf(e, chief.ChatID, "approval")) == 0 {
		t.Fatal("remember after a read of run events posts no card")
	}
	e.MustDo("POST", e.SP("/runs/%s/stop", run2), nil, nil)
	e.WaitRun(run2, "cancelled")

	// fettle_test runs the test of a Settings page, and stops after 5 tests in one run.
	var broken apptest.Provider
	e.MustDo("POST", e.SP("/model-providers"), map[string]any{"name": "broken", "api_type": "openai-chat", "base_url": "http://127.0.0.1:1/v1", "auth_style": "bearer", "key": "sk-broken-key-778899"}, &broken)
	steps := []fakemodel.Step{toolStep("fettle_test", map[string]any{"target": "model_provider", "id": "broken", "model": "fake/large"})}
	for range 5 {
		steps = append(steps, toolStep("fettle_test", map[string]any{"target": "web_search"}))
	}
	steps = append(steps, fakemodel.Step{Text: "Tested."})
	e.Fake.AddScript(fakemodel.Script{Name: "tests", Match: fakemodel.Match{User: "Test the broken provider"}, Steps: steps})
	run3, _ := e.Post(chief.ChatID, "Test the broken provider")
	res := sideResults(e.WaitRun(run3, "done"), "fettle_test")
	if len(res) != 6 {
		t.Fatalf("%d fettle_test results: %v", len(res), res)
	}
	if strings.Contains(res[0], "sk-broken-key-778899") || !strings.Contains(strings.ToLower(res[0]), "fail") && !strings.Contains(strings.ToLower(res[0]), "refused") {
		t.Fatalf("the provider test does not show the failure: %.600s", res[0])
	}
	if !strings.Contains(res[5], "already ran 5 tests") {
		t.Fatalf("the sixth test is not refused: %s", res[5])
	}

	// A failed run with a model turn has Find the cause, and the action starts work for its bot.
	if _, err := e.App.DB.Engine.Exec(ctx, "UPDATE runs SET status = $1 WHERE id = $2", runs.StatusFailed, uuid.MustParse(run1)); err != nil {
		t.Fatal(err)
	}
	var rv struct {
		Line struct {
			FindCause bool `json:"find_cause"`
		} `json:"line"`
	}
	e.MustDo("GET", e.SP("/runs/%s", run1), nil, &rv)
	if !rv.Line.FindCause {
		t.Fatal("the failed run has no find_cause")
	}
	e.Fake.AddScript(fakemodel.Script{Name: "cause", Match: fakemodel.Match{User: "Find the cause of the failure"}, Steps: []fakemodel.Step{{Text: "The cause is a test."}}})
	var started struct {
		RunID string `json:"run_id"`
	}
	e.MustDo("POST", e.SP("/runs/%s/find-cause", run1), nil, &started)
	nr, err := e.App.Runs.Get(ctx, space, uuid.MustParse(started.RunID))
	if err != nil || nr.BotID.String() != chief.ID {
		t.Fatalf("find-cause run %v %v", nr, err)
	}
	env, _ := e.App.Envs.Get(ctx, space, nr.EnvelopeID)
	if !strings.Contains(env.Goal, run1) || env.Origin != "user" {
		t.Fatalf("find-cause goal %q origin %q", env.Goal, env.Origin)
	}
	e.WaitRun(started.RunID, "done")

	// A failed run with no model turn has no Find the cause: the model itself failed.
	if _, err := e.App.DB.Engine.Exec(ctx, "DELETE FROM run_events WHERE run_id = $1 AND type = 'model_turn'", uuid.MustParse(run3)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.App.DB.Engine.Exec(ctx, "UPDATE runs SET status = $1 WHERE id = $2", runs.StatusFailed, uuid.MustParse(run3)); err != nil {
		t.Fatal(err)
	}
	rv.Line.FindCause = false
	e.MustDo("GET", e.SP("/runs/%s", run3), nil, &rv)
	if rv.Line.FindCause {
		t.Fatal("a run with no model turn has find_cause")
	}
	if code, body := e.Do("POST", e.SP("/runs/%s/find-cause", run3), nil, nil); code != 409 {
		t.Fatalf("find-cause of a run with no model turn = %d %s", code, body)
	}
}

// getRoutes is the primary route of each value of what, after /spaces/{space}.
var getRoutes = map[string]string{
	"settings": "/settings", "models": "/model-providers", "connectors": "/connectors", "web_search": "/web-search",
	"zones": "/zones", "bots": "/bots", "routines": "/routines", "skills": "/skills", "policy": "/policy",
	"vault": "/vault", "usage": "/usage", "runs": "/runs", "run": "/runs/{run}", "audit": "/audit",
}

func TestFettleGetFollowsTheRightsOfEachRoute(t *testing.T) {
	r := startRights(t)
	a := r.a
	ctx := context.Background()
	acme := uuid.MustParse(r.acme)
	chief := uuid.MustParse(r.ids["bot"])

	// A run of Chief: the space has no model, so it fails.
	code, _, body := r.owner.do("POST", "/api/v1/spaces/"+r.acme+"/chats/"+r.ids["chat"]+"/messages", map[string]any{"body": "Hello"}, "")
	if code != 200 {
		t.Fatalf("post %d %s", code, body)
	}
	var posted struct {
		RunID string `json:"run_id"`
	}
	_ = json.Unmarshal([]byte(body), &posted)
	runID := uuid.MustParse(posted.RunID)
	for i := 0; ; i++ {
		rr, err := a.Runs.Get(ctx, acme, runID)
		if err == nil && runs.Terminal(rr.Status) {
			break
		}
		if i > 200 {
			t.Fatal("the run does not end")
		}
		time.Sleep(50 * time.Millisecond)
	}

	whoOf := func(email string) app.RunWho {
		u, err := a.Users.ByEmail(ctx, email)
		if err != nil {
			t.Fatal(err)
		}
		role, err := a.Spaces.Role(ctx, acme, u.ID())
		if err != nil {
			t.Fatal(err)
		}
		return app.RunWho{SpaceID: acme, BotID: chief, RunID: uuid.New(), User: u, Role: role}
	}
	check := func(label string, c *client, who app.RunWho) {
		for what, route := range getRoutes {
			path := "/api/v1/spaces/" + r.acme + strings.ReplaceAll(route, "{run}", runID.String())
			code, _, _ := c.do("GET", path, nil, "")
			in := app.GetArgs{What: what}
			if what == "run" {
				in.ID = runID.String()
			}
			_, _, err := a.SelfGet(ctx, who, in)
			if (code == 200) != (err == nil) {
				t.Errorf("%s %s: route %d, fettle_get error %v", label, what, code, err)
			}
		}
		_, _, err := a.SelfGet(ctx, who, app.GetArgs{What: "logs"})
		if who.User.IsAdmin != (err == nil) {
			t.Errorf("%s logs: admin %v, error %v", label, who.User.IsAdmin, err)
		}
	}
	member := whoOf("member@acme.test")
	if member.Role != spaces.RoleMember {
		t.Fatalf("role %s", member.Role)
	}
	check("member", r.member, member)
	owner := whoOf("owner@acme.test")
	check("admin owner", r.owner, owner)
	text, _, err := a.SelfGet(ctx, owner, app.GetArgs{What: "settings"})
	if err != nil || !strings.Contains(text, `"server"`) {
		t.Fatalf("an admin gets no server settings: %v", err)
	}
	if _, err := a.DB.Engine.Exec(ctx, "UPDATE users SET is_admin = $1", false); err != nil {
		t.Fatal(err)
	}
	owner = whoOf("owner@acme.test")
	check("owner", r.owner, owner)
	text, _, err = a.SelfGet(ctx, owner, app.GetArgs{What: "settings"})
	if err != nil || strings.Contains(text, `"server"`) {
		t.Fatalf("an owner who is not an admin gets server settings: %v", err)
	}

	// Work that no person started reads only the bot's own things.
	none := app.RunWho{SpaceID: acme, BotID: chief, RunID: uuid.New()}
	for _, what := range []string{"bots", "routines", "skills", "runs"} {
		if _, _, err := a.SelfGet(ctx, none, app.GetArgs{What: what}); err != nil {
			t.Errorf("no person %s: %v", what, err)
		}
	}
	if _, _, err := a.SelfGet(ctx, none, app.GetArgs{What: "run", ID: runID.String()}); err != nil {
		t.Errorf("no person, own run: %v", err)
	}
	if _, _, err := a.SelfGet(ctx, none, app.GetArgs{What: "settings"}); err == nil || !strings.Contains(err.Error(), "only your own") {
		t.Errorf("no person settings: %v", err)
	}
	if _, err := a.SelfTest(ctx, none, app.TestArgs{Target: "web_search"}); err == nil {
		t.Error("work with no person runs a test")
	}

	// A bot of another zone reads the run without the data of its events (SI-04).
	z, err := a.Zones.Create(ctx, audit.System, acme, zones.Input{Name: "other-zone", Network: "open", AllowHosts: []string{}, Size: "small", IdleMinutes: 10})
	if err != nil {
		t.Fatal(err)
	}
	zid := z.ID()
	other, err := a.Bots.Create(ctx, audit.System, acme, bots.Input{Name: "Outsider", Job: "Test", Instructions: "Test.", ZoneID: &zid})
	if err != nil {
		t.Fatal(err)
	}
	ow := owner
	ow.BotID = other.ID()
	text, untrusted, err := a.SelfGet(ctx, ow, app.GetArgs{What: "run", ID: runID.String()})
	if err != nil || strings.Contains(text, `"data"`) || untrusted || !strings.Contains(text, "another zone") {
		t.Fatalf("a bot of another zone reads event data: %v %v\n%.600s", err, untrusted, text)
	}
	text, untrusted, err = a.SelfGet(ctx, owner, app.GetArgs{What: "run", ID: runID.String()})
	if err != nil || !strings.Contains(text, `"data"`) || !untrusted {
		t.Fatalf("the bot of the run reads no event data: %v %v\n%.600s", err, untrusted, text)
	}
	var re *app.RouteError
	if _, _, err := a.SelfGet(ctx, member, app.GetArgs{What: "vault"}); !errors.As(err, &re) || re.Status != 403 {
		t.Fatalf("member vault: %v", err)
	}
}

func TestSelfInspectToolClasses(t *testing.T) {
	e := apptest.Start(t, "sqlite")
	reg := e.App.Agent.Tools
	get, ok1 := reg.Get("fettle_get")
	test, ok2 := reg.Get("fettle_test")
	if !ok1 || !ok2 || get.Class != envelopes.ClassRead || test.Class != envelopes.ClassWriteLocal || !test.NoSubagent {
		t.Fatalf("fettle_get %v %s, fettle_test %v %s %v", ok1, get.Class, ok2, test.Class, test.NoSubagent)
	}
	for _, tl := range reg.For(envelopes.AllClasses, true) {
		if tl.Name == "fettle_test" {
			t.Fatal("a sub-agent gets fettle_test")
		}
	}
}
