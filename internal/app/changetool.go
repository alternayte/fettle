package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/alternayte/drel"
	"github.com/google/uuid"

	"github.com/alternayte/fettle/internal/agent"
	"github.com/alternayte/fettle/internal/audit"
	"github.com/alternayte/fettle/internal/auth"
	"github.com/alternayte/fettle/internal/chats"
	"github.com/alternayte/fettle/internal/envelopes"
	"github.com/alternayte/fettle/internal/policy"
	"github.com/alternayte/fettle/internal/runs"
)

// changesPerRun is the most fettle_change calls of one run.
const changesPerRun = 10

// changeCall is the arguments of fettle_change.
type changeCall struct {
	Change string          `json:"change"`
	Args   json.RawMessage `json:"args"`
	Reason string          `json:"reason"`
}

// undoData is what an allowed card keeps for Undo.
type undoData struct {
	Change string            `json:"change"`
	Args   json.RawMessage   `json:"args"`
	Expect map[string]string `json:"expect"`
}

// rowsPreview returns the card rows of a prepared change, as the card shows them.
func (a *App) rowsPreview(ctx context.Context, spaceID uuid.UUID, rows []changeRow) map[string]string {
	out := map[string]string{}
	for _, r := range rows {
		out[r.Field] = a.Vault.Redactor.String(ctx, spaceID, r.Now+" → "+r.New)
	}
	return out
}

// changesInRun counts the fettle_change calls of a run that reached their intent.
func (a *App) changesInRun(ctx context.Context, runID uuid.UUID) int {
	evs, err := a.Journal.Page(ctx, runID, 0, 10000)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range evs {
		if e.Type != runs.EvToolIntent {
			continue
		}
		var d struct{ Tool string }
		if json.Unmarshal([]byte(e.Data), &d) == nil && d.Tool == "fettle_change" {
			n++
		}
	}
	return n
}

// prepareChange checks a fettle_change call and prepares it. It returns the kind and the
// prepared change, or a refusal for the bot.
func (a *App) prepareChange(ctx context.Context, env *agent.ToolEnv, in changeCall) (changeKind, *chgPrep, error) {
	k, ok := changeKinds[strings.TrimSpace(in.Change)]
	if !ok {
		return k, nil, fmt.Errorf("the change %q is not known; fettle_get with what changes lists them", in.Change)
	}
	if who := a.runWho(ctx, env); who.User == nil {
		return k, nil, errors.New("no person started this work, so you cannot ask for a change; tell the person what to change")
	}
	c := &chg{a: a, ctx: ctx, spaceID: env.SpaceID, botID: env.BotID}
	p, err := k.prep(c, in.Args)
	if err != nil {
		return k, nil, err
	}
	if !p.self {
		b, err := a.Bots.Get(ctx, env.SpaceID, env.BotID)
		if err != nil {
			return k, nil, err
		}
		if !b.IsPrimary {
			name := "the primary bot"
			if pb, err := a.Bots.Primary(ctx, env.SpaceID); err == nil {
				name = pb.Name
			}
			return k, nil, fmt.Errorf("only the primary bot (%s) can ask for this change; you can change only your own instructions, routines, skills and models", name)
		}
	}
	if p.allow == "" {
		p.allow = k.allow
	}
	return k, p, nil
}

func (a *App) changeClassOf(ctx context.Context, env *agent.ToolEnv, args json.RawMessage) string {
	refuse := func(msg string) string {
		env.Checked["_refuse"] = msg
		return envelopes.ClassRead
	}
	var in changeCall
	if err := json.Unmarshal(args, &in); err != nil {
		return refuse(err.Error())
	}
	if a.changesInRun(ctx, env.RunID) >= changesPerRun {
		return refuse(fmt.Sprintf("this work already asked for %d changes; tell the person what else to change", changesPerRun))
	}
	k, p, err := a.prepareChange(ctx, env, in)
	if err != nil {
		return refuse(err.Error())
	}
	if len(p.rows) == 0 {
		env.Checked["_same"] = "1"
		return envelopes.ClassRead
	}
	if p.guarded && env.ReadData {
		return refuse("this work read outside content, so it cannot ask for a change that gives bots more reach. Ask the person to ask again in a new message")
	}
	for f, v := range a.rowsPreview(ctx, env.SpaceID, p.rows) {
		env.Checked[f] = v
	}
	env.Checked["data_allow"] = p.allow
	env.Checked["data_change"] = in.Change
	if p.diff != "" {
		env.Checked["data_diff"] = p.diff
	}
	var lines []string
	if r := strings.TrimSpace(in.Reason); r != "" {
		lines = append(lines, "Why: "+r)
	}
	if p.guarded {
		lines = append(lines, "This change gives bots more reach.")
	}
	if p.undo == nil {
		lines = append(lines, "This cannot be undone.")
	}
	if p.allow == "admin" {
		lines = append(lines, "An instance admin must allow this.")
	} else {
		lines = append(lines, "An owner of this space must allow this.")
	}
	env.Checked["_detail"] = strings.Join(lines, "\n")
	_ = k
	return envelopes.ClassAdmin
}

// approvalOf returns the approval of a tool call.
func (a *App) approvalOf(ctx context.Context, runID uuid.UUID, callID string) (*policy.Approval, error) {
	ap, err := drel.NewRepository(a.DB.Engine, policy.ApprovalMeta).Where(policy.Approvals.RunID.Eq(runID)).Where(policy.Approvals.CallID.Eq(callID)).FirstOrNil(ctx)
	if err != nil {
		return nil, err
	}
	if ap == nil {
		return nil, errors.New("this change has no card")
	}
	return ap, nil
}

func (a *App) runChange(ctx context.Context, env *agent.ToolEnv, args json.RawMessage) (agent.ToolOutput, error) {
	if msg := env.Checked["_refuse"]; msg != "" {
		return agent.ToolOutput{}, errors.New(msg)
	}
	if env.Checked["_same"] != "" {
		return agent.ToolOutput{Text: "It is already so. Nothing changed."}, nil
	}
	var in changeCall
	if err := json.Unmarshal(args, &in); err != nil {
		return agent.ToolOutput{}, err
	}
	ap, err := a.approvalOf(ctx, env.RunID, env.CallID)
	if err != nil {
		return agent.ToolOutput{}, err
	}
	if ap.Status != "allowed" {
		return agent.ToolOutput{}, errors.New("the card of this change is not allowed")
	}
	k, p, err := a.prepareChange(ctx, env, in)
	if err != nil {
		return agent.ToolOutput{}, err
	}
	// The person allowed one exact change: the values now must be the values of the card.
	var shown map[string]string
	_ = json.Unmarshal([]byte(ap.ArgsPreview), &shown)
	now := a.rowsPreview(ctx, env.SpaceID, p.rows)
	if len(now) == 0 || fmt.Sprint(sortedMap(shown)) != fmt.Sprint(sortedMap(now)) {
		return agent.ToolOutput{}, errors.New("this changed after the card, so nothing changed. Read the state again and ask again")
	}
	uid, err := uuid.Parse(ap.DecidedBy)
	if err != nil {
		return agent.ToolOutput{}, errors.New("the card names no person who allowed it")
	}
	u, err := a.Users.Get(ctx, uid)
	if err != nil || !a.mayAllow(ctx, env.SpaceID, u, p.allow) {
		return agent.ToolOutput{}, errors.New("the person who allowed the card does not have the right to make this change, so nothing changed")
	}
	prin := &auth.Principal{UserID: u.ID(), Email: u.Email, IsAdmin: u.IsAdmin, Via: "card"}
	resp, err := p.apply(prin)
	if err != nil {
		return agent.ToolOutput{}, err
	}
	if p.undo != nil {
		if ua, err := p.undo(resp); err == nil {
			a.keepUndo(ctx, env.SpaceID, ap.CardID, in.Change, ua, p.rows)
		}
	}
	_ = a.Audit.Record(ctx, audit.Actor{Kind: "bot", ID: env.BotID.String()}, &env.SpaceID, "change.apply", "card:"+ap.CardID, map[string]string{"change": in.Change, "allowed_by": u.ID().String()})
	var b strings.Builder
	b.WriteString("Changed:\n")
	for _, r := range p.rows {
		fmt.Fprintf(&b, "- %s: %s → %s\n", r.Field, r.Now, r.New)
	}
	if k.undo && p.undo != nil {
		b.WriteString("The card has Undo.")
	}
	return agent.ToolOutput{Text: a.redactFor(ctx, env.SpaceID, b.String())}, nil
}

func sortedMap(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// keepUndo stores the undo of an applied change on its card.
func (a *App) keepUndo(ctx context.Context, spaceID uuid.UUID, cardID, change string, args json.RawMessage, rows []changeRow) {
	msg, err := a.Chats.FindCard(ctx, spaceID, cardID)
	if err != nil {
		return
	}
	expect := map[string]string{}
	for _, r := range rows {
		expect[r.Field] = r.New
	}
	// An undo of another kind (restore after archive) names the kind in _kind.
	var m map[string]any
	if json.Unmarshal(args, &m) == nil {
		if k, ok := m["_kind"].(string); ok {
			change = k
			delete(m, "_kind")
			args = mustJSON(m)
		}
	}
	raw := mustJSON(undoData{Change: change, Args: args, Expect: expect})
	card := *msg.Card
	if card.Data == nil {
		card.Data = map[string]string{}
	}
	card.Data["undo"] = string(raw)
	if m2, err := a.Chats.SetCard(ctx, msg.ID(), &card); err == nil {
		a.Chats.Publish(m2.ChatID, "message", a.Agent.MessageView(ctx, m2))
	}
}

// undoChange puts back the old values of an allowed fettle_change card.
func (a *App) undoChange(ctx context.Context, user audit.Actor, spaceID uuid.UUID, msg *chats.Message) (*chats.Message, error) {
	card := *msg.Card
	var ud undoData
	if err := json.Unmarshal([]byte(card.Data["undo"]), &ud); err != nil {
		return nil, fmt.Errorf("%w: the undo of this card is not valid", agent.ErrBadAction)
	}
	k, ok := changeKinds[ud.Change]
	if !ok {
		return nil, fmt.Errorf("%w: the change %s is not known", agent.ErrBadAction, ud.Change)
	}
	uid, err := uuid.Parse(user.ID)
	if err != nil {
		return nil, err
	}
	u, err := a.Users.Get(ctx, uid)
	if err != nil {
		return nil, err
	}
	allow := card.Data["allow"]
	if allow == "" {
		allow = k.allow
	}
	if !a.mayAllow(ctx, spaceID, u, allow) {
		return nil, fmt.Errorf("%w: only a person who can make this change can undo it", agent.ErrBadAction)
	}
	botID, _ := uuid.Parse(msg.AuthorID)
	c := &chg{a: a, ctx: ctx, spaceID: spaceID, botID: botID}
	p, err := k.prep(c, ud.Args)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", agent.ErrBadAction, err)
	}
	if len(p.rows) == 0 {
		return nil, fmt.Errorf("%w: the old values are back already", agent.ErrBadAction)
	}
	for _, r := range p.rows {
		if want, ok := ud.Expect[r.Field]; ok && want != r.Now {
			return nil, fmt.Errorf("%w: %s changed after this card (it is %s now), so Undo does nothing", agent.ErrBadAction, r.Field, r.Now)
		}
	}
	prin := &auth.Principal{UserID: u.ID(), Email: u.Email, IsAdmin: u.IsAdmin, Via: "card"}
	if _, err := p.apply(prin); err != nil {
		return nil, err
	}
	card.Data["undone"] = "true"
	card.Answer = strings.TrimSpace(card.Answer + " · Undone")
	out, err := a.Chats.SetCard(ctx, msg.ID(), &card)
	if err != nil {
		return nil, err
	}
	if err := a.Audit.Record(ctx, user, &spaceID, "change.undo", "card:"+card.ID, map[string]string{"change": ud.Change}); err != nil {
		return nil, err
	}
	a.Chats.Publish(out.ChatID, "message", a.Agent.MessageView(ctx, out))
	return out, nil
}

// getChanges is fettle_get with what changes.
func getChanges(g *getCall) (any, error) {
	if id := strings.TrimSpace(g.in.ID); id != "" {
		k, ok := changeKinds[id]
		if !ok {
			return nil, fmt.Errorf("the change %q is not known", id)
		}
		return map[string]any{"change": id, "doc": k.doc, "allow": k.allow, "undo": k.undo, "args_schema": json.RawMessage(k.schema)}, nil
	}
	names := make([]string, 0, len(changeKinds))
	for n := range changeKinds {
		names = append(names, n)
	}
	sort.Strings(names)
	list := make([]map[string]any, 0, len(names))
	for _, n := range names {
		list = append(list, map[string]any{"change": n, "doc": changeKinds[n].doc, "undo": changeKinds[n].undo})
	}
	return map[string]any{"changes": list, "note": "Read the args schema of one change with id. Then ask with fettle_change."}, nil
}

// registerChangeTool adds fettle_change and its Undo.
func (a *App) registerChangeTool() {
	getKinds["changes"] = getKind{doc: "The changes that fettle_change can ask for. With id (a change), the schema of its args.", run: getChanges}
	a.Agent.UndoChange = a.undoChange
	a.Agent.Tools.Add(agent.Tool{
		Name:        "fettle_change",
		Description: "Ask to change Fettle: a setting, a model role, a provider, a connector, a rule, a bot, a routine, a skill of a bot or a zone. A card shows each value now and its new value, and nothing changes before an owner allows it. Read the state with fettle_get first, and the kinds and their args with fettle_get what changes. Never put a key, a password or a token in args.",
		Class:       envelopes.ClassAdmin,
		HardAsk:     true,
		NoSubagent:  true,
		OwnPreview:  true,
		Schema:      json.RawMessage(`{"type":"object","properties":{"change":{"type":"string","maxLength":40},"args":{"type":"object"},"reason":{"type":"string","maxLength":500,"description":"Why, in one sentence, for the card."}},"required":["change","args"],"additionalProperties":false}`),
		ClassOf:     a.changeClassOf,
		Run:         a.runChange,
	})
}

// ApplyChangeKind prepares and applies one change kind at once as u, without a card, and
// returns the rows, and the kind and args of its undo (empty without undo). Tests use it to
// check each kind against the state that its route makes.
func (a *App) ApplyChangeKind(ctx context.Context, spaceID, botID uuid.UUID, u *auth.User, kind string, args json.RawMessage) ([]string, string, json.RawMessage, error) {
	k, ok := changeKinds[kind]
	if !ok {
		return nil, "", nil, fmt.Errorf("the change %q is not known", kind)
	}
	p, err := k.prep(&chg{a: a, ctx: ctx, spaceID: spaceID, botID: botID}, args)
	if err != nil {
		return nil, "", nil, err
	}
	var rows []string
	for _, r := range p.rows {
		rows = append(rows, r.Field+": "+r.Now+" → "+r.New)
	}
	if len(p.rows) == 0 {
		return nil, "", nil, nil
	}
	resp, err := p.apply(&auth.Principal{UserID: u.ID(), Email: u.Email, IsAdmin: u.IsAdmin, Via: "test"})
	if err != nil || p.undo == nil {
		return rows, "", nil, err
	}
	ua, err := p.undo(resp)
	if err != nil {
		return rows, "", nil, err
	}
	var m map[string]any
	if json.Unmarshal(ua, &m) == nil {
		if uk, ok := m["_kind"].(string); ok {
			delete(m, "_kind")
			return rows, uk, mustJSON(m), nil
		}
	}
	return rows, kind, ua, nil
}

// ChangeKinds returns the names and the args schemas of the change kinds.
func ChangeKinds() map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for n, k := range changeKinds {
		out[n] = json.RawMessage(k.schema)
	}
	return out
}
