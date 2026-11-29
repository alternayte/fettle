package app_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/alternayte/fettle/internal/apptest"
	"github.com/alternayte/fettle/internal/audit"
	fakemodel "github.com/alternayte/fettle/internal/fakes/model"
)

func TestBotProposesASkillWithAPatchCard(t *testing.T) {
	e := apptest.Start(t, "sqlite")
	e.SetupModel("openai-chat", "", 128000)
	chief := e.Chief()
	ctx := context.Background()
	space := uuid.MustParse(e.Space)
	chiefID := uuid.MustParse(chief.ID)

	// A new skill: the card shows its full text, and the run does not wait.
	e.Fake.AddScript(fakemodel.Script{Name: "save", Match: fakemodel.Match{User: "Save how you did this as a skill"}, Steps: []fakemodel.Step{
		toolStep("propose_skill", map[string]any{"name": "desk-compare", "description": "Compare desks from three shops.", "body": "1. Open each shop.\n2. Make a table.", "assign": true, "reason": "You asked to save it."}),
		{Text: "I proposed it."},
	}})
	run, _ := e.Post(chief.ChatID, "Save how you did this as a skill")
	r := e.WaitRun(run, "done")
	if res := toolResults(t, r)["propose_skill"]; !strings.Contains(res, "New skill: desk-compare") {
		t.Fatalf("result %q", res)
	}
	card := lastCard(t, e, chief.ChatID, "patch")
	if d := cardData(card); !strings.Contains(d["diff"], "+1. Open each shop.") || card["hard_ask"] != true {
		t.Fatalf("card %v", card)
	}
	// A member cannot apply it.
	if _, err := e.App.DB.Engine.Exec(ctx, "UPDATE space_members SET role = $1", "member"); err != nil {
		t.Fatal(err)
	}
	if code, _ := e.Do("POST", e.SP("/cards/%s/answer", card["id"]), map[string]any{"action": "apply"}, nil); code != 403 {
		t.Fatalf("a member applies a skill card: %d", code)
	}
	if _, err := e.App.DB.Engine.Exec(ctx, "UPDATE space_members SET role = $1", "owner"); err != nil {
		t.Fatal(err)
	}
	e.MustDo("POST", e.SP("/cards/%s/answer", card["id"]), map[string]any{"action": "apply"}, nil)
	sk, err := e.App.Skills.ByName(ctx, space, "desk-compare")
	if err != nil || sk.CurrentVersion != 1 {
		t.Fatalf("skill %v %v", sk, err)
	}
	mine, _ := e.App.Skills.ForBot(ctx, space, chiefID)
	has := false
	for _, s := range mine {
		has = has || s.Name == "desk-compare"
	}
	if !has {
		t.Fatal("the new skill is not given to the bot")
	}

	// A new version shows the diff; Apply makes version 2, and version 1 stays.
	e.Fake.AddScript(fakemodel.Script{Name: "change", Match: fakemodel.Match{User: "Next time check the totals first"}, Steps: []fakemodel.Step{
		toolStep("propose_skill", map[string]any{"name": "desk-compare", "description": "Compare desks from three shops.", "body": "1. Check the totals.\n2. Open each shop.\n3. Make a table."}),
		{Text: "Proposed."},
	}})
	run, _ = e.Post(chief.ChatID, "Next time check the totals first")
	e.WaitRun(run, "done")
	card = lastCard(t, e, chief.ChatID, "patch")
	if d := cardData(card); !strings.Contains(d["diff"], "+1. Check the totals.") || !strings.Contains(d["diff"], "-1. Open each shop.") {
		t.Fatalf("version card %v", card)
	}
	if !strings.Contains(card["detail"].(string), "No evals ran") {
		t.Fatalf("detail %v", card["detail"])
	}
	e.MustDo("POST", e.SP("/cards/%s/answer", card["id"]), map[string]any{"action": "apply"}, nil)
	sk, _ = e.App.Skills.ByName(ctx, space, "desk-compare")
	vs, _ := e.App.Skills.Versions(ctx, sk.ID())
	if sk.CurrentVersion != 2 || len(vs) != 2 {
		t.Fatalf("version %d, %d versions", sk.CurrentVersion, len(vs))
	}

	// Make current on version 1 saves version 3 with the files of version 1.
	e.MustDo("POST", e.SP("/skills/%s/versions/1/restore", sk.ID()), nil, nil)
	sk, _ = e.App.Skills.ByName(ctx, space, "desk-compare")
	v3, _ := e.App.Skills.Version(ctx, sk, sk.CurrentVersion)
	f3, _ := e.App.Skills.Files(ctx, sk, v3)
	if sk.CurrentVersion != 3 || strings.Contains(string(f3["SKILL.md"]), "Check the totals") {
		t.Fatalf("after make current: version %d\n%s", sk.CurrentVersion, f3["SKILL.md"])
	}

	// Apply after a newer version saves nothing; Decline records a steering signal.
	e.Fake.AddScript(fakemodel.Script{Name: "stale", Match: fakemodel.Match{User: "Add a step about prices"}, Steps: []fakemodel.Step{
		toolStep("propose_skill", map[string]any{"name": "desk-compare", "description": "Compare desks from three shops.", "body": "1. Open each shop.\n2. Note the prices.\n3. Make a table."}),
		toolStep("propose_skill", map[string]any{"name": "desk-compare", "description": "Compare desks from three shops.", "body": "1. Open each shop.\n2. Make a short table."}),
		{Text: "Proposed."},
	}})
	run, _ = e.Post(chief.ChatID, "Add a step about prices")
	e.WaitRun(run, "done")
	cards := cardsOf(e, chief.ChatID, "patch")
	stale, other := cards[len(cards)-2], cards[len(cards)-1]
	e.MustDo("POST", e.SP("/cards/%s/answer", other["id"]), map[string]any{"action": "apply"}, nil)
	if code, body := e.Do("POST", e.SP("/cards/%s/answer", stale["id"]), map[string]any{"action": "apply"}, nil); code/100 == 2 || !strings.Contains(body, "changed after the card") {
		t.Fatalf("a stale apply = %d %s", code, body)
	}
	var signals int
	_ = e.App.DB.Engine.QueryRow(ctx, "SELECT COUNT(*) FROM steering_signals WHERE type = 'card_declined'").Scan(&signals)
	e.MustDo("POST", e.SP("/cards/%s/answer", stale["id"]), map[string]any{"action": "decline", "value": "Too long."}, nil)
	var after int
	_ = e.App.DB.Engine.QueryRow(ctx, "SELECT COUNT(*) FROM steering_signals WHERE type = 'card_declined'").Scan(&after)
	if after != signals+1 {
		t.Fatalf("declined signals %d → %d", signals, after)
	}

	// Limits, Skael skills, and a bot that is not primary.
	big := strings.Repeat("a", 17<<10)
	e.Fake.AddScript(fakemodel.Script{Name: "limits", Match: fakemodel.Match{User: "Limits probe"}, Steps: []fakemodel.Step{
		toolStep("propose_skill", map[string]any{"name": "big", "description": "Big.", "body": big}),
		toolStep("propose_skill", map[string]any{"name": "bin", "description": "Bin.", "body": "x", "files": []map[string]any{{"path": "a.bin", "content": "\x00\x01"}}}),
		{Text: "Done."},
	}})
	run, _ = e.Post(chief.ChatID, "Limits probe")
	r = e.WaitRun(run, "done")
	var errs []string
	for _, ev := range r.Events {
		if strings.Contains(string(ev.Data), `"propose_skill"`) && ev.Type == "tool_call" {
			errs = append(errs, string(ev.Data))
		}
	}
	// The call with the big body is stored as a payload, so only the card shows that it failed.
	if len(errs) == 0 || !strings.Contains(errs[len(errs)-1], "not text") {
		t.Fatalf("limit errors %v", errs)
	}
	for _, c := range cardsOf(e, chief.ChatID, "patch") {
		if strings.Contains(c["title"].(string), "big") || strings.Contains(c["title"].(string), "bin") {
			t.Fatalf("a proposal over the limits has a card: %v", c["title"])
		}
	}
	if _, err := e.App.DB.Engine.Exec(ctx, "UPDATE skills SET source = $1 WHERE name = $2", "skael", "desk-compare"); err != nil {
		t.Fatal(err)
	}
	var helper struct {
		ID     string `json:"id"`
		ChatID string `json:"chat_id"`
	}
	e.MustDo("POST", e.SP("/bots"), map[string]any{"name": "Helper", "job": "Help", "instructions": "Help."}, &helper)
	if _, _, err := e.App.Skills.StoreMD(ctx, audit.System, space, "---\nname: chief-only\ndescription: Only for Chief.\n---\n\nSteps.\n"); err != nil {
		t.Fatal(err)
	}
	e.Fake.AddScript(fakemodel.Script{Name: "helper-skill", Match: fakemodel.Match{User: "Helper skill probe"}, Steps: []fakemodel.Step{
		toolStep("propose_skill", map[string]any{"name": "chief-only", "description": "Only for Chief.", "body": "Other steps."}),
		toolStep("propose_skill", map[string]any{"name": "desk-compare", "description": "x", "body": "y"}),
		{Text: "Done."},
	}})
	run, _ = e.Post(helper.ChatID, "Helper skill probe")
	r = e.WaitRun(run, "done")
	errs = nil
	for _, ev := range r.Events {
		if strings.Contains(string(ev.Data), `"propose_skill"`) && ev.Type == "tool_call" {
			errs = append(errs, string(ev.Data))
		}
	}
	if len(errs) != 2 || !strings.Contains(errs[0], "only the primary bot") || !strings.Contains(errs[1], "Skael") {
		t.Fatalf("helper errors %v", errs)
	}
}
