package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/alternayte/fettle/internal/agent"
	"github.com/alternayte/fettle/internal/auth"
	"github.com/alternayte/fettle/internal/envelopes"
	"github.com/alternayte/fettle/internal/runs"
)

// Limits of fettle_get and fettle_test (docs/specs/self-inspect.md).
const (
	selfGetDefault   = 20
	selfGetMax       = 100
	selfEventDataMax = 1024
	selfTestsPerRun  = 5
)

// RunWho is the person of the work of a run, whose rights a bot's reads and tests use.
type RunWho struct {
	SpaceID uuid.UUID
	BotID   uuid.UUID
	RunID   uuid.UUID
	// User is nil when no person started the work (a routine or a webhook).
	User *auth.User
	Role string
}

// runWho finds the person who started the work of an envelope, and their role in the space.
func (a *App) runWho(ctx context.Context, env *agent.ToolEnv) RunWho {
	w := RunWho{SpaceID: env.SpaceID, BotID: env.BotID, RunID: env.RunID}
	_, u := a.requesterIsAdmin(ctx, env.SpaceID, env.EnvelopeID)
	if u == nil {
		return w
	}
	role, err := a.Spaces.Role(ctx, env.SpaceID, u.ID())
	if err != nil {
		return w
	}
	w.User, w.Role = u, role
	return w
}

// principal returns the caller that the reads of w use. Work that no person started reads as
// an owner of the space, but fettle_get limits it to the bot's own things.
func (a *App) principal(ctx context.Context, w RunWho) (*auth.Principal, error) {
	if w.User != nil {
		return &auth.Principal{UserID: w.User.ID(), Email: w.User.Email, IsAdmin: w.User.IsAdmin, Via: "bot_run"}, nil
	}
	rows, err := a.DB.Engine.Query(ctx, `SELECT user_id FROM space_members WHERE space_id = $1 AND role = 'owner' ORDER BY created_at LIMIT 1`, w.SpaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, errors.New("the space has no owner")
	}
	var id uuid.UUID
	if err := rows.Scan(&id); err != nil {
		return nil, err
	}
	return &auth.Principal{UserID: id, Via: "bot_run"}, nil
}

// selfAPI is the API of this server without the sign-in, for the reads and tests of bots.
// The caller is in the request context, so each route checks its own rights as for a person.
func (a *App) selfAPI() http.Handler {
	a.selfAPIOnce.Do(func() {
		r := chi.NewRouter()
		r.Group(func(g chi.Router) {
			g.Use(a.spaceGuard)
			a.registerAPI(humachi.New(g, apiConfig(a.Cfg.Version)))
		})
		a.selfAPIHandler = r
	})
	return a.selfAPIHandler
}

// RouteError is a refusal or an error of an API route that a bot called.
type RouteError struct {
	Status int
	Detail string
}

func (e *RouteError) Error() string {
	switch e.Status {
	case http.StatusForbidden:
		return "Refused: " + e.Detail + " The person who started this work does not have this right."
	case http.StatusNotFound:
		return "Not found: " + e.Detail
	}
	return e.Detail
}

// callAPI calls one route of the API as p. path starts after /api/v1.
func (a *App) callAPI(ctx context.Context, p *auth.Principal, method, path string, q url.Values, body any) (json.RawMessage, error) {
	var r *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	} else {
		r = bytes.NewReader(nil)
	}
	u := APIPrefix + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	// A call from inside a request must not reuse the route context of that request.
	ctx = context.WithValue(ctx, chi.RouteCtxKey, (*chi.Context)(nil))
	req := httptest.NewRequestWithContext(auth.WithPrincipal(ctx, p), method, u, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	a.selfAPI().ServeHTTP(rec, req)
	out := rec.Body.Bytes()
	if rec.Code/100 != 2 {
		var e struct {
			Detail string `json:"detail"`
			Title  string `json:"title"`
		}
		_ = json.Unmarshal(out, &e)
		if e.Detail == "" {
			e.Detail = e.Title
		}
		if e.Detail == "" {
			e.Detail = http.StatusText(rec.Code)
		}
		return nil, &RouteError{Status: rec.Code, Detail: e.Detail}
	}
	if len(bytes.TrimSpace(out)) == 0 {
		out = []byte("{}")
	}
	return out, nil
}

// GetArgs are the arguments of fettle_get.
type GetArgs struct {
	What  string `json:"what"`
	ID    string `json:"id"`
	Query string `json:"query"`
	Bot   string `json:"bot"`
	Limit int    `json:"limit"`
}

// getCall is one fettle_get call.
type getCall struct {
	a     *App
	ctx   context.Context
	who   RunWho
	p     *auth.Principal
	in    GetArgs
	limit int
	// untrusted is set when the result holds outside content (§11.3).
	untrusted bool
}

func (g *getCall) sp(format string, args ...any) string {
	return "/spaces/" + g.who.SpaceID.String() + fmt.Sprintf(format, args...)
}

func (g *getCall) get(path string, q url.Values) (any, error) {
	raw, err := g.a.callAPI(g.ctx, g.p, http.MethodGet, path, q, nil)
	if err != nil {
		return nil, err
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	return v, nil
}

// own reports whether the work has no person, so that only the bot's own things are open.
func (g *getCall) own() bool { return g.who.User == nil }

// botID resolves a bot name or ID; empty gives nil.
func (g *getCall) botID(s string) (*uuid.UUID, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	if id, err := uuid.Parse(s); err == nil {
		return &id, nil
	}
	b, err := g.a.Bots.ByName(g.ctx, g.who.SpaceID, s)
	if err != nil {
		return nil, fmt.Errorf("no bot is named %q", s)
	}
	id := b.ID()
	return &id, nil
}

// getKind is one value of what.
type getKind struct {
	doc string
	// own marks a read that work without a person may do, limited to the bot itself.
	own bool
	run func(g *getCall) (any, error)
}

var getKinds map[string]getKind

func init() {
	getKinds = map[string]getKind{
		"settings": {doc: "The space settings with values, defaults and revisions; for an instance admin also the server settings. With id (a key), the history of one setting.", run: getSettings},
		"models":   {doc: "The model providers (no keys) and the targets of each role, for the space or for one bot (bot).", run: getModels},
		"connectors": {doc: "The connectors with their accounts and tools.", run: func(g *getCall) (any, error) {
			return g.get(g.sp("/connectors"), nil)
		}},
		"web_search": {doc: "The web search provider (no key).", run: func(g *getCall) (any, error) {
			return g.get(g.sp("/web-search"), nil)
		}},
		"zones": {doc: "The zones with network, hosts, grants and computers, and the computer providers.", run: func(g *getCall) (any, error) {
			return g.both("zones", g.sp("/zones"), "providers", g.sp("/computer-providers"))
		}},
		"bots":     {doc: "The bots. With id (a name or an ID), one bot with its instructions and their versions.", own: true, run: getBots},
		"routines": {doc: "The routines with schedule and state, and the last 5 runs of each. bot filters by bot.", own: true, run: getRoutines},
		"skills":   {doc: "The skill library. With id (a name or an ID), one skill with its versions.", own: true, run: getSkills},
		"policy": {doc: "The approval mode and the rules.", run: func(g *getCall) (any, error) {
			return g.get(g.sp("/policy"), nil)
		}},
		"vault": {doc: "The vault items without values.", run: func(g *getCall) (any, error) {
			return g.get(g.sp("/vault"), nil)
		}},
		"usage": {doc: "The cost view. query is the grouping: run, bot, zone, step, role, model, day (default) or month.", run: func(g *getCall) (any, error) {
			q := url.Values{}
			if s := strings.TrimSpace(g.in.Query); s != "" {
				q.Set("by", s)
			}
			return g.get(g.sp("/usage"), q)
		}},
		"runs":  {doc: "The last runs, newest first, with state, step, cost, duration and the error of a failed run. bot filters by bot, query by state (for example failed).", own: true, run: getRuns},
		"run":   {doc: "One run by id: its line, its timings and its last events (limit). A run of you or of a bot of your zone has the data of each event.", own: true, run: getRun},
		"audit": {doc: "The last audit entries. query filters by action, for example settings.set.", run: getAudit},
		"logs":  {doc: "The last log records of the server (instance admins). query filters by words, for example error or a run ID.", run: getLogs},
	}
}

func (g *getCall) both(k1, p1, k2, p2 string) (any, error) {
	v1, err := g.get(p1, nil)
	if err != nil {
		return nil, err
	}
	v2, err := g.get(p2, nil)
	if err != nil {
		return nil, err
	}
	return map[string]any{k1: v1, k2: v2}, nil
}

func getSettings(g *getCall) (any, error) {
	if k := strings.TrimSpace(g.in.ID); k != "" {
		return g.get(g.sp("/settings/%s/history", url.PathEscape(k)), nil)
	}
	space, err := g.get(g.sp("/settings"), nil)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"space": space}
	if g.p.IsAdmin {
		inst, err := g.get("/admin/settings", nil)
		if err != nil {
			return nil, err
		}
		out["server"] = inst
	}
	return out, nil
}

func getModels(g *getCall) (any, error) {
	providers, err := g.get(g.sp("/model-providers"), nil)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	id, err := g.botID(g.in.Bot)
	if err != nil {
		return nil, err
	}
	if id != nil {
		q.Set("bot", id.String())
	}
	roles, err := g.get(g.sp("/model-roles"), q)
	if err != nil {
		return nil, err
	}
	return map[string]any{"providers": providers, "roles": roles}, nil
}

func getBots(g *getCall) (any, error) {
	ref := g.in.ID
	if g.own() {
		ref = g.who.BotID.String()
	}
	id, err := g.botID(ref)
	if err != nil {
		return nil, err
	}
	if id == nil {
		return g.get(g.sp("/bots"), nil)
	}
	return g.both("bot", g.sp("/bots/%s", id), "instructions", g.sp("/bots/%s/instructions", id))
}

func getRoutines(g *getCall) (any, error) {
	ref := g.in.Bot
	if g.own() {
		ref = g.who.BotID.String()
	}
	q := url.Values{}
	id, err := g.botID(ref)
	if err != nil {
		return nil, err
	}
	if id != nil {
		q.Set("bot", id.String())
	}
	v, err := g.get(g.sp("/routines"), q)
	if err != nil {
		return nil, err
	}
	m, _ := v.(map[string]any)
	list, _ := m["routines"].([]any)
	if len(list) > g.limit {
		list = list[:g.limit]
	}
	for _, x := range list {
		rt, _ := x.(map[string]any)
		rid, _ := rt["id"].(string)
		if rid == "" {
			continue
		}
		rv, err := g.get(g.sp("/routines/%s/runs", rid), nil)
		if err != nil {
			continue
		}
		rm, _ := rv.(map[string]any)
		for k, val := range rm {
			if arr, ok := val.([]any); ok && len(arr) > 5 {
				rm[k] = arr[:5]
			}
		}
		rt["last_runs"] = rm
	}
	return v, nil
}

func getSkills(g *getCall) (any, error) {
	ref := strings.TrimSpace(g.in.ID)
	if ref != "" {
		id, err := uuid.Parse(ref)
		if err != nil {
			sk, err := g.a.Skills.ByName(g.ctx, g.who.SpaceID, ref)
			if err != nil {
				return nil, fmt.Errorf("no skill is named %q", ref)
			}
			id = sk.ID()
		}
		if g.own() {
			mine, err := g.a.Skills.ForBot(g.ctx, g.who.SpaceID, g.who.BotID)
			if err != nil {
				return nil, err
			}
			ok := false
			for _, s := range mine {
				ok = ok || s.ID() == id
			}
			if !ok {
				return nil, errOwnOnly
			}
		}
		return g.get(g.sp("/skills/%s", id), nil)
	}
	v, err := g.get(g.sp("/skills"), nil)
	if err != nil || !g.own() {
		return v, err
	}
	mine, err := g.a.Skills.ForBot(g.ctx, g.who.SpaceID, g.who.BotID)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, s := range mine {
		names[s.Name] = true
	}
	m, _ := v.(map[string]any)
	list, _ := m["skills"].([]any)
	kept := []any{}
	for _, x := range list {
		if s, _ := x.(map[string]any); s != nil && names[fmt.Sprint(s["name"])] {
			kept = append(kept, x)
		}
	}
	m["skills"] = kept
	return m, nil
}

var errOwnOnly = errors.New("no person started this work, so you can read only your own setup, runs, routines and skills")

func getRuns(g *getCall) (any, error) {
	ref := g.in.Bot
	if g.own() {
		ref = g.who.BotID.String()
	}
	q := url.Values{"limit": {fmt.Sprint(selfGetMax)}}
	id, err := g.botID(ref)
	if err != nil {
		return nil, err
	}
	if id != nil {
		q.Set("bot", id.String())
	}
	v, err := g.get(g.sp("/runs"), q)
	if err != nil {
		return nil, err
	}
	m, _ := v.(map[string]any)
	list, _ := m["runs"].([]any)
	state := strings.ToLower(strings.TrimSpace(g.in.Query))
	kept := []any{}
	for _, x := range list {
		r, _ := x.(map[string]any)
		line, _ := r["line"].(map[string]any)
		st, _ := line["state"].(string)
		if state != "" && st != state {
			continue
		}
		delete(r, "events")
		if st == "failed" {
			if rid, err := uuid.Parse(fmt.Sprint(line["run_id"])); err == nil {
				if e := g.a.runError(g.ctx, rid); e != "" {
					r["error"] = e
				}
			}
		}
		kept = append(kept, r)
		if len(kept) == g.limit {
			break
		}
	}
	m["runs"] = kept
	return m, nil
}

// runError returns the error of a failed run from its run_finished event.
func (a *App) runError(ctx context.Context, runID uuid.UUID) string {
	rows, err := a.DB.Engine.Query(ctx, `SELECT data FROM run_events WHERE run_id = $1 AND type = 'run_finished' ORDER BY seq DESC LIMIT 1`, runID)
	if err != nil {
		return ""
	}
	defer rows.Close()
	if !rows.Next() {
		return ""
	}
	var data string
	if rows.Scan(&data) != nil {
		return ""
	}
	var ev struct{ Summary, Error string }
	_ = json.Unmarshal([]byte(data), &ev)
	msg := ev.Error
	if msg == "" {
		msg = ev.Summary
	}
	if r := []rune(msg); len(r) > 500 {
		msg = string(r[:500]) + "…"
	}
	return msg
}

// runEvent is one event of a run as fettle_get shows it.
type runEvent struct {
	Seq        int64  `json:"seq"`
	At         string `json:"at"`
	Type       string `json:"type"`
	Tool       string `json:"tool,omitempty"`
	Error      string `json:"error,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
	Data       string `json:"data,omitempty"`
}

func getRun(g *getCall) (any, error) {
	rid, err := uuid.Parse(strings.TrimSpace(g.in.ID))
	if err != nil {
		return nil, errors.New("give the run ID as id; fettle_get with runs lists them")
	}
	r, err := g.a.Runs.Get(g.ctx, g.who.SpaceID, rid)
	if err != nil {
		return nil, fmt.Errorf("no run %s in this space", rid)
	}
	if g.own() && r.BotID != g.who.BotID {
		return nil, errOwnOnly
	}
	v, err := g.get(g.sp("/runs/%s", rid), nil)
	if err != nil {
		return nil, err
	}
	m, _ := v.(map[string]any)
	// A bot reads the event data only of its own runs and of runs of a bot in its zone: a
	// journal holds what a bot read with the logins of its zone (SI-04).
	withData := r.BotID == g.who.BotID
	if !withData {
		me, err1 := g.a.Bots.Get(g.ctx, g.who.SpaceID, g.who.BotID)
		other, err2 := g.a.Bots.Get(g.ctx, g.who.SpaceID, r.BotID)
		withData = err1 == nil && err2 == nil && me.ZoneID != nil && other.ZoneID != nil && *me.ZoneID == *other.ZoneID
	}
	evs, _ := m["events"].([]any)
	total := len(evs)
	if len(evs) > g.limit {
		evs = evs[len(evs)-g.limit:]
	}
	out := make([]runEvent, 0, len(evs))
	for _, x := range evs {
		e, _ := x.(map[string]any)
		ev := runEvent{Type: fmt.Sprint(e["type"]), At: fmt.Sprint(e["at"])}
		if n, ok := e["seq"].(float64); ok {
			ev.Seq = int64(n)
		}
		if d, ok := e["data"].(map[string]any); ok {
			if s, ok := d["tool"].(string); ok {
				ev.Tool = s
			}
			if s, ok := d["error"].(string); ok {
				ev.Error = cut(s, 500)
			}
			if n, ok := d["duration_ms"].(float64); ok {
				ev.DurationMS = int64(n)
			}
		}
		if withData {
			b, _ := json.Marshal(e["data"])
			ev.Data = cut(string(b), selfEventDataMax)
			g.untrusted = true
		}
		out = append(out, ev)
	}
	m["events"] = out
	m["events_total"] = total
	if !withData {
		m["note"] = "The run is of a bot in another zone, so the events have no data."
	}
	return m, nil
}

func getAudit(g *getCall) (any, error) {
	q := url.Values{"limit": {fmt.Sprint(g.limit)}}
	if s := strings.TrimSpace(g.in.Query); s != "" {
		q.Set("action", s)
	}
	return g.get(g.sp("/audit"), q)
}

func getLogs(g *getCall) (any, error) {
	if !g.p.IsAdmin {
		return nil, &RouteError{Status: http.StatusForbidden, Detail: "Only an instance admin can read the log of the server."}
	}
	g.untrusted = true
	recs := g.a.Logs.Last(g.limit, g.in.Query)
	out := make([]json.RawMessage, 0, len(recs))
	for _, r := range recs {
		if json.Valid([]byte(r)) {
			out = append(out, json.RawMessage(r))
		} else {
			b, _ := json.Marshal(r)
			out = append(out, b)
		}
	}
	return map[string]any{"records": out}, nil
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s[:n])
	return string(r[:len(r)-1]) + "…"
}

// dropLast4 removes the last characters of keys and vault values that the UI views show
// (last4, key_last4): no part of a secret enters a model context (SI-01).
func dropLast4(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			if strings.Contains(k, "last4") {
				delete(t, k)
				continue
			}
			t[k] = dropLast4(x)
		}
	case []any:
		for i, x := range t {
			t[i] = dropLast4(x)
		}
	}
	return v
}

// trimLists cuts each list at the top two levels of v to limit rows, and says so.
func trimLists(v any, limit int) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	for k, x := range m {
		switch t := x.(type) {
		case []any:
			if len(t) > limit {
				m[k] = t[:limit]
				m[k+"_note"] = fmt.Sprintf("Showing %d of %d. Ask with a larger limit (at most %d).", limit, len(t), selfGetMax)
			}
		case map[string]any:
			m[k] = trimLists(t, limit)
		}
	}
	return m
}

// SelfGet runs fettle_get for the person of a run. It returns the JSON text and whether it
// holds outside content.
func (a *App) SelfGet(ctx context.Context, who RunWho, in GetArgs) (string, bool, error) {
	what := strings.TrimSpace(in.What)
	if what == "" {
		names := make([]string, 0, len(getKinds))
		for n := range getKinds {
			names = append(names, n)
		}
		sort.Strings(names)
		var b strings.Builder
		b.WriteString("Call fettle_get with what set to one of these:\n")
		for _, n := range names {
			fmt.Fprintf(&b, "- %s: %s\n", n, getKinds[n].doc)
		}
		if who.User == nil {
			b.WriteString("No person started this work, so only bots, routines, skills, runs and run, for your own things, work.\n")
		}
		return b.String(), false, nil
	}
	k, ok := getKinds[what]
	if !ok {
		return "", false, fmt.Errorf("what %q is not known; call fettle_get with no arguments for the list", what)
	}
	if who.User == nil && !k.own {
		return "", false, errOwnOnly
	}
	p, err := a.principal(ctx, who)
	if err != nil {
		return "", false, err
	}
	limit := in.Limit
	if limit <= 0 {
		limit = selfGetDefault
	}
	if limit > selfGetMax {
		limit = selfGetMax
	}
	g := &getCall{a: a, ctx: ctx, who: who, p: p, in: in, limit: limit}
	v, err := k.run(g)
	if err != nil {
		return "", false, err
	}
	if what != "run" && what != "logs" {
		v = trimLists(v, limit)
	}
	v = dropLast4(v)
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", false, err
	}
	return a.redactFor(ctx, who.SpaceID, string(b)), g.untrusted, nil
}

// TestArgs are the arguments of fettle_test.
type TestArgs struct {
	Target string `json:"target"`
	ID     string `json:"id"`
	Model  string `json:"model"`
}

// SelfTest runs fettle_test for the person of a run.
func (a *App) SelfTest(ctx context.Context, who RunWho, in TestArgs) (string, error) {
	if who.User == nil {
		return "", errors.New("no person started this work, so you cannot run tests; tell the person what to test")
	}
	if n, err := a.testsInRun(ctx, who.RunID); err == nil && n > selfTestsPerRun {
		return "", fmt.Errorf("this work already ran %d tests; tell the person what you found", selfTestsPerRun)
	}
	p, err := a.principal(ctx, who)
	if err != nil {
		return "", err
	}
	sp := "/spaces/" + who.SpaceID.String()
	var raw json.RawMessage
	switch strings.TrimSpace(in.Target) {
	case "model_provider":
		pid, err := a.providerRef(ctx, who.SpaceID, in.ID)
		if err != nil {
			return "", err
		}
		raw, err = a.callAPI(ctx, p, http.MethodPost, sp+"/model-providers/"+pid.String()+"/test", nil, map[string]string{"model": strings.TrimSpace(in.Model)})
		if err != nil {
			return "", err
		}
	case "connector":
		cid, account, err := a.connectorRef(ctx, who.SpaceID, in.ID)
		if err != nil {
			return "", err
		}
		raw, err = a.callAPI(ctx, p, http.MethodPost, sp+"/connectors/"+cid.String()+"/test", nil, map[string]string{"account_id": account.String(), "bot_id": who.BotID.String()})
		if err != nil {
			return "", err
		}
	case "web_search":
		raw, err = a.callAPI(ctx, p, http.MethodPost, sp+"/web-search/test", nil, map[string]string{})
		if err != nil {
			return "", err
		}
	case "computer", "network":
		zid, err := a.zoneRef(ctx, who, in.ID)
		if err != nil {
			return "", err
		}
		path := sp + "/zones/" + zid.String() + "/computer/test"
		if in.Target == "network" {
			path = sp + "/zones/" + zid.String() + "/computer/network-check"
		}
		raw, err = a.callAPI(ctx, p, http.MethodPost, path, nil, map[string]string{})
		if err != nil {
			return "", err
		}
	case "doctor":
		raw, err = a.callAPI(ctx, p, http.MethodGet, "/admin/diagnostics", nil, nil)
		if err != nil {
			return "", err
		}
		var out struct {
			Checks []Check `json:"checks"`
		}
		if json.Unmarshal(raw, &out) == nil {
			a.storeDoctor(out.Checks)
		}
	default:
		return "", errors.New("target must be model_provider, connector, web_search, computer, network or doctor")
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(dropLast4(v), "", "  ")
	if err != nil {
		return "", err
	}
	return a.redactFor(ctx, who.SpaceID, string(b)), nil
}

// testsInRun counts the fettle_test calls of a run, this one included.
func (a *App) testsInRun(ctx context.Context, runID uuid.UUID) (int, error) {
	evs, err := a.Journal.Page(ctx, runID, 0, 10000)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range evs {
		if e.Type != runs.EvToolIntent {
			continue
		}
		var d struct{ Tool string }
		if json.Unmarshal([]byte(e.Data), &d) == nil && d.Tool == "fettle_test" {
			n++
		}
	}
	return n, nil
}

// storeDoctor keeps a new doctor result for fettle_status.
func (a *App) storeDoctor(checks []Check) {
	c := &a.selfDoctor
	c.mu.Lock()
	defer c.mu.Unlock()
	c.checks, c.at = checks, time.Now()
}

func (a *App) providerRef(ctx context.Context, spaceID uuid.UUID, ref string) (uuid.UUID, error) {
	ps, err := a.Models.List(ctx, spaceID)
	if err != nil {
		return uuid.Nil, err
	}
	ref = strings.TrimSpace(ref)
	var names []string
	for _, p := range ps {
		if p.ID().String() == ref || strings.EqualFold(p.Name, ref) || (ref == "" && len(ps) == 1) {
			return p.ID(), nil
		}
		names = append(names, p.Name)
	}
	if len(ps) == 0 {
		return uuid.Nil, errors.New("the space has no model provider; the person adds one in /settings/models")
	}
	return uuid.Nil, fmt.Errorf("give id: one of %s", strings.Join(names, ", "))
}

func (a *App) connectorRef(ctx context.Context, spaceID uuid.UUID, ref string) (uuid.UUID, uuid.UUID, error) {
	cs, err := a.Connectors.List(ctx, spaceID)
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	ref = strings.TrimSpace(ref)
	var names []string
	for _, c := range cs {
		names = append(names, c.Name)
		if c.ID().String() != ref && !strings.EqualFold(c.Name, ref) {
			continue
		}
		accs, err := a.Connectors.Accounts(ctx, c.ID())
		if err != nil {
			return uuid.Nil, uuid.Nil, err
		}
		if len(accs) == 0 {
			return uuid.Nil, uuid.Nil, fmt.Errorf("the connector %s has no account; the person adds one in /settings/connectors", c.Name)
		}
		return c.ID(), accs[0].ID(), nil
	}
	if len(cs) == 0 {
		return uuid.Nil, uuid.Nil, errors.New("the space has no connector")
	}
	return uuid.Nil, uuid.Nil, fmt.Errorf("give id: one of %s", strings.Join(names, ", "))
}

// zoneRef resolves a zone name or ID; empty is the zone of the bot.
func (a *App) zoneRef(ctx context.Context, who RunWho, ref string) (uuid.UUID, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		b, err := a.Bots.Get(ctx, who.SpaceID, who.BotID)
		if err != nil {
			return uuid.Nil, err
		}
		if b.ZoneID == nil {
			return uuid.Nil, errors.New("you have no zone; give id")
		}
		return *b.ZoneID, nil
	}
	zs, err := a.Zones.List(ctx, who.SpaceID)
	if err != nil {
		return uuid.Nil, err
	}
	var names []string
	for _, z := range zs {
		if z.ID().String() == ref || strings.EqualFold(z.Name, ref) {
			return z.ID(), nil
		}
		names = append(names, z.Name)
	}
	return uuid.Nil, fmt.Errorf("give id: one of %s", strings.Join(names, ", "))
}

// registerSelfInspect adds fettle_get and fettle_test.
func (a *App) registerSelfInspect() {
	r := a.Agent.Tools
	r.Add(agent.Tool{
		Name:        "fettle_get",
		Description: "Read Fettle as the person who started this work can read it in the UI: settings, models, connectors, web search, zones, bots, routines, skills, policy, vault (no values), usage, runs, one run with its events, the audit log and the server log. With no arguments, list the values of what. It never shows keys or vault values.",
		Class:       envelopes.ClassRead,
		Schema:      json.RawMessage(`{"type":"object","properties":{"what":{"type":"string","maxLength":40},"id":{"type":"string","maxLength":200,"description":"A name or an ID, as the value of what says."},"query":{"type":"string","maxLength":200},"bot":{"type":"string","maxLength":100,"description":"A bot name or ID, to filter."},"limit":{"type":"integer","minimum":1,"maximum":100}},"additionalProperties":false}`),
		Run: func(ctx context.Context, env *agent.ToolEnv, args json.RawMessage) (agent.ToolOutput, error) {
			var in GetArgs
			if len(args) > 0 {
				if err := json.Unmarshal(args, &in); err != nil {
					return agent.ToolOutput{}, err
				}
			}
			text, untrusted, err := a.SelfGet(ctx, a.runWho(ctx, env), in)
			if err != nil {
				return agent.ToolOutput{}, err
			}
			return agent.ToolOutput{Text: text, Origin: agent.OriginTool, Untrusted: untrusted}, nil
		},
	})
	r.Add(agent.Tool{
		Name:        "fettle_test",
		Description: "Run a test of a Settings page with the rights of the person who started this work: model_provider (id: the provider, model: optional), connector (id), web_search, computer or network (id: a zone, default yours), or doctor (instance admins). A test can start a computer or cost one model call. At most 5 tests in one piece of work.",
		Class:       envelopes.ClassWriteLocal,
		NoSubagent:  true,
		Schema:      json.RawMessage(`{"type":"object","properties":{"target":{"type":"string","enum":["model_provider","connector","web_search","computer","network","doctor"]},"id":{"type":"string","maxLength":200},"model":{"type":"string","maxLength":200}},"required":["target"],"additionalProperties":false}`),
		Run: func(ctx context.Context, env *agent.ToolEnv, args json.RawMessage) (agent.ToolOutput, error) {
			var in TestArgs
			if err := json.Unmarshal(args, &in); err != nil {
				return agent.ToolOutput{}, err
			}
			text, err := a.SelfTest(ctx, a.runWho(ctx, env), in)
			if err != nil {
				return agent.ToolOutput{}, err
			}
			return agent.ToolOutput{Text: text, Origin: agent.OriginTool}, nil
		},
	})
}
