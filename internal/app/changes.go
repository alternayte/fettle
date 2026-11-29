package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/alternayte/fettle/internal/auth"
	"github.com/alternayte/fettle/internal/connectors"
	"github.com/alternayte/fettle/internal/learning"
	"github.com/alternayte/fettle/internal/models"
	"github.com/alternayte/fettle/internal/routines"
	"github.com/alternayte/fettle/internal/settings"
	"github.com/alternayte/fettle/internal/spaces"
	"github.com/alternayte/fettle/internal/web"
	"github.com/alternayte/fettle/internal/zones"
)

// The change kinds of fettle_change (docs/specs/settings-from-chat.md). Prepare reads the
// state now and gives the rows of the card; apply calls the API route of the change as the
// person who allowed the card, so the checks of the route hold for a bot.

// changeRow is one field of a change: its value now and its new value.
type changeRow struct {
	Field string `json:"field"`
	Now   string `json:"now"`
	New   string `json:"new"`
}

// chgPrep is a prepared change.
type chgPrep struct {
	rows []changeRow
	// diff shows a long text change, such as instructions.
	diff string
	// self is set when the change touches only the bot that asks.
	self bool
	// guarded is set when the change gives bots more reach or fewer checks.
	guarded bool
	// allow overrides the kind: owner or admin.
	allow string
	// apply makes the change as p and returns the body of the route.
	apply func(p *auth.Principal) (json.RawMessage, error)
	// undo returns the args of the change that puts the old values back. Nil: no undo.
	undo func(resp json.RawMessage) (json.RawMessage, error)
}

// chg is the context of one prepare.
type chg struct {
	a       *App
	ctx     context.Context
	spaceID uuid.UUID
	botID   uuid.UUID
}

func (c *chg) sp(format string, args ...any) string {
	return "/spaces/" + c.spaceID.String() + fmt.Sprintf(format, args...)
}

// call makes a route call as p.
func (c *chg) call(p *auth.Principal, method, path string, body any) (json.RawMessage, error) {
	return c.a.callAPI(c.ctx, p, method, path, nil, body)
}

// changeKind is one kind of fettle_change.
type changeKind struct {
	doc    string
	schema string
	allow  string
	undo   bool
	prep   func(c *chg, raw json.RawMessage) (*chgPrep, error)
}

var changeKinds map[string]changeKind

// show writes a value for a card row.
func show(v any) string {
	switch t := v.(type) {
	case nil:
		return "(none)"
	case string:
		if t == "" {
			return "(none)"
		}
		return t
	case []string:
		if len(t) == 0 {
			return "(none)"
		}
		return strings.Join(t, ", ")
	case bool:
		if t {
			return "on"
		}
		return "off"
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// row adds a row when the value changes.
func (p *chgPrep) row(field string, now, new any) {
	n, w := show(now), show(new)
	if n != w {
		p.rows = append(p.rows, changeRow{Field: field, Now: n, New: w})
	}
}

func argsOf[T any](raw json.RawMessage) (T, error) {
	var v T
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return v, fmt.Errorf("the args do not match the schema of this change: %w", err)
	}
	return v, nil
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// undoWith returns an undo that applies fixed args.
func undoWith(args any) func(json.RawMessage) (json.RawMessage, error) {
	return func(json.RawMessage) (json.RawMessage, error) { return mustJSON(args), nil }
}

// botRef resolves a bot name or ID; empty is the bot that asks.
func (c *chg) botRef(ref string) (uuid.UUID, string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		b, err := c.a.Bots.Get(c.ctx, c.spaceID, c.botID)
		if err != nil {
			return uuid.Nil, "", err
		}
		return b.ID(), b.Name, nil
	}
	if id, err := uuid.Parse(ref); err == nil {
		b, err := c.a.Bots.Get(c.ctx, c.spaceID, id)
		if err != nil {
			return uuid.Nil, "", fmt.Errorf("no bot has the ID %s", ref)
		}
		return b.ID(), b.Name, nil
	}
	b, err := c.a.Bots.ByName(c.ctx, c.spaceID, ref)
	if err != nil {
		return uuid.Nil, "", fmt.Errorf("no bot is named %q", ref)
	}
	return b.ID(), b.Name, nil
}

func (c *chg) zoneRef(ref string) (*zones.Zone, error) {
	ref = strings.TrimSpace(ref)
	if id, err := uuid.Parse(ref); err == nil {
		return c.a.Zones.Get(c.ctx, c.spaceID, id)
	}
	z, err := c.a.Zones.ByName(c.ctx, c.spaceID, ref)
	if err != nil {
		return nil, fmt.Errorf("no zone is named %q", ref)
	}
	return z, nil
}

func (c *chg) connectorRef(ref string) (*connectors.Connector, error) {
	ref = strings.TrimSpace(ref)
	cs, err := c.a.Connectors.List(c.ctx, c.spaceID)
	if err != nil {
		return nil, err
	}
	for _, x := range cs {
		if x.ID().String() == ref || strings.EqualFold(x.Name, ref) {
			return x, nil
		}
	}
	return nil, fmt.Errorf("no connector is named %q", ref)
}

func (c *chg) providerRef(ref string) (*models.ModelProvider, error) {
	ps, err := c.a.Models.List(c.ctx, c.spaceID)
	if err != nil {
		return nil, err
	}
	ref = strings.TrimSpace(ref)
	for _, p := range ps {
		if p.ID().String() == ref || strings.EqualFold(p.Name, ref) {
			return p, nil
		}
	}
	return nil, fmt.Errorf("no model provider is named %q", ref)
}

func (c *chg) routineRef(ref string) (*routines.Routine, error) {
	list, err := c.a.Routines.List(c.ctx, c.spaceID, nil)
	if err != nil {
		return nil, err
	}
	ref = strings.TrimSpace(ref)
	for _, r := range list {
		if r.ID().String() == ref || strings.EqualFold(r.Name, ref) {
			return r, nil
		}
	}
	return nil, fmt.Errorf("no routine is named %q", ref)
}

// providerTestPasses runs the provider test with a model and reports why it fails.
func (c *chg) providerTestPasses(p *auth.Principal, providerID uuid.UUID, model string) error {
	raw, err := c.call(p, http.MethodPost, c.sp("/model-providers/%s/test", providerID), map[string]string{"model": model})
	if err != nil {
		return fmt.Errorf("the test of the new model failed, so nothing changed: %w", err)
	}
	var v struct {
		Smoke struct {
			Checks []struct {
				Key    string `json:"key"`
				Pass   bool   `json:"pass"`
				Reason string `json:"reason"`
			} `json:"checks"`
		} `json:"smoke"`
	}
	_ = json.Unmarshal(raw, &v)
	for _, ch := range v.Smoke.Checks {
		if (ch.Key == "plain" || ch.Key == "tools") && !ch.Pass {
			return fmt.Errorf("the %s check of the new model failed, so nothing changed: %s", ch.Key, ch.Reason)
		}
	}
	return nil
}

// usesProvider reports whether the owner role of the asking bot uses a provider now.
func (c *chg) usesProvider(id uuid.UUID) bool {
	res, err := c.a.Models.Resolve(c.ctx, c.spaceID, &c.botID, models.RoleOwner)
	if err != nil {
		return false
	}
	for _, r := range res {
		if r.Target.ProviderID == id {
			return true
		}
	}
	return false
}

func init() {
	changeKinds = map[string]changeKind{
		"setting.set": {doc: "One space setting, or one server setting for an instance admin.", allow: "owner", undo: true,
			schema: `{"type":"object","properties":{"key":{"type":"string"},"value":{}},"required":["key","value"],"additionalProperties":false}`, prep: prepSetting},
		"approval.mode": {doc: "The approval mode: ask, auto or never.", allow: "owner", undo: true,
			schema: `{"type":"object","properties":{"mode":{"type":"string","enum":["ask","auto","never"]}},"required":["mode"],"additionalProperties":false}`, prep: prepApprovalMode},
		"rule.add": {doc: "One allow, ask or block rule for a tool, a connector, a site or a recipient.", allow: "owner", undo: true,
			schema: `{"type":"object","properties":{"tool":{"type":"string"},"connector":{"type":"string"},"site_pattern":{"type":"string"},"recipient_pattern":{"type":"string"},"effect":{"type":"string","enum":["allow","ask","block"]}},"required":["effect"],"additionalProperties":false}`, prep: prepRuleAdd},
		"rule.remove": {doc: "Remove one rule by its ID (from fettle_get policy).", allow: "owner", undo: true,
			schema: `{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"additionalProperties":false}`, prep: prepRuleRemove},
		"model_role.set": {doc: "The ordered targets of one role, for the space or for one bot (bot). Each target names a provider and a model.", allow: "owner", undo: true,
			schema: `{"type":"object","properties":{"role":{"type":"string","enum":["router","owner","verifier","computer_use","summarizer","transcribe"]},"bot":{"type":"string","description":"A bot name for a bot override; empty for the space."},"targets":{"type":"array","items":{"type":"object","properties":{"provider":{"type":"string"},"model":{"type":"string"},"price_in":{"type":"number"},"price_out":{"type":"number"},"context_window":{"type":"integer"}},"required":["provider","model"],"additionalProperties":false}}},"required":["role","targets"],"additionalProperties":false}`, prep: prepModelRole},
		"model_provider.update": {doc: "The name, the base URL or the headers of a model provider. Not its key.", allow: "owner", undo: true,
			schema: `{"type":"object","properties":{"provider":{"type":"string"},"name":{"type":"string"},"base_url":{"type":"string"},"headers":{"type":"object","additionalProperties":{"type":"string"}}},"required":["provider"],"additionalProperties":false}`, prep: prepProviderUpdate},
		"model_provider.remove": {doc: "Remove a model provider and its key.", allow: "owner",
			schema: `{"type":"object","properties":{"provider":{"type":"string"}},"required":["provider"],"additionalProperties":false}`, prep: prepProviderRemove},
		"web_search.remove": {doc: "Remove the web search provider and its key.", allow: "owner",
			schema: `{"type":"object","properties":{},"additionalProperties":false}`, prep: prepWebRemove},
		"connector.add": {doc: "An MCP connector without a secret: remote with auth none or oauth, or stdio with a command and plain variables.", allow: "owner", undo: true,
			schema: `{"type":"object","properties":{"name":{"type":"string"},"kind":{"type":"string","enum":["mcp_remote","mcp_stdio"]},"url":{"type":"string"},"command":{"type":"array","items":{"type":"string"}},"auth":{"type":"string","enum":["none","oauth"]},"env":{"type":"object","additionalProperties":{"type":"string"}}},"required":["name","kind"],"additionalProperties":false}`, prep: prepConnectorAdd},
		"connector.update": {doc: "The name, the URL, the command or the plain variables of a connector.", allow: "owner", undo: true,
			schema: `{"type":"object","properties":{"connector":{"type":"string"},"name":{"type":"string"},"url":{"type":"string"},"command":{"type":"array","items":{"type":"string"}},"env":{"type":"object","additionalProperties":{"type":"string"}}},"required":["connector"],"additionalProperties":false}`, prep: prepConnectorUpdate},
		"connector.remove": {doc: "Remove a connector with its accounts and their grants.", allow: "owner",
			schema: `{"type":"object","properties":{"connector":{"type":"string"}},"required":["connector"],"additionalProperties":false}`, prep: prepConnectorRemove},
		"connector.tool": {doc: "The class of one connector tool, or whether it is off.", allow: "owner", undo: true,
			schema: `{"type":"object","properties":{"connector":{"type":"string"},"tool":{"type":"string"},"class":{"type":"string","enum":["read","write_local","write_external","send","admin"]},"disabled":{"type":"boolean"}},"required":["connector","tool"],"additionalProperties":false}`, prep: prepConnectorTool},
		"bot.update": {doc: "The name, the job, the description or the instructions of a bot (bot; empty is you).", allow: "owner", undo: true,
			schema: `{"type":"object","properties":{"bot":{"type":"string"},"name":{"type":"string"},"job":{"type":"string"},"public_desc":{"type":"string"},"instructions":{"type":"string"}},"additionalProperties":false}`, prep: prepBotUpdate},
		"bot.archive": {doc: "Archive a bot. Its routines stop.", allow: "owner", undo: true,
			schema: `{"type":"object","properties":{"bot":{"type":"string"}},"required":["bot"],"additionalProperties":false}`, prep: prepBotArchive(true)},
		"bot.restore": {doc: "Bring an archived bot back.", allow: "owner", undo: true,
			schema: `{"type":"object","properties":{"bot":{"type":"string"}},"required":["bot"],"additionalProperties":false}`, prep: prepBotArchive(false)},
		"bot.zone": {doc: "Move a bot to another zone.", allow: "owner", undo: true,
			schema: `{"type":"object","properties":{"bot":{"type":"string"},"zone":{"type":"string"}},"required":["bot","zone"],"additionalProperties":false}`, prep: prepBotZone},
		"bot.primary": {doc: "Make another bot the primary bot.", allow: "owner", undo: true,
			schema: `{"type":"object","properties":{"bot":{"type":"string"}},"required":["bot"],"additionalProperties":false}`, prep: prepBotPrimary},
		"routine.create": {doc: "A cron routine of a bot (bot; empty is you).", allow: "owner", undo: true,
			schema: `{"type":"object","properties":{"bot":{"type":"string"},"name":{"type":"string"},"cron":{"type":"string"},"tz":{"type":"string"},"prompt":{"type":"string"},"notify":{"type":"string","enum":["always","on_failure","never"]},"enabled":{"type":"boolean"}},"required":["name","cron","prompt"],"additionalProperties":false}`, prep: prepRoutineCreate},
		"routine.update": {doc: "Change a routine by its name or ID. Fields you leave out stay.", allow: "owner", undo: true,
			schema: `{"type":"object","properties":{"routine":{"type":"string"},"cron":{"type":"string"},"tz":{"type":"string"},"prompt":{"type":"string"},"notify":{"type":"string","enum":["always","on_failure","never"]},"enabled":{"type":"boolean"}},"required":["routine"],"additionalProperties":false}`, prep: prepRoutineUpdate},
		"routine.delete": {doc: "Delete a cron routine by its name or ID.", allow: "owner", undo: true,
			schema: `{"type":"object","properties":{"routine":{"type":"string"}},"required":["routine"],"additionalProperties":false}`, prep: prepRoutineDelete},
		"skill.assign": {doc: "Give a bot a skill (on true), or take it away (on false).", allow: "owner", undo: true,
			schema: `{"type":"object","properties":{"skill":{"type":"string"},"bot":{"type":"string"},"on":{"type":"boolean"}},"required":["skill","on"],"additionalProperties":false}`, prep: prepSkillAssign},
		"zone.create": {doc: "A new zone: a separate computer with its own logins.", allow: "owner",
			schema: `{"type":"object","properties":{"name":{"type":"string"},"network":{"type":"string","enum":["open","allowlist"]},"allow_hosts":{"type":"array","items":{"type":"string"}},"size":{"type":"string","enum":["small","browser","desktop"]},"idle_minutes":{"type":"integer"}},"required":["name","network","size"],"additionalProperties":false}`, prep: prepZoneCreate},
		"zone.update": {doc: "The network, the allowed hosts, the size or the idle minutes of a zone.", allow: "owner", undo: true,
			schema: `{"type":"object","properties":{"zone":{"type":"string"},"network":{"type":"string","enum":["open","allowlist"]},"allow_hosts":{"type":"array","items":{"type":"string"}},"size":{"type":"string","enum":["small","browser","desktop"]},"idle_minutes":{"type":"integer"}},"required":["zone"],"additionalProperties":false}`, prep: prepZoneUpdate},
		"grant.add": {doc: "Let a zone use a vault item (vault_item) or a connector account (connector and account).", allow: "owner",
			schema: `{"type":"object","properties":{"zone":{"type":"string"},"vault_item":{"type":"string"},"connector":{"type":"string"},"account":{"type":"string"}},"required":["zone"],"additionalProperties":false}`, prep: prepGrantAdd},
		"provider.enable_host": {doc: "Turn on the host computer provider, which has no isolation.", allow: "owner",
			schema: `{"type":"object","properties":{},"additionalProperties":false}`, prep: prepEnableHost},
		"computer.stop": {doc: "Put the computer of a zone to sleep. Its workspace stays.", allow: "owner",
			schema: `{"type":"object","properties":{"zone":{"type":"string"}},"required":["zone"],"additionalProperties":false}`, prep: prepComputerStop},
	}
}

func prepSetting(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[struct {
		Key   string `json:"key"`
		Value any    `json:"value"`
	}](raw)
	if err != nil {
		return nil, err
	}
	key := strings.TrimSpace(in.Key)
	d, ok := settings.Lookup(key)
	if !ok {
		return nil, fmt.Errorf("the setting %q is not known; fettle_get settings lists them", key)
	}
	if d.Internal || d.Secret {
		return nil, fmt.Errorf("the setting %s cannot change from a chat", key)
	}
	if key == "approval.mode" {
		return nil, errors.New("use the change approval.mode for the approval mode")
	}
	if d.Env != "" && envSet(d.Env) {
		return nil, fmt.Errorf("the variable %s sets %s, so it cannot change here", d.Env, key)
	}
	p := &chgPrep{guarded: strings.HasPrefix(key, "approval.")}
	var spaceID *uuid.UUID
	path := c.sp("/settings/%s", url.PathEscape(key))
	if d.Scope == "instance" {
		if !d.Admin {
			return nil, fmt.Errorf("the setting %s cannot change from a chat", key)
		}
		p.allow, path = "admin", "/admin/settings/"+url.PathEscape(key)
	} else {
		spaceID = &c.spaceID
	}
	now, err := c.a.Settings.Get(c.ctx, spaceID, key)
	if err != nil {
		return nil, err
	}
	var old any
	_ = json.Unmarshal(now.Value, &old)
	p.row(key, old, in.Value)
	p.apply = func(pr *auth.Principal) (json.RawMessage, error) {
		return c.call(pr, http.MethodPut, path, map[string]any{"value": in.Value})
	}
	p.undo = undoWith(map[string]any{"key": key, "value": old})
	return p, nil
}

func prepApprovalMode(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[struct {
		Mode string `json:"mode"`
	}](raw)
	if err != nil {
		return nil, err
	}
	if !slices.Contains([]string{"ask", "auto", "never"}, in.Mode) {
		return nil, errors.New("mode must be ask, auto or never")
	}
	old := c.a.Settings.String(c.ctx, &c.spaceID, "approval.mode")
	p := &chgPrep{guarded: true}
	p.row("approval mode", old, in.Mode)
	p.apply = func(pr *auth.Principal) (json.RawMessage, error) {
		return nil, c.a.Agent.ApplyChange(c.ctx, actorOf(pr), c.spaceID, "approval.mode", in.Mode)
	}
	p.undo = undoWith(map[string]string{"mode": old})
	return p, nil
}

type ruleArgs struct {
	Tool             string `json:"tool,omitempty"`
	Connector        string `json:"connector,omitempty"`
	SitePattern      string `json:"site_pattern,omitempty"`
	RecipientPattern string `json:"recipient_pattern,omitempty"`
	Effect           string `json:"effect"`
}

func (r ruleArgs) String() string {
	var parts []string
	for _, x := range [][2]string{{"tool", r.Tool}, {"connector", r.Connector}, {"site", r.SitePattern}, {"recipient", r.RecipientPattern}} {
		if x[1] != "" {
			parts = append(parts, x[0]+" "+x[1])
		}
	}
	return r.Effect + " " + strings.Join(parts, ", ")
}

func prepRuleAdd(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[ruleArgs](raw)
	if err != nil {
		return nil, err
	}
	if in.Tool == "" && in.Connector == "" && in.SitePattern == "" && in.RecipientPattern == "" {
		return nil, errors.New("a rule needs a tool, a connector, a site pattern or a recipient pattern")
	}
	rules, err := c.a.Policy.Rules(c.ctx, c.spaceID)
	if err != nil {
		return nil, err
	}
	p := &chgPrep{guarded: in.Effect == "allow"}
	for _, r := range rules {
		if (ruleArgs{r.Tool, r.Connector, r.SitePattern, r.RecipientPattern, r.Effect}) == in {
			return p, nil
		}
	}
	p.row("rule", nil, in.String())
	p.apply = func(pr *auth.Principal) (json.RawMessage, error) {
		return c.call(pr, http.MethodPost, c.sp("/policy/rules"), in)
	}
	p.undo = func(resp json.RawMessage) (json.RawMessage, error) {
		var v struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(resp, &v); err != nil || v.ID == "" {
			return nil, errors.New("the route returned no rule ID")
		}
		return mustJSON(map[string]string{"_kind": "rule.remove", "id": v.ID}), nil
	}
	return p, nil
}

func prepRuleRemove(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[struct {
		ID string `json:"id"`
	}](raw)
	if err != nil {
		return nil, err
	}
	rules, err := c.a.Policy.Rules(c.ctx, c.spaceID)
	if err != nil {
		return nil, err
	}
	for _, r := range rules {
		if r.ID().String() != strings.TrimSpace(in.ID) {
			continue
		}
		old := ruleArgs{r.Tool, r.Connector, r.SitePattern, r.RecipientPattern, r.Effect}
		p := &chgPrep{guarded: r.Effect != "allow"}
		p.row("rule", old.String(), nil)
		id := r.ID()
		p.apply = func(pr *auth.Principal) (json.RawMessage, error) {
			return c.call(pr, http.MethodDelete, c.sp("/policy/rules/%s", id), nil)
		}
		p.undo = undoWith(map[string]any{"_kind": "rule.add", "tool": old.Tool, "connector": old.Connector, "site_pattern": old.SitePattern, "recipient_pattern": old.RecipientPattern, "effect": old.Effect})
		return p, nil
	}
	return &chgPrep{}, nil
}

type targetArg struct {
	Provider      string  `json:"provider"`
	Model         string  `json:"model"`
	PriceIn       float64 `json:"price_in,omitempty"`
	PriceOut      float64 `json:"price_out,omitempty"`
	ContextWindow int     `json:"context_window,omitempty"`
}

func prepModelRole(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[struct {
		Role    string      `json:"role"`
		Bot     string      `json:"bot,omitempty"`
		Targets []targetArg `json:"targets"`
	}](raw)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(models.AllRoles, in.Role) {
		return nil, fmt.Errorf("the role %q is not known", in.Role)
	}
	p := &chgPrep{}
	var botID *uuid.UUID
	label := in.Role + " (space)"
	if strings.TrimSpace(in.Bot) != "" {
		id, name, err := c.botRef(in.Bot)
		if err != nil {
			return nil, err
		}
		botID, label = &id, in.Role+" ("+name+")"
		p.self = id == c.botID
	}
	var targets []models.Target
	var names []string
	for _, t := range in.Targets {
		pr, err := c.providerRef(t.Provider)
		if err != nil {
			return nil, err
		}
		targets = append(targets, models.Target{ProviderID: pr.ID(), Model: strings.TrimSpace(t.Model), PriceIn: t.PriceIn, PriceOut: t.PriceOut, ContextWindow: t.ContextWindow})
		names = append(names, pr.Name+" / "+strings.TrimSpace(t.Model))
	}
	roles, err := c.a.Models.Roles(c.ctx, c.spaceID, botID)
	if err != nil {
		return nil, err
	}
	var old []targetArg
	var oldNames []string
	for _, r := range roles {
		if r.Role != in.Role {
			continue
		}
		for _, t := range r.Targets {
			pname := t.ProviderID.String()
			if pr, err := c.a.Models.Get(c.ctx, c.spaceID, t.ProviderID); err == nil {
				pname = pr.Name
			}
			old = append(old, targetArg{Provider: t.ProviderID.String(), Model: t.Model, PriceIn: t.PriceIn, PriceOut: t.PriceOut, ContextWindow: t.ContextWindow})
			oldNames = append(oldNames, pname+" / "+t.Model)
		}
	}
	p.row(label, oldNames, names)
	// The owner role of the bot that asks: a failing target would cut off its own model.
	ownOwner := in.Role == models.RoleOwner && (botID == nil || *botID == c.botID)
	p.apply = func(pr *auth.Principal) (json.RawMessage, error) {
		if ownOwner && len(targets) > 0 {
			if err := c.providerTestPasses(pr, targets[0].ProviderID, targets[0].Model); err != nil {
				return nil, err
			}
		}
		body := map[string]any{"targets": targets}
		if targets == nil {
			body["targets"] = []models.Target{}
		}
		if botID != nil {
			body["bot_id"] = botID.String()
		}
		return c.call(pr, http.MethodPut, c.sp("/model-roles/%s", in.Role), body)
	}
	if old == nil {
		old = []targetArg{}
	}
	p.undo = undoWith(map[string]any{"role": in.Role, "bot": in.Bot, "targets": old})
	return p, nil
}

func providerBodyOf(m *models.ModelProvider) map[string]any {
	return map[string]any{"name": m.Name, "preset": m.Preset, "api_type": m.APIType, "base_url": m.BaseURL, "auth_style": m.AuthStyle, "auth_header": m.AuthHeader, "headers": m.Headers}
}

func prepProviderUpdate(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[struct {
		Provider string            `json:"provider"`
		Name     *string           `json:"name,omitempty"`
		BaseURL  *string           `json:"base_url,omitempty"`
		Headers  map[string]string `json:"headers,omitempty"`
	}](raw)
	if err != nil {
		return nil, err
	}
	pr, err := c.providerRef(in.Provider)
	if err != nil {
		return nil, err
	}
	body := providerBodyOf(pr)
	p := &chgPrep{}
	undo := map[string]any{"provider": pr.ID().String()}
	if in.Name != nil {
		p.row("name", pr.Name, *in.Name)
		body["name"], undo["name"] = *in.Name, pr.Name
	}
	if in.BaseURL != nil {
		p.row("base URL", pr.BaseURL, *in.BaseURL)
		body["base_url"], undo["base_url"] = *in.BaseURL, pr.BaseURL
	}
	if in.Headers != nil {
		p.row("header names", sortedKeys(pr.Headers), sortedKeys(in.Headers))
		if fmt.Sprint(pr.Headers) != fmt.Sprint(in.Headers) && len(p.rows) == 0 {
			p.rows = append(p.rows, changeRow{Field: "header values", Now: "(changed)", New: "(changed)"})
		}
		body["headers"], undo["headers"] = in.Headers, pr.Headers
	}
	id := pr.ID()
	used := c.usesProvider(id)
	p.apply = func(prin *auth.Principal) (json.RawMessage, error) {
		resp, err := c.call(prin, http.MethodPatch, c.sp("/model-providers/%s", id), body)
		if err != nil || !used {
			return resp, err
		}
		// The bot that asks uses this provider now: test it, and put it back when the test fails.
		res, rerr := c.a.Models.Resolve(c.ctx, c.spaceID, &c.botID, models.RoleOwner)
		if rerr != nil || len(res) == 0 {
			return resp, nil
		}
		if terr := c.providerTestPasses(prin, id, res[0].Target.Model); terr != nil {
			_, _ = c.call(prin, http.MethodPatch, c.sp("/model-providers/%s", id), providerBodyOf(pr))
			return nil, terr
		}
		return resp, nil
	}
	p.undo = undoWith(undo)
	return p, nil
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func prepProviderRemove(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[struct {
		Provider string `json:"provider"`
	}](raw)
	if err != nil {
		return nil, err
	}
	pr, err := c.providerRef(in.Provider)
	if err != nil {
		return nil, err
	}
	if c.usesProvider(pr.ID()) {
		return nil, errors.New("you use this provider for your own model now; set another owner target first")
	}
	p := &chgPrep{}
	p.row("model provider", pr.Name, nil)
	id := pr.ID()
	p.apply = func(prin *auth.Principal) (json.RawMessage, error) {
		return c.call(prin, http.MethodDelete, c.sp("/model-providers/%s", id), nil)
	}
	return p, nil
}

func prepWebRemove(c *chg, raw json.RawMessage) (*chgPrep, error) {
	if _, err := argsOf[struct{}](raw); err != nil {
		return nil, err
	}
	sp, err := c.a.Web.Get(c.ctx, c.spaceID)
	if errors.Is(err, web.ErrNoProvider) {
		return &chgPrep{}, nil
	}
	if err != nil {
		return nil, err
	}
	p := &chgPrep{}
	p.row("web search", sp.Kind, nil)
	p.apply = func(prin *auth.Principal) (json.RawMessage, error) {
		return c.call(prin, http.MethodDelete, c.sp("/web-search"), nil)
	}
	return p, nil
}

func prepConnectorAdd(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[struct {
		Name    string            `json:"name"`
		Kind    string            `json:"kind"`
		URL     string            `json:"url,omitempty"`
		Command []string          `json:"command,omitempty"`
		Auth    string            `json:"auth,omitempty"`
		Env     map[string]string `json:"env,omitempty"`
	}](raw)
	if err != nil {
		return nil, err
	}
	if _, err := c.connectorRef(in.Name); err == nil {
		return nil, fmt.Errorf("a connector named %s exists", in.Name)
	}
	if in.Auth == "" {
		in.Auth = "none"
	}
	p := &chgPrep{guarded: true}
	p.row("connector", nil, in.Name)
	p.row("kind", nil, in.Kind)
	p.row("url", nil, in.URL)
	p.row("command", nil, in.Command)
	p.row("sign-in", nil, in.Auth)
	p.row("variables", nil, sortedKeys(in.Env))
	p.apply = func(prin *auth.Principal) (json.RawMessage, error) {
		return c.call(prin, http.MethodPost, c.sp("/connectors"), in)
	}
	p.undo = func(resp json.RawMessage) (json.RawMessage, error) {
		var v struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(resp, &v); err != nil || v.ID == "" {
			return nil, errors.New("the route returned no connector ID")
		}
		return mustJSON(map[string]string{"_kind": "connector.remove", "connector": v.ID}), nil
	}
	return p, nil
}

func prepConnectorUpdate(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[struct {
		Connector string            `json:"connector"`
		Name      *string           `json:"name,omitempty"`
		URL       *string           `json:"url,omitempty"`
		Command   []string          `json:"command,omitempty"`
		Env       map[string]string `json:"env,omitempty"`
	}](raw)
	if err != nil {
		return nil, err
	}
	cn, err := c.connectorRef(in.Connector)
	if err != nil {
		return nil, err
	}
	p := &chgPrep{}
	body := map[string]any{}
	undo := map[string]any{"connector": cn.ID().String()}
	if in.Name != nil {
		p.row("name", cn.Name, *in.Name)
		body["name"], undo["name"] = *in.Name, cn.Name
	}
	if in.URL != nil {
		p.row("url", cn.URL, *in.URL)
		body["url"], undo["url"] = *in.URL, cn.URL
	}
	if in.Command != nil {
		p.row("command", cn.Command, in.Command)
		body["command"], undo["command"] = in.Command, cn.Command
	}
	if in.Env != nil {
		p.row("variables", sortedKeys(cn.Env), sortedKeys(in.Env))
		if fmt.Sprint(cn.Env) != fmt.Sprint(in.Env) && len(p.rows) == 0 {
			p.rows = append(p.rows, changeRow{Field: "variable values", Now: "(changed)", New: "(changed)"})
		}
		old := cn.Env
		if old == nil {
			old = map[string]string{}
		}
		body["env"], undo["env"] = in.Env, old
	}
	id := cn.ID()
	p.apply = func(prin *auth.Principal) (json.RawMessage, error) {
		return c.call(prin, http.MethodPatch, c.sp("/connectors/%s", id), body)
	}
	p.undo = undoWith(undo)
	return p, nil
}

func prepConnectorRemove(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[struct {
		Connector string `json:"connector"`
	}](raw)
	if err != nil {
		return nil, err
	}
	cn, err := c.connectorRef(in.Connector)
	if err != nil {
		return &chgPrep{}, nil
	}
	p := &chgPrep{}
	p.row("connector", cn.Name, nil)
	id := cn.ID()
	p.apply = func(prin *auth.Principal) (json.RawMessage, error) {
		return c.call(prin, http.MethodDelete, c.sp("/connectors/%s", id), nil)
	}
	return p, nil
}

// classRank orders the classes from the fewest checks to the most.
var classRank = map[string]int{"read": 0, "write_local": 1, "write_external": 2, "send": 3, "admin": 4}

func prepConnectorTool(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[struct {
		Connector string `json:"connector"`
		Tool      string `json:"tool"`
		Class     string `json:"class,omitempty"`
		Disabled  *bool  `json:"disabled,omitempty"`
	}](raw)
	if err != nil {
		return nil, err
	}
	cn, err := c.connectorRef(in.Connector)
	if err != nil {
		return nil, err
	}
	old := cn.Tools[in.Tool]
	next := old
	if in.Class != "" {
		next.Class = in.Class
	}
	if in.Disabled != nil {
		next.Disabled = *in.Disabled
	}
	p := &chgPrep{}
	p.row(in.Tool+" class", old.Class, next.Class)
	p.row(in.Tool+" off", old.Disabled, next.Disabled)
	// A lower class than the stored one, or than the class from the server when none is
	// stored, means fewer cards.
	if next.Class != "" && (old.Class == "" || classRank[next.Class] < classRank[old.Class]) {
		p.guarded = true
	}
	id := cn.ID()
	p.apply = func(prin *auth.Principal) (json.RawMessage, error) {
		return c.call(prin, http.MethodPut, c.sp("/connectors/%s/tools/%s", id, url.PathEscape(in.Tool)), map[string]any{"class": next.Class, "disabled": next.Disabled})
	}
	if old.Class == "" && next.Class != "" {
		// The route has no way to remove a stored class, so there is no undo.
		return p, nil
	}
	p.undo = undoWith(map[string]any{"connector": id.String(), "tool": in.Tool, "class": old.Class, "disabled": old.Disabled})
	return p, nil
}

func prepBotUpdate(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[struct {
		Bot          string  `json:"bot,omitempty"`
		Name         *string `json:"name,omitempty"`
		Job          *string `json:"job,omitempty"`
		PublicDesc   *string `json:"public_desc,omitempty"`
		Instructions *string `json:"instructions,omitempty"`
	}](raw)
	if err != nil {
		return nil, err
	}
	id, _, err := c.botRef(in.Bot)
	if err != nil {
		return nil, err
	}
	b, err := c.a.Bots.Get(c.ctx, c.spaceID, id)
	if err != nil {
		return nil, err
	}
	p := &chgPrep{self: id == c.botID}
	body := map[string]any{"name": b.Name, "job": b.Job, "public_desc": b.PublicDesc, "instructions": b.Instructions, "avatar": b.Avatar}
	undo := map[string]any{"bot": id.String()}
	if in.Name != nil {
		p.row("name", b.Name, *in.Name)
		body["name"], undo["name"] = *in.Name, b.Name
	}
	if in.Job != nil {
		p.row("job", b.Job, *in.Job)
		body["job"], undo["job"] = *in.Job, b.Job
	}
	if in.PublicDesc != nil {
		p.row("description", b.PublicDesc, *in.PublicDesc)
		body["public_desc"], undo["public_desc"] = *in.PublicDesc, b.PublicDesc
	}
	if in.Instructions != nil && *in.Instructions != b.Instructions {
		p.rows = append(p.rows, changeRow{Field: "instructions", Now: fmt.Sprintf("version %d", b.InstructionsRev), New: "a new version (see the diff)"})
		p.diff = learning.Diff("instructions", b.Instructions, *in.Instructions)
		body["instructions"], undo["instructions"] = *in.Instructions, b.Instructions
	}
	p.apply = func(prin *auth.Principal) (json.RawMessage, error) {
		return c.call(prin, http.MethodPatch, c.sp("/bots/%s", id), body)
	}
	p.undo = undoWith(undo)
	return p, nil
}

func prepBotArchive(archive bool) func(c *chg, raw json.RawMessage) (*chgPrep, error) {
	return func(c *chg, raw json.RawMessage) (*chgPrep, error) {
		in, err := argsOf[struct {
			Bot string `json:"bot"`
		}](raw)
		if err != nil {
			return nil, err
		}
		id, name, err := c.botRef(in.Bot)
		if err != nil {
			return nil, err
		}
		b, err := c.a.Bots.Get(c.ctx, c.spaceID, id)
		if err != nil {
			return nil, err
		}
		state, path, back := "active", "/bots/%s/restore", "bot.archive"
		if archive {
			state, path, back = "archived", "/bots/%s/archive", "bot.restore"
		}
		p := &chgPrep{}
		p.row(name, b.Status, state)
		p.apply = func(prin *auth.Principal) (json.RawMessage, error) {
			return c.call(prin, http.MethodPost, c.sp(path, id), nil)
		}
		p.undo = undoWith(map[string]string{"bot": id.String(), "_kind": back})
		return p, nil
	}
}

func prepBotZone(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[struct {
		Bot  string `json:"bot"`
		Zone string `json:"zone"`
	}](raw)
	if err != nil {
		return nil, err
	}
	id, name, err := c.botRef(in.Bot)
	if err != nil {
		return nil, err
	}
	b, err := c.a.Bots.Get(c.ctx, c.spaceID, id)
	if err != nil {
		return nil, err
	}
	z, err := c.zoneRef(in.Zone)
	if err != nil {
		return nil, err
	}
	var oldName, oldID string
	if b.ZoneID != nil {
		if oz, err := c.a.Zones.Get(c.ctx, c.spaceID, *b.ZoneID); err == nil {
			oldName, oldID = oz.Name, oz.ID().String()
		}
	}
	p := &chgPrep{guarded: true}
	p.row(name+" zone", oldName, z.Name)
	zid := z.ID()
	p.apply = func(prin *auth.Principal) (json.RawMessage, error) {
		return c.call(prin, http.MethodPut, c.sp("/bots/%s/zone", id), map[string]string{"zone_id": zid.String()})
	}
	if oldID != "" {
		p.undo = undoWith(map[string]string{"bot": id.String(), "zone": oldID})
	}
	return p, nil
}

func prepBotPrimary(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[struct {
		Bot string `json:"bot"`
	}](raw)
	if err != nil {
		return nil, err
	}
	id, name, err := c.botRef(in.Bot)
	if err != nil {
		return nil, err
	}
	old, err := c.a.Bots.Primary(c.ctx, c.spaceID)
	if err != nil {
		return nil, err
	}
	p := &chgPrep{guarded: true}
	p.row("primary bot", old.Name, name)
	p.apply = func(prin *auth.Principal) (json.RawMessage, error) {
		return nil, c.a.Agent.ApplyChange(c.ctx, actorOf(prin), c.spaceID, "bot.primary", map[string]any{"bot": id})
	}
	p.undo = undoWith(map[string]string{"bot": old.ID().String()})
	return p, nil
}

type routineArgs struct {
	Bot     string `json:"bot,omitempty"`
	Name    string `json:"name"`
	Cron    string `json:"cron"`
	TZ      string `json:"tz,omitempty"`
	Prompt  string `json:"prompt"`
	Notify  string `json:"notify,omitempty"`
	Enabled *bool  `json:"enabled,omitempty"`
}

func prepRoutineCreate(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[routineArgs](raw)
	if err != nil {
		return nil, err
	}
	id, botName, err := c.botRef(in.Bot)
	if err != nil {
		return nil, err
	}
	if in.TZ == "" {
		if sp, err := c.a.Spaces.Get(c.ctx, c.spaceID); err == nil {
			in.TZ = sp.TimeZone
		}
	}
	if in.Notify == "" {
		in.Notify = "on_failure"
	}
	on := in.Enabled == nil || *in.Enabled
	p := &chgPrep{self: id == c.botID}
	p.row("routine", nil, in.Name)
	p.row("bot", nil, botName)
	p.row("schedule", nil, in.Cron+" "+in.TZ)
	p.row("prompt", nil, in.Prompt)
	p.row("on", nil, on)
	body := map[string]any{"bot_id": id, "name": in.Name, "prompt": in.Prompt, "trigger": "cron", "cron": in.Cron, "tz": in.TZ, "notify": in.Notify, "enabled": on}
	p.apply = func(prin *auth.Principal) (json.RawMessage, error) {
		return c.call(prin, http.MethodPost, c.sp("/routines"), body)
	}
	p.undo = func(resp json.RawMessage) (json.RawMessage, error) {
		var v struct {
			Routine struct {
				ID string `json:"id"`
			} `json:"routine"`
		}
		if err := json.Unmarshal(resp, &v); err != nil || v.Routine.ID == "" {
			return nil, errors.New("the route returned no routine ID")
		}
		v2 := v.Routine
		return mustJSON(map[string]string{"_kind": "routine.delete", "routine": v2.ID}), nil
	}
	return p, nil
}

func prepRoutineUpdate(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[struct {
		Routine string  `json:"routine"`
		Cron    *string `json:"cron,omitempty"`
		TZ      *string `json:"tz,omitempty"`
		Prompt  *string `json:"prompt,omitempty"`
		Notify  *string `json:"notify,omitempty"`
		Enabled *bool   `json:"enabled,omitempty"`
	}](raw)
	if err != nil {
		return nil, err
	}
	rt, err := c.routineRef(in.Routine)
	if err != nil {
		return nil, err
	}
	p := &chgPrep{self: rt.BotID == c.botID}
	body := map[string]any{"bot_id": rt.BotID, "name": rt.Name, "prompt": rt.Prompt, "trigger": rt.Trigger, "cron": rt.Cron, "tz": rt.TZ, "notify": rt.Notify, "enabled": rt.Enabled}
	undo := map[string]any{"routine": rt.ID().String()}
	if in.Cron != nil {
		p.row("schedule", rt.Cron, *in.Cron)
		body["cron"], undo["cron"] = *in.Cron, rt.Cron
	}
	if in.TZ != nil {
		p.row("time zone", rt.TZ, *in.TZ)
		body["tz"], undo["tz"] = *in.TZ, rt.TZ
	}
	if in.Prompt != nil {
		p.row("prompt", rt.Prompt, *in.Prompt)
		body["prompt"], undo["prompt"] = *in.Prompt, rt.Prompt
	}
	if in.Notify != nil {
		p.row("notify", rt.Notify, *in.Notify)
		body["notify"], undo["notify"] = *in.Notify, rt.Notify
	}
	if in.Enabled != nil {
		p.row("on", rt.Enabled, *in.Enabled)
		body["enabled"], undo["enabled"] = *in.Enabled, rt.Enabled
	}
	id := rt.ID()
	p.apply = func(prin *auth.Principal) (json.RawMessage, error) {
		return c.call(prin, http.MethodPatch, c.sp("/routines/%s", id), body)
	}
	p.undo = undoWith(undo)
	return p, nil
}

func prepRoutineDelete(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[struct {
		Routine string `json:"routine"`
	}](raw)
	if err != nil {
		return nil, err
	}
	rt, err := c.routineRef(in.Routine)
	if err != nil {
		return &chgPrep{}, nil
	}
	if rt.Trigger != "cron" {
		return nil, errors.New("only a cron routine can be deleted from a chat; delete a webhook routine on the Routines page")
	}
	p := &chgPrep{self: rt.BotID == c.botID}
	p.row("routine", rt.Name, nil)
	id := rt.ID()
	p.apply = func(prin *auth.Principal) (json.RawMessage, error) {
		return c.call(prin, http.MethodDelete, c.sp("/routines/%s", id), nil)
	}
	on := rt.Enabled
	p.undo = undoWith(map[string]any{"_kind": "routine.create", "bot": rt.BotID.String(), "name": rt.Name, "cron": rt.Cron, "tz": rt.TZ, "prompt": rt.Prompt, "notify": rt.Notify, "enabled": on})
	return p, nil
}

func prepSkillAssign(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[struct {
		Skill string `json:"skill"`
		Bot   string `json:"bot,omitempty"`
		On    bool   `json:"on"`
	}](raw)
	if err != nil {
		return nil, err
	}
	id, name, err := c.botRef(in.Bot)
	if err != nil {
		return nil, err
	}
	ref := strings.TrimSpace(in.Skill)
	sk, err := c.a.Skills.ByName(c.ctx, c.spaceID, ref)
	if err != nil {
		sid, perr := uuid.Parse(ref)
		if perr != nil {
			return nil, fmt.Errorf("no skill is named %q", ref)
		}
		if sk, err = c.a.Skills.Get(c.ctx, c.spaceID, sid); err != nil {
			return nil, fmt.Errorf("no skill has the ID %s", ref)
		}
	}
	mine, err := c.a.Skills.ForBot(c.ctx, c.spaceID, id)
	if err != nil {
		return nil, err
	}
	has := false
	for _, s := range mine {
		has = has || s.ID() == sk.ID()
	}
	p := &chgPrep{self: id == c.botID}
	p.row(sk.Name+" for "+name, has, in.On)
	sid := sk.ID()
	p.apply = func(prin *auth.Principal) (json.RawMessage, error) {
		return c.call(prin, http.MethodPut, c.sp("/skills/%s/bots/%s", sid, id), map[string]bool{"on": in.On})
	}
	p.undo = undoWith(map[string]any{"skill": sid.String(), "bot": id.String(), "on": has})
	return p, nil
}

type zoneArgs struct {
	Name        string   `json:"name"`
	Network     string   `json:"network"`
	AllowHosts  []string `json:"allow_hosts,omitempty"`
	Size        string   `json:"size"`
	IdleMinutes int      `json:"idle_minutes,omitempty"`
}

func prepZoneCreate(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[zoneArgs](raw)
	if err != nil {
		return nil, err
	}
	if in.IdleMinutes == 0 {
		in.IdleMinutes = 10
	}
	if in.AllowHosts == nil {
		in.AllowHosts = []string{}
	}
	zin := zones.Input{Name: strings.TrimSpace(in.Name), Network: in.Network, AllowHosts: in.AllowHosts, Size: in.Size, IdleMinutes: in.IdleMinutes}
	if err := c.a.Zones.Check(c.ctx, c.spaceID, zin); err != nil {
		return nil, err
	}
	p := &chgPrep{guarded: true}
	p.row("zone", nil, zin.Name)
	p.row("network", nil, zin.Network)
	p.row("hosts", nil, zin.AllowHosts)
	p.row("size", nil, zin.Size)
	p.apply = func(prin *auth.Principal) (json.RawMessage, error) {
		return nil, c.a.Agent.ApplyChange(c.ctx, actorOf(prin), c.spaceID, "zone.create", zin)
	}
	return p, nil
}

func prepZoneUpdate(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[struct {
		Zone        string   `json:"zone"`
		Network     *string  `json:"network,omitempty"`
		AllowHosts  []string `json:"allow_hosts,omitempty"`
		Size        *string  `json:"size,omitempty"`
		IdleMinutes *int     `json:"idle_minutes,omitempty"`
	}](raw)
	if err != nil {
		return nil, err
	}
	z, err := c.zoneRef(in.Zone)
	if err != nil {
		return nil, err
	}
	body := map[string]any{"name": z.Name, "network": z.Network, "allow_hosts": z.AllowHosts, "size": z.Size, "idle_minutes": z.IdleMinutes, "share_blocked": z.ShareBlocked}
	if z.ProviderID != nil {
		body["provider_id"] = z.ProviderID.String()
	}
	p := &chgPrep{}
	undo := map[string]any{"zone": z.ID().String()}
	if in.Network != nil {
		p.row("network", z.Network, *in.Network)
		body["network"], undo["network"] = *in.Network, z.Network
		p.guarded = p.guarded || *in.Network != z.Network
	}
	if in.AllowHosts != nil {
		p.row("hosts", z.AllowHosts, in.AllowHosts)
		old := z.AllowHosts
		if old == nil {
			old = []string{}
		}
		body["allow_hosts"], undo["allow_hosts"] = in.AllowHosts, old
		p.guarded = p.guarded || show(z.AllowHosts) != show(in.AllowHosts)
	}
	if in.Size != nil {
		p.row("size", z.Size, *in.Size)
		body["size"], undo["size"] = *in.Size, z.Size
	}
	if in.IdleMinutes != nil {
		p.row("idle minutes", z.IdleMinutes, *in.IdleMinutes)
		body["idle_minutes"], undo["idle_minutes"] = *in.IdleMinutes, z.IdleMinutes
	}
	id := z.ID()
	p.apply = func(prin *auth.Principal) (json.RawMessage, error) {
		return c.call(prin, http.MethodPatch, c.sp("/zones/%s", id), body)
	}
	p.undo = undoWith(undo)
	return p, nil
}

func prepGrantAdd(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[struct {
		Zone      string `json:"zone"`
		VaultItem string `json:"vault_item,omitempty"`
		Connector string `json:"connector,omitempty"`
		Account   string `json:"account,omitempty"`
	}](raw)
	if err != nil {
		return nil, err
	}
	z, err := c.zoneRef(in.Zone)
	if err != nil {
		return nil, err
	}
	var kind, label string
	var target uuid.UUID
	switch {
	case in.VaultItem != "":
		items, err := c.a.Vault.List(c.ctx, c.spaceID)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			if it.ID().String() == in.VaultItem || strings.EqualFold(it.Name, in.VaultItem) {
				kind, target, label = "vault_item", it.ID(), "vault item "+it.Name
			}
		}
		if kind == "" {
			return nil, fmt.Errorf("no vault item is named %q", in.VaultItem)
		}
	case in.Connector != "":
		cn, err := c.connectorRef(in.Connector)
		if err != nil {
			return nil, err
		}
		accs, err := c.a.Connectors.Accounts(c.ctx, cn.ID())
		if err != nil {
			return nil, err
		}
		for _, ac := range accs {
			if in.Account == "" && len(accs) == 1 || ac.ID().String() == in.Account || strings.EqualFold(ac.Label, in.Account) {
				kind, target, label = "connector_account", ac.ID(), "account "+ac.Label+" of "+cn.Name
			}
		}
		if kind == "" {
			return nil, errors.New("give account: the name of one account of the connector")
		}
	default:
		return nil, errors.New("give vault_item, or connector and account")
	}
	if has, err := c.a.Zones.HasGrant(c.ctx, z.ID(), kind, target); err != nil {
		return nil, err
	} else if has {
		return &chgPrep{}, nil
	}
	p := &chgPrep{guarded: true}
	p.row("access of zone "+z.Name, nil, label)
	zid := z.ID()
	p.apply = func(prin *auth.Principal) (json.RawMessage, error) {
		return nil, c.a.Agent.ApplyChange(c.ctx, actorOf(prin), c.spaceID, "grant.add", map[string]any{"zone": zid, "kind": kind, "target": target})
	}
	return p, nil
}

func prepEnableHost(c *chg, raw json.RawMessage) (*chgPrep, error) {
	if _, err := argsOf[struct{}](raw); err != nil {
		return nil, err
	}
	p := &chgPrep{guarded: true}
	if c.a.Computers == nil {
		return nil, errors.New("this server has no computer providers")
	}
	rows, err := c.a.Computers.ProviderRows(c.ctx)
	if err != nil {
		return nil, err
	}
	known := false
	for _, r := range rows {
		if r.Kind == "host" {
			known = true
			if r.Enabled {
				return p, nil
			}
		}
	}
	if !known {
		return nil, errors.New("the host provider is not available on this server")
	}
	p.row("host provider", false, true)
	p.apply = func(prin *auth.Principal) (json.RawMessage, error) {
		return nil, c.a.Agent.ApplyChange(c.ctx, actorOf(prin), c.spaceID, "provider.enable_host", nil)
	}
	return p, nil
}

func prepComputerStop(c *chg, raw json.RawMessage) (*chgPrep, error) {
	in, err := argsOf[struct {
		Zone string `json:"zone"`
	}](raw)
	if err != nil {
		return nil, err
	}
	z, err := c.zoneRef(in.Zone)
	if err != nil {
		return nil, err
	}
	state := "none"
	if c.a.Computers != nil {
		if cm, err := c.a.Computers.Current(c.ctx, z.ID()); err == nil && cm != nil {
			state = cm.State
		}
	}
	p := &chgPrep{}
	if state == "running" || state == "starting" {
		p.row("computer of "+z.Name, state, "asleep")
	}
	id := z.ID()
	p.apply = func(prin *auth.Principal) (json.RawMessage, error) {
		return c.call(prin, http.MethodPost, c.sp("/zones/%s/computer/stop", id), nil)
	}
	return p, nil
}

// envSet reports whether an environment variable has a value.
func envSet(name string) bool { return os.Getenv(name) != "" }

// mayAllow reports whether a person has the right that allow names: owner or admin.
func (a *App) mayAllow(ctx context.Context, spaceID uuid.UUID, u *auth.User, allow string) bool {
	if u == nil {
		return false
	}
	if allow == "admin" {
		return u.IsAdmin
	}
	role, err := a.Spaces.Role(ctx, spaceID, u.ID())
	return err == nil && role == spaces.RoleOwner
}
