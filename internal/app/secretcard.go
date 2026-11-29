package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"

	"github.com/alternayte/fettle/internal/agent"
	"github.com/alternayte/fettle/internal/audit"
	"github.com/alternayte/fettle/internal/auth"
	"github.com/alternayte/fettle/internal/chats"
	"github.com/alternayte/fettle/internal/connectors"
	"github.com/alternayte/fettle/internal/envelopes"
	"github.com/alternayte/fettle/internal/models"
	"github.com/alternayte/fettle/internal/web"
)

// The secret card (docs/specs/secret-card.md): a bot asks for a key with a card, the person
// types it into the card, and the value goes from the browser to the vault. The run gets
// only the name of what was saved.

// secretArgs are the arguments of request_secret: the purpose and the plain fields.
type secretArgs struct {
	Purpose string `json:"purpose"`
	Reason  string `json:"reason,omitempty"`
	// model_provider
	Preset  string `json:"preset,omitempty"`
	Name    string `json:"name,omitempty"`
	APIType string `json:"api_type,omitempty"`
	BaseURL string `json:"base_url,omitempty"`
	Model   string `json:"model,omitempty"`
	// web_search
	Kind string `json:"kind,omitempty"`
	// connector_account
	Connector  string `json:"connector,omitempty"`
	Account    string `json:"account,omitempty"`
	URL        string `json:"url,omitempty"`
	HeaderName string `json:"header_name,omitempty"`
	// vault_item
	ItemKind string `json:"item_kind,omitempty"`
	Site     string `json:"site,omitempty"`
	Username string `json:"username,omitempty"`
}

const secretSchema = `{"type":"object","properties":{
"purpose":{"type":"string","enum":["model_provider","web_search","connector_account","vault_item"]},
"reason":{"type":"string","maxLength":300,"description":"Why the work needs it, in one sentence, for the card."},
"preset":{"type":"string","description":"model_provider: a preset ID, for example openrouter, openai or anthropic."},
"name":{"type":"string","maxLength":80,"description":"model_provider or vault_item: the name."},
"api_type":{"type":"string","enum":["openai-chat","openai-responses","anthropic-messages"]},
"base_url":{"type":"string","maxLength":500},
"model":{"type":"string","maxLength":200,"description":"model_provider: the model that the test uses."},
"kind":{"type":"string","enum":["tavily","exa","searxng","brave"],"description":"web_search: the provider."},
"connector":{"type":"string","maxLength":80,"description":"connector_account: the connector name; a new one needs url and header_name."},
"account":{"type":"string","maxLength":80,"description":"connector_account: a name for the account."},
"url":{"type":"string","maxLength":500},
"header_name":{"type":"string","maxLength":100},
"item_kind":{"type":"string","enum":["secret","login","totp"],"description":"vault_item: the kind."},
"site":{"type":"string","maxLength":300},
"username":{"type":"string","maxLength":200}},
"required":["purpose"],"additionalProperties":false}`

// secretPlan is what a secret card stores: the plain fields, the name of the thing, and
// the secret fields that the card asks for.
type secretPlan struct {
	Purpose string            `json:"purpose"`
	Args    secretArgs        `json:"args"`
	Fields  []string          `json:"fields"`
	Label   string            `json:"label"`
	Extra   map[string]string `json:"extra,omitempty"`
}

func (a *App) prepareSecret(ctx context.Context, env *agent.ToolEnv, raw json.RawMessage) (chats.Card, error) {
	var in secretArgs
	if err := json.Unmarshal(raw, &in); err != nil {
		return chats.Card{}, fmt.Errorf("the args do not match the schema: %w", err)
	}
	if who := a.runWho(ctx, env); who.User == nil {
		return chats.Card{}, errors.New("no person started this work, so you cannot ask for a secret; tell the person what to add on the Settings page")
	}
	if in.Purpose != "vault_item" {
		b, err := a.Bots.Get(ctx, env.SpaceID, env.BotID)
		if err != nil {
			return chats.Card{}, err
		}
		if !b.IsPrimary {
			return chats.Card{}, errors.New("only the primary bot can ask for a model, a web search or a connector key; you can ask for a vault_item")
		}
	}
	plan := secretPlan{Purpose: in.Purpose, Args: in, Extra: map[string]string{}}
	rows := map[string]string{}
	var title string
	switch in.Purpose {
	case "model_provider":
		if in.Preset != "" {
			pr, ok := models.PresetByID(in.Preset)
			if !ok {
				var ids []string
				for _, p := range models.Presets {
					ids = append(ids, p.ID)
				}
				return chats.Card{}, fmt.Errorf("the preset %q is not known; use one of %s", in.Preset, strings.Join(ids, ", "))
			}
			if in.Name == "" {
				plan.Args.Name = pr.Name
			}
			if in.Model == "" {
				plan.Args.Model = pr.DefaultModel
			}
			rows["preset"] = pr.Name
		} else if in.APIType == "" || in.BaseURL == "" {
			return chats.Card{}, errors.New("give a preset, or api_type and base_url")
		}
		if strings.TrimSpace(plan.Args.Name) == "" {
			return chats.Card{}, errors.New("give the name of the provider")
		}
		if ps, err := a.Models.List(ctx, env.SpaceID); err == nil {
			for _, p := range ps {
				if strings.EqualFold(p.Name, plan.Args.Name) {
					return chats.Card{}, fmt.Errorf("a model provider named %s exists", p.Name)
				}
			}
		}
		rows["name"] = plan.Args.Name
		if in.BaseURL != "" {
			rows["base URL"] = in.BaseURL
		}
		if plan.Args.Model != "" {
			rows["test model"] = plan.Args.Model
		}
		plan.Fields, plan.Label, title = []string{"key"}, plan.Args.Name, "Add a model key: "+plan.Args.Name
	case "web_search":
		if !slices.Contains(web.Kinds, in.Kind) {
			return chats.Card{}, fmt.Errorf("kind must be one of %s", strings.Join(web.Kinds, ", "))
		}
		rows["provider"] = in.Kind
		plan.Fields, plan.Label, title = []string{"key"}, in.Kind, "Add a web search key: "+in.Kind
	case "connector_account":
		if strings.TrimSpace(in.Connector) == "" {
			return chats.Card{}, errors.New("give the connector")
		}
		if strings.TrimSpace(in.Account) == "" {
			plan.Args.Account = "main"
		}
		c := &chg{a: a, ctx: ctx, spaceID: env.SpaceID, botID: env.BotID}
		cn, err := c.connectorRef(in.Connector)
		switch {
		case err == nil && cn.Auth == "oauth":
			plan.Extra["connector_id"], plan.Extra["oauth"] = cn.ID().String(), "true"
			title = "Sign in to " + cn.Name
		case err == nil && cn.Kind == "mcp_stdio":
			plan.Extra["connector_id"] = cn.ID().String()
			for _, v := range cn.Variables {
				if v.Secret {
					plan.Fields = append(plan.Fields, v.Name)
				}
			}
			if len(plan.Fields) == 0 {
				return chats.Card{}, fmt.Errorf("the connector %s reads no secret variable", cn.Name)
			}
			title = "Add the secrets of " + cn.Name
		case err == nil && cn.Auth == "header":
			plan.Extra["connector_id"] = cn.ID().String()
			plan.Fields, title = []string{"key"}, "Add a key for "+cn.Name
		case err == nil:
			return chats.Card{}, fmt.Errorf("the connector %s needs no secret", cn.Name)
		default:
			if in.URL == "" || in.HeaderName == "" {
				return chats.Card{}, fmt.Errorf("no connector is named %q; for a new one give url and header_name", in.Connector)
			}
			plan.Fields, title = []string{"key"}, "Add the connector "+in.Connector
			rows["url"], rows["header"] = in.URL, in.HeaderName
		}
		rows["connector"], rows["account"] = in.Connector, plan.Args.Account
		plan.Label = in.Connector + " / " + plan.Args.Account
	case "vault_item":
		if strings.TrimSpace(in.Name) == "" {
			return chats.Card{}, errors.New("give the name of the vault item")
		}
		kind := in.ItemKind
		if kind == "" {
			kind = "secret"
		}
		plan.Args.ItemKind = kind
		if items, err := a.Vault.List(ctx, env.SpaceID); err == nil {
			for _, it := range items {
				if strings.EqualFold(it.Name, in.Name) {
					return chats.Card{}, fmt.Errorf("a vault item named %s exists", it.Name)
				}
			}
		}
		rows["name"], rows["kind"] = in.Name, kind
		if in.Site != "" {
			rows["site"] = in.Site
		}
		if in.Username != "" {
			rows["user name"] = in.Username
		}
		field := map[string]string{"secret": "value", "login": "password", "totp": "seed"}[kind]
		plan.Fields, plan.Label, title = []string{field}, in.Name, "Add to the vault: "+in.Name
	default:
		return chats.Card{}, errors.New("purpose must be model_provider, web_search, connector_account or vault_item")
	}
	detail := "Type the secret here. It goes to the vault, and the bot never sees it."
	if plan.Extra["oauth"] == "true" {
		detail = "Sign in on the page that opens. The bot never sees your password or token."
	}
	if r := strings.TrimSpace(in.Reason); r != "" {
		detail = "Why: " + r + "\n" + detail
	}
	detail += "\nAn owner of this space must save this."
	b, _ := json.Marshal(plan)
	data := map[string]string{"purpose": in.Purpose, "plan": string(b), "fields": strings.Join(plan.Fields, ","), "allow": "owner"}
	for k, v := range plan.Extra {
		data[k] = v
	}
	return chats.Card{Title: title, Detail: detail, Preview: rows, Data: data}, nil
}

// secretSave is one save of a secret card.
type secretSave struct {
	a    *App
	ctx  context.Context
	p    *auth.Principal
	sp   string
	plan secretPlan
	vals map[string]string
}

func (s *secretSave) call(method, path string, body any) (json.RawMessage, error) {
	return s.a.callAPI(s.ctx, s.p, method, s.sp+path, nil, body)
}

// save creates the thing of a plan with the route of its Settings page, tests it, and
// removes it when the test fails. It returns the summary for the run.
func (s *secretSave) save() (string, error) {
	in := s.plan.Args
	switch s.plan.Purpose {
	case "model_provider":
		body := map[string]any{"name": in.Name, "key": s.vals["key"]}
		if in.Preset != "" {
			body["preset"] = in.Preset
		}
		if in.APIType != "" {
			body["api_type"] = in.APIType
		}
		if in.BaseURL != "" {
			body["base_url"] = in.BaseURL
		}
		raw, err := s.call(http.MethodPost, "/model-providers", body)
		if err != nil {
			return "", err
		}
		var v struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(raw, &v)
		id, _ := uuid.Parse(v.ID)
		c := &chg{a: s.a, ctx: s.ctx, spaceID: uuid.MustParse(strings.TrimPrefix(s.sp, "/spaces/"))}
		if err := c.providerTestPasses(s.p, id, in.Model); err != nil {
			_, _ = s.call(http.MethodDelete, "/model-providers/"+id.String(), nil)
			return "", errors.New(strings.Replace(err.Error(), "of the new model failed, so nothing changed", "failed, so Fettle did not keep the key", 1))
		}
		return "Saved the model provider " + in.Name + ". The test passed. Set it on a role with fettle_change model_role.set.", nil
	case "web_search":
		if _, err := s.call(http.MethodPut, "/web-search", map[string]string{"kind": in.Kind, "key": s.vals["key"]}); err != nil {
			return "", err
		}
		if _, err := s.call(http.MethodPost, "/web-search/test", map[string]string{}); err != nil {
			_, _ = s.call(http.MethodDelete, "/web-search", nil)
			return "", fmt.Errorf("the test search failed, so Fettle did not keep the key: %w", err)
		}
		return "Saved the web search provider " + in.Kind + ". The test passed.", nil
	case "connector_account":
		cid := s.plan.Extra["connector_id"]
		if cid == "" {
			raw, err := s.call(http.MethodPost, "/connectors", map[string]any{"name": in.Connector, "kind": "mcp_remote", "url": in.URL, "auth": "header", "header_name": in.HeaderName})
			if err != nil {
				return "", err
			}
			var v struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(raw, &v)
			cid = v.ID
		}
		body := map[string]any{"label": in.Account}
		if len(s.plan.Fields) == 1 && s.plan.Fields[0] == "key" {
			body["value"] = s.vals["key"]
		} else {
			env := map[string]string{}
			for _, f := range s.plan.Fields {
				env[f] = s.vals[f]
			}
			body["secret_env"] = env
		}
		raw, err := s.call(http.MethodPost, "/connectors/"+cid+"/accounts", body)
		if err != nil {
			if s.plan.Extra["connector_id"] == "" {
				_, _ = s.call(http.MethodDelete, "/connectors/"+cid, nil)
			}
			return "", err
		}
		var acc struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(raw, &acc)
		if _, err := s.call(http.MethodPost, "/connectors/"+cid+"/test", map[string]string{"account_id": acc.ID}); err != nil {
			if s.plan.Extra["connector_id"] == "" {
				_, _ = s.call(http.MethodDelete, "/connectors/"+cid, nil)
			} else if aid, perr := uuid.Parse(acc.ID); perr == nil {
				_ = s.a.Connectors.DeleteAccount(s.ctx, actorOf(s.p), uuid.MustParse(strings.TrimPrefix(s.sp, "/spaces/")), aid)
			}
			return "", fmt.Errorf("the test of the connector failed, so Fettle did not keep the secret: %w", err)
		}
		return "Saved the account " + in.Account + " of the connector " + in.Connector + ". The test passed. Give a zone access with fettle_change grant.add.", nil
	case "vault_item":
		body := map[string]any{"name": in.Name, "kind": in.ItemKind, "site": in.Site, "username": in.Username, "value": s.vals[s.plan.Fields[0]]}
		if _, err := s.call(http.MethodPost, "/vault", body); err != nil {
			return "", err
		}
		return "Saved the vault item " + in.Name + ". No zone can use it yet: ask for access with fettle_change grant.add.", nil
	}
	return "", errors.New("the card has no known purpose")
}

// registerSecretRoute adds the route that saves a secret card. When the save fails, the card
// stays open and shows the reason.
func (a *App) registerSecretRoute(api huma.API) {
	huma.Register(api, op("save-secret-card", http.MethodPost, "/spaces/{space}/cards/{card}/secret", "Save the secret of a secret card. The value goes to the vault; the run gets only the name of what was saved.", "chats"), func(ctx context.Context, in *struct {
		SpacePath
		Card string `path:"card"`
		Body struct {
			Values map[string]string `json:"values" maxProperties:"20" doc:"Write only. One value for each field that the card names."`
		}
	}) (*struct{ Body agent.MessageView }, error) {
		p, _, err := a.ctxSpace(ctx, in.Space, true)
		if err != nil {
			return nil, err
		}
		msg, err := a.Chats.FindCard(ctx, in.Space, in.Card)
		if err != nil || msg.Card == nil || msg.Card.Kind != "secret" {
			return nil, huma.Error404NotFound("no secret card has this ID")
		}
		if msg.Card.Status != "pending" {
			return nil, huma.Error409Conflict("this card is answered")
		}
		var plan secretPlan
		if err := json.Unmarshal([]byte(msg.Card.Data["plan"]), &plan); err != nil {
			return nil, huma.Error422UnprocessableEntity("the card is not valid")
		}
		if plan.Extra["oauth"] == "true" {
			return nil, huma.Error422UnprocessableEntity("this card signs in; use Sign in")
		}
		vals := map[string]string{}
		for _, f := range plan.Fields {
			v := in.Body.Values[f]
			if strings.TrimSpace(v) == "" {
				return nil, huma.Error422UnprocessableEntity("type a value for " + f)
			}
			vals[f] = v
			// The redactor knows the value at once, so that no error or log line holds it.
			a.Vault.Redactor.Register(in.Space, plan.Label+" "+f, v)
		}
		ss := &secretSave{a: a, ctx: ctx, p: p, sp: "/spaces/" + in.Space.String(), plan: plan, vals: vals}
		summary, err := ss.save()
		if err != nil {
			for _, v := range vals {
				a.Vault.Redactor.Forget(in.Space, v)
			}
			reason := a.redactFor(ctx, in.Space, err.Error())
			card := *msg.Card
			card.Data["error"] = reason
			if m, err := a.Chats.SetCard(ctx, msg.ID(), &card); err == nil {
				a.Chats.Publish(m.ChatID, "message", a.Agent.MessageView(ctx, m))
			}
			return nil, huma.Error422UnprocessableEntity(reason)
		}
		_ = a.Audit.Record(ctx, actorOf(p), &in.Space, "secret.save", "card:"+in.Card, map[string]string{"purpose": plan.Purpose, "name": plan.Label})
		out, err := a.Agent.AnswerCard(ctx, actorOf(p), in.Space, in.Card, "answer", summary)
		if err != nil {
			return nil, apiError(err)
		}
		return &struct{ Body agent.MessageView }{Body: a.Agent.MessageView(ctx, out)}, nil
	})
}

// resolveSignInCards closes the open secret cards that wait for a sign-in to a connector,
// after the OAuth sign-in of a new account of that connector.
func (a *App) resolveSignInCards(ctx context.Context, acc *connectors.ConnectorAccount) {
	// A sign-in card waits at most a few hours, so the newest card messages hold it.
	rows, err := a.DB.Engine.Query(ctx, `SELECT id, chat_id FROM messages WHERE space_id = $1 AND card IS NOT NULL ORDER BY sent_at DESC LIMIT 500`, acc.SpaceID)
	if err != nil {
		a.Log.Warn("find sign-in cards", "error", err)
		return
	}
	var ids [][2]uuid.UUID
	for rows.Next() {
		var id, chat uuid.UUID
		if rows.Scan(&id, &chat) == nil {
			ids = append(ids, [2]uuid.UUID{chat, id})
		}
	}
	rows.Close()
	for _, x := range ids {
		m, err := a.Chats.GetMessage(ctx, x[0], x[1])
		if err != nil || m.Card == nil || m.Card.Kind != "secret" || m.Card.Status != "pending" || m.Card.Data["connector_id"] != acc.ConnectorID.String() {
			continue
		}
		summary := "The person signed in. The connector has the account " + acc.Label + ". Give a zone access with fettle_change grant.add."
		if _, err := a.Agent.AnswerCard(ctx, audit.System, acc.SpaceID, m.Card.ID, "answer", summary); err != nil {
			a.Log.Warn("close a sign-in card", "card", m.Card.ID, "error", err)
		}
	}
}

// registerSecretTool adds request_secret.
func (a *App) registerSecretTool() {
	a.Agent.PrepareSecret = a.prepareSecret
	a.Agent.Tools.Add(agent.Tool{
		Name:        "request_secret",
		Description: "Ask the person for a key, a password, a token or a sign-in with a secret card: for a model provider, the web search, a connector account or a vault item. The person types it into the card; it goes to the vault, and you get only the name of what was saved. Never ask for a secret in a chat message.",
		Class:       envelopes.ClassAdmin,
		HardAsk:     true,
		NoSubagent:  true,
		Schema:      json.RawMessage(secretSchema),
		Run: func(context.Context, *agent.ToolEnv, json.RawMessage) (agent.ToolOutput, error) {
			return agent.ToolOutput{}, errors.New("request_secret runs in the loop")
		},
	})
}
