package app_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/alternayte/fettle/internal/apptest"
	fakemcp "github.com/alternayte/fettle/internal/fakes/mcp"
	fakemodel "github.com/alternayte/fettle/internal/fakes/model"
	fakeoauth "github.com/alternayte/fettle/internal/fakes/oauth"
)

func TestSecretCardSavesAKeyThatNoModelSees(t *testing.T) {
	e := apptest.Start(t, "sqlite")
	e.SetupModel("openai-chat", "", 128000)
	chief := e.Chief()
	ctx := context.Background()
	space := uuid.MustParse(e.Space)
	const key = "sk-fake-second-key-553311"

	// A model provider: the card asks for the key, and the run gets only the name.
	e.Fake.AddScript(fakemodel.Script{Name: "secret", Match: fakemodel.Match{User: "Add my second key"}, Steps: []fakemodel.Step{
		toolStep("request_secret", map[string]any{"purpose": "model_provider", "name": "second fake", "api_type": "openai-chat", "base_url": e.FakeURL + "/v1", "model": "fake/large", "reason": "You asked for a second provider."}),
		{Text: "Saved."},
	}})
	run, _ := e.Post(chief.ChatID, "Add my second key")
	e.WaitRun(run, "waiting")
	card := lastCard(t, e, chief.ChatID, "secret")
	if d := cardData(card); d["fields"] != "key" || d["purpose"] != "model_provider" || card["hard_ask"] != true {
		t.Fatalf("card %v", card)
	}
	cardID := card["id"].(string)
	// The answer route does not take the secret.
	if code, _ := e.Do("POST", e.SP("/cards/%s/answer", cardID), map[string]any{"action": "answer", "value": key}, nil); code != 422 {
		t.Fatalf("the answer route took a secret: %d", code)
	}
	// A member cannot save it.
	if _, err := e.App.DB.Engine.Exec(ctx, "UPDATE space_members SET role = $1", "member"); err != nil {
		t.Fatal(err)
	}
	if code, _ := e.Do("POST", e.SP("/cards/%s/secret", cardID), map[string]any{"values": map[string]string{"key": key}}, nil); code != 403 {
		t.Fatalf("a member saves a secret card: %d", code)
	}
	if _, err := e.App.DB.Engine.Exec(ctx, "UPDATE space_members SET role = $1", "owner"); err != nil {
		t.Fatal(err)
	}
	e.MustDo("POST", e.SP("/cards/%s/secret", cardID), map[string]any{"values": map[string]string{"key": key}}, nil)
	r := e.WaitRun(run, "done")
	if res := toolResults(t, r)["request_secret"]; !strings.Contains(res, "second fake") || !strings.Contains(res, "test passed") {
		t.Fatalf("result %q", res)
	}
	ps, _ := e.App.Models.List(ctx, space)
	if len(ps) != 2 {
		t.Fatalf("%d providers", len(ps))
	}
	// The key is in no message, card, run event, audit entry, log record or model request.
	var all strings.Builder
	for _, m := range e.Messages(chief.ChatID) {
		b, _ := json.Marshal(m)
		all.Write(b)
	}
	rows, err := e.App.DB.Engine.Query(ctx, "SELECT data FROM run_events")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var d string
		_ = rows.Scan(&d)
		all.WriteString(d)
	}
	rows.Close()
	rows, err = e.App.DB.Engine.Query(ctx, "SELECT details FROM audit_log")
	if err == nil {
		for rows.Next() {
			var d string
			_ = rows.Scan(&d)
			all.WriteString(d)
		}
		rows.Close()
	}
	all.WriteString(strings.Join(e.App.Logs.Last(2000, ""), "\n"))
	for _, rq := range e.Fake.Requests() {
		b, _ := json.Marshal(rq)
		all.Write(b)
	}
	if strings.Contains(all.String(), key) {
		t.Fatal("the key is outside the vault")
	}

	// A wrong key: the test fails, nothing stays, and the card stays open for a new try.
	as := fakeoauth.New()
	asrv := httptest.NewServer(as)
	t.Cleanup(asrv.Close)
	as.URL = asrv.URL
	hmail := startFakeMail(t, nil, "acme-mail-key-9901")
	var hc struct{ ID string }
	e.MustDo("POST", e.SP("/connectors"), map[string]any{"name": "teammail", "url": hmail.URL + "/mcp", "auth": "header", "header_name": "X-Api-Key"}, &hc)
	e.Fake.AddScript(fakemodel.Script{Name: "mailkey", Match: fakemodel.Match{User: "Connect team mail"}, Steps: []fakemodel.Step{
		toolStep("request_secret", map[string]any{"purpose": "connector_account", "connector": "teammail", "account": "work"}),
		{Text: "Connected."},
	}})
	run, _ = e.Post(chief.ChatID, "Connect team mail")
	e.WaitRun(run, "waiting")
	mc := lastCard(t, e, chief.ChatID, "secret")["id"].(string)
	if code, body := e.Do("POST", e.SP("/cards/%s/secret", mc), map[string]any{"values": map[string]string{"key": "acme-wrong-key-0000"}}, nil); code != 422 || strings.Contains(body, "acme-wrong-key-0000") {
		t.Fatalf("a wrong key = %d %s", code, body)
	}
	accounts := func() int {
		var n int
		_ = e.App.DB.Engine.QueryRow(ctx, "SELECT COUNT(*) FROM connector_accounts WHERE connector_id = $1", uuid.MustParse(hc.ID)).Scan(&n)
		return n
	}
	if accounts() != 0 {
		t.Fatal("the account of a wrong key stays")
	}
	if c := lastCard(t, e, chief.ChatID, "secret"); c["status"] != "pending" || cardData(c)["error"] == "" {
		t.Fatalf("the card after a wrong key: %v", c)
	}
	e.MustDo("POST", e.SP("/cards/%s/secret", mc), map[string]any{"values": map[string]string{"key": "acme-mail-key-9901"}}, nil)
	e.WaitRun(run, "done")
	if accounts() != 1 {
		t.Fatal("the account of a good key is not there")
	}

	// A bot that is not primary asks only for a vault item; the item has no grant.
	var helper struct {
		ID     string `json:"id"`
		ChatID string `json:"chat_id"`
	}
	e.MustDo("POST", e.SP("/bots"), map[string]any{"name": "Helper", "job": "Help", "instructions": "Help."}, &helper)
	e.Fake.AddScript(fakemodel.Script{Name: "helper-secret", Match: fakemodel.Match{User: "Helper secret probe"}, Steps: []fakemodel.Step{
		toolStep("request_secret", map[string]any{"purpose": "web_search", "kind": "tavily"}),
		toolStep("request_secret", map[string]any{"purpose": "vault_item", "name": "acme-shop", "item_kind": "login", "site": "shop.acme.test", "username": "owner"}),
		{Text: "Saved."},
	}})
	run, _ = e.Post(helper.ChatID, "Helper secret probe")
	r = e.WaitRun(run, "waiting")
	if !strings.Contains(toolResults(t, r)["request_secret"], "only the primary bot") {
		t.Fatalf("a helper asks for a web search key: %s", toolResults(t, r)["request_secret"])
	}
	vc := lastCard(t, e, helper.ChatID, "secret")
	if cardData(vc)["fields"] != "password" {
		t.Fatalf("vault card %v", vc)
	}
	e.MustDo("POST", e.SP("/cards/%s/secret", vc["id"]), map[string]any{"values": map[string]string{"password": "acme-shop-pass-7"}}, nil)
	e.WaitRun(run, "done")
	items, _ := e.App.Vault.List(ctx, space)
	var itemID uuid.UUID
	for _, it := range items {
		if it.Name == "acme-shop" {
			itemID = it.ID()
		}
	}
	zs, _ := e.App.Zones.List(ctx, space)
	for _, z := range zs {
		if has, _ := e.App.Zones.HasGrant(ctx, z.ID(), "vault_item", itemID); has {
			t.Fatal("a vault item from a card has a grant")
		}
	}

	// Decline closes the card, and the bot hears it.
	e.Fake.AddScript(fakemodel.Script{Name: "decline", Match: fakemodel.Match{User: "Add a search key"}, Steps: []fakemodel.Step{
		toolStep("request_secret", map[string]any{"purpose": "web_search", "kind": "tavily"}),
		{Text: "Fine."},
	}})
	run, _ = e.Post(chief.ChatID, "Add a search key")
	e.WaitRun(run, "waiting")
	e.MustDo("POST", e.SP("/cards/%s/answer", lastCard(t, e, chief.ChatID, "secret")["id"]), map[string]any{"action": "decline"}, nil)
	if res := toolResults(t, e.WaitRun(run, "done"))["request_secret"]; !strings.Contains(res, "declined") {
		t.Fatalf("decline result %q", res)
	}

	// An OAuth connector: the card signs in, and the sign-in closes the card.
	mail := startFakeMail(t, as, "")
	var oc struct{ ID string }
	e.MustDo("POST", e.SP("/connectors"), map[string]any{"name": "fakemail", "url": mail.URL + "/mcp", "auth": "oauth"}, &oc)
	e.Fake.AddScript(fakemodel.Script{Name: "oauth", Match: fakemodel.Match{User: "Connect my mail"}, Steps: []fakemodel.Step{
		toolStep("request_secret", map[string]any{"purpose": "connector_account", "connector": "fakemail", "account": "work"}),
		{Text: "Connected."},
	}})
	run, _ = e.Post(chief.ChatID, "Connect my mail")
	e.WaitRun(run, "waiting")
	oCard := lastCard(t, e, chief.ChatID, "secret")
	if cardData(oCard)["oauth"] != "true" {
		t.Fatalf("oauth card %v", oCard)
	}
	var start struct {
		URL string `json:"url"`
	}
	e.MustDo("POST", e.SP("/connectors/%s/authorize", oc.ID), map[string]any{"label": "work"}, &start)
	resp, err := http.Get(start.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if res := toolResults(t, e.WaitRun(run, "done"))["request_secret"]; !strings.Contains(res, "signed in") {
		t.Fatalf("oauth result %q", res)
	}
}

// startFakeMail runs fakemail behind OAuth or a header key.
func startFakeMail(t *testing.T, as *fakeoauth.Server, key string) *fakemcp.Mail {
	t.Helper()
	m := &fakemcp.Mail{OAuth: as, HeaderKey: key}
	srv := httptest.NewServer(m.Handler())
	t.Cleanup(srv.Close)
	m.URL = srv.URL
	return m
}
