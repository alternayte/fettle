package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"

	"github.com/alternayte/fettle/internal/agent"
	"github.com/alternayte/fettle/internal/audit"
	"github.com/alternayte/fettle/internal/chats"
	"github.com/alternayte/fettle/internal/envelopes"
	"github.com/alternayte/fettle/internal/learning"
	"github.com/alternayte/fettle/internal/skills"
)

// Skills that a bot writes (docs/specs/bot-written-skills.md): propose_skill posts a patch
// card with the new skill or the diff of a new version, and an owner applies it.

// Limits of a skill from a chat.
const (
	proposedBodyMax  = 16 << 10
	proposedFilesMax = 5
	proposedTotalMax = 64 << 10
)

var proposedName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

type proposedFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

type proposeArgs struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Body        string         `json:"body"`
	Files       []proposedFile `json:"files,omitempty"`
	Reason      string         `json:"reason,omitempty"`
	Assign      bool           `json:"assign,omitempty"`
}

const proposeSchema = `{"type":"object","properties":{
"name":{"type":"string","maxLength":63,"description":"Lowercase letters, digits and hyphens. A name in the library proposes a new version of that skill."},
"description":{"type":"string","maxLength":300,"description":"When to use the skill, in one sentence."},
"body":{"type":"string","maxLength":16384,"description":"The text of SKILL.md after the frontmatter: the steps, in Markdown."},
"files":{"type":"array","maxItems":5,"items":{"type":"object","properties":{"path":{"type":"string","maxLength":200},"content":{"type":"string"}},"required":["path","content"],"additionalProperties":false}},
"reason":{"type":"string","maxLength":500,"description":"What the person asked for, for the card."},
"assign":{"type":"boolean","description":"Give the new skill to you when the owner applies it."}},
"required":["name","description","body"],"additionalProperties":false}`

// skillMD writes SKILL.md from a name, a description and a body.
func skillMD(name, desc, body string) string {
	desc = strings.ReplaceAll(strings.TrimSpace(desc), "\n", " ")
	return "---\nname: " + name + "\ndescription: " + jsonQuote(desc) + "\n---\n\n" + strings.TrimSpace(body) + "\n"
}

// jsonQuote quotes YAML text as a JSON string, which YAML reads as the same string.
func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func (a *App) proposeSkill(ctx context.Context, env *agent.ToolEnv, raw json.RawMessage) (string, error) {
	var in proposeArgs
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("the args do not match the schema: %w", err)
	}
	if who := a.runWho(ctx, env); who.User == nil {
		return "", errors.New("no person started this work, so you cannot propose a skill")
	}
	name := strings.TrimSpace(in.Name)
	if !proposedName.MatchString(name) {
		return "", errors.New("the name must have 1 to 63 lowercase letters, digits and hyphens, and start with a letter or a digit")
	}
	if strings.TrimSpace(in.Description) == "" || strings.TrimSpace(in.Body) == "" {
		return "", errors.New("give a description and a body")
	}
	if len(in.Body) > proposedBodyMax {
		return "", fmt.Errorf("the body is longer than %d KB", proposedBodyMax>>10)
	}
	if len(in.Files) > proposedFilesMax {
		return "", fmt.Errorf("a skill from a chat has at most %d files", proposedFilesMax)
	}
	files := map[string]string{"SKILL.md": skillMD(name, in.Description, in.Body)}
	total := len(files["SKILL.md"])
	for _, f := range in.Files {
		p := path.Clean(strings.TrimSpace(f.Path))
		if p == "." || strings.HasPrefix(p, "..") || path.IsAbs(p) || p == "SKILL.md" {
			return "", fmt.Errorf("the file path %q is not valid", f.Path)
		}
		if !utf8.ValidString(f.Content) || strings.ContainsRune(f.Content, 0) {
			return "", fmt.Errorf("the file %s is not text; a skill from a chat holds text files only", p)
		}
		files[p] = f.Content
		total += len(f.Content)
	}
	if total > proposedTotalMax {
		return "", fmt.Errorf("the files are longer than %d KB in all", proposedTotalMax>>10)
	}
	b, err := a.Bots.Get(ctx, env.SpaceID, env.BotID)
	if err != nil {
		return "", err
	}
	data := map[string]string{"skill": name, "source": "bot", "bot_id": env.BotID.String(), "allow": "owner"}
	var lines []string
	if r := strings.TrimSpace(in.Reason); r != "" {
		lines = append(lines, "Why: "+r)
	}
	preview := map[string]string{"Files": fmt.Sprint(len(files)), "Proposed by": b.Name}
	title := "New skill: " + name
	sk, err := a.Skills.ByName(ctx, env.SpaceID, name)
	switch {
	case err == nil:
		if sk.Source == "skael" {
			return "", fmt.Errorf("the skill %s is managed by Skael; change it in Skael", name)
		}
		if !b.IsPrimary {
			mine, err := a.Skills.ForBot(ctx, env.SpaceID, env.BotID)
			if err != nil {
				return "", err
			}
			has := false
			for _, s := range mine {
				has = has || s.ID() == sk.ID()
			}
			if !has {
				return "", fmt.Errorf("you do not have the skill %s, so only the primary bot can propose a change of it", name)
			}
		}
		v, err := a.Skills.Version(ctx, sk, sk.CurrentVersion)
		if err != nil {
			return "", err
		}
		old, err := a.Skills.Files(ctx, sk, v)
		if err != nil {
			return "", err
		}
		// A new version keeps the files that the proposal does not name.
		next := map[string]string{}
		for p, c := range old {
			if utf8.Valid(c) {
				next[p] = string(c)
			}
		}
		for p, c := range files {
			next[p] = c
		}
		var diff strings.Builder
		names := make([]string, 0, len(files))
		for p := range files {
			names = append(names, p)
		}
		sort.Strings(names)
		for _, p := range names {
			if string(old[p]) != files[p] {
				diff.WriteString(learning.Diff(p, string(old[p]), files[p]))
			}
		}
		if diff.Len() == 0 {
			return "The skill " + name + " has this text already. Nothing to propose.", nil
		}
		if evals, err := skills.ParseEvals([]byte(next["evals.json"])); err == nil {
			text := func(md string, version int) string {
				return fmt.Sprintf("Skill %s, version %d:\n%s", name, version, md)
			}
			oldRep, err := a.Agent.EvalSkill(ctx, agent.EvalInput{SpaceID: env.SpaceID, BotID: env.BotID, Skill: name, Version: v.Version, SkillText: text(string(old["SKILL.md"]), v.Version), Evals: evals, Trials: PatchTrials})
			if err != nil {
				return "", fmt.Errorf("the evals of the current version did not run: %w", err)
			}
			newRep, err := a.Agent.EvalSkill(ctx, agent.EvalInput{SpaceID: env.SpaceID, BotID: env.BotID, Skill: name, Version: v.Version + 1, SkillText: text(next["SKILL.md"], v.Version+1), Evals: evals, Trials: PatchTrials})
			if err != nil {
				return "", fmt.Errorf("the evals of the proposal did not run: %w", err)
			}
			for i, oc := range oldRep.Cases {
				if oc.Pass && i < len(newRep.Cases) && !newRep.Cases[i].Pass {
					return "", fmt.Errorf("the eval gate refuses the proposal: case %d passed before and fails now. Change the text and propose again", oc.ID)
				}
			}
			if newRep.Score < oldRep.Score {
				return "", fmt.Errorf("the eval gate refuses the proposal: the mean score drops from %.2f to %.2f", oldRep.Score, newRep.Score)
			}
			preview["Eval score"] = fmt.Sprintf("%.2f → %.2f (%d cases, %d trials each)", oldRep.Score, newRep.Score, len(evals.Evals), PatchTrials)
		} else {
			lines = append(lines, "No evals ran: the skill has no evals.json.")
		}
		files = next
		data["skill_id"], data["base_version"], data["diff"] = sk.ID().String(), fmt.Sprint(v.Version), diff.String()
		title = "Skill change: " + name
		preview["Version"] = fmt.Sprintf("%d → %d", v.Version, v.Version+1)
	case errors.Is(err, skills.ErrNotFound):
		var diff strings.Builder
		names := make([]string, 0, len(files))
		for p := range files {
			names = append(names, p)
		}
		sort.Strings(names)
		for _, p := range names {
			diff.WriteString(learning.Diff(p, "", files[p]))
		}
		data["diff"] = diff.String()
		if in.Assign {
			data["assign"] = "true"
			preview["Given to"] = b.Name
		}
		lines = append(lines, "No evals ran: this is a new skill.")
	default:
		return "", err
	}
	if env.ReadData {
		lines = append(lines, "This run read outside content. Read the text with care.")
	}
	fj, _ := json.Marshal(files)
	data["files"] = string(fj)
	card := chats.Card{ID: uuid.NewString(), Kind: "patch", Status: "pending", Title: title, Detail: strings.Join(lines, "\n"), Preview: preview, Data: data, HardAsk: true}
	chatID := env.ChatID
	if chatID == nil {
		c, err := a.Chats.DirectFor(ctx, env.SpaceID, env.BotID)
		if err != nil {
			return "", err
		}
		id := c.ID()
		chatID = &id
	}
	msg := &chats.Message{SpaceID: env.SpaceID, ChatID: *chatID, AuthorKind: "bot", AuthorID: env.BotID.String(), Card: &card, EnvelopeID: &env.EnvelopeID}
	err = a.DB.Engine.WithTx(ctx, func(ctx context.Context) error {
		if err := a.Chats.Insert(ctx, msg, nil); err != nil {
			return err
		}
		return a.Audit.Record(ctx, audit.Actor{Kind: "bot", ID: env.BotID.String()}, &env.SpaceID, "card.post", "card:"+card.ID, map[string]string{"kind": "patch", "skill": name})
	})
	if err != nil {
		return "", err
	}
	a.Chats.Publish(*chatID, "message", a.Agent.MessageView(ctx, msg))
	return "The card " + title + " is in the chat. An owner applies or declines it; you do not wait for it.", nil
}

// applyProposedSkill saves the files of a propose_skill card as a new skill or version.
func (a *App) applyProposedSkill(ctx context.Context, user audit.Actor, spaceID uuid.UUID, card chats.Card) error {
	var files map[string]string
	if err := json.Unmarshal([]byte(card.Data["files"]), &files); err != nil {
		return fmt.Errorf("%w: the files of the card are not valid", agent.ErrBadAction)
	}
	if id, err := uuid.Parse(card.Data["skill_id"]); err == nil {
		sk, err := a.Skills.Get(ctx, spaceID, id)
		if err != nil {
			return err
		}
		if fmt.Sprint(sk.CurrentVersion) != card.Data["base_version"] {
			return fmt.Errorf("%w: the skill changed after the card, so nothing is saved. Ask the bot again", agent.ErrBadAction)
		}
	} else if _, err := a.Skills.ByName(ctx, spaceID, card.Data["skill"]); err == nil {
		return fmt.Errorf("%w: a skill named %s exists now, so nothing is saved. Ask the bot again", agent.ErrBadAction, card.Data["skill"])
	}
	raw := skills.Files{}
	for p, c := range files {
		raw[p] = []byte(c)
	}
	sk, _, err := a.Skills.Store(ctx, user, spaceID, raw, "local", 0)
	if err != nil {
		return err
	}
	if card.Data["assign"] == "true" {
		if bot, err := uuid.Parse(card.Data["bot_id"]); err == nil {
			return a.Skills.Assign(ctx, user, spaceID, bot, sk.ID(), true)
		}
	}
	return nil
}

// registerSkillRestore adds the route that makes an older version of a skill current.
func (a *App) registerSkillRestore(api huma.API) {
	huma.Register(api, op("restore-skill-version", http.MethodPost, "/spaces/{space}/skills/{skill}/versions/{version}/restore", "Make an older version of a skill current: save a new version with its files", "skills"), func(ctx context.Context, in *struct {
		SpacePath
		Skill   uuid.UUID `path:"skill"`
		Version int       `path:"version" minimum:"1"`
	}) (*struct{}, error) {
		p, _, err := a.ctxSpace(ctx, in.Space, true)
		if err != nil {
			return nil, err
		}
		sk, err := a.Skills.Get(ctx, in.Space, in.Skill)
		if err != nil {
			return nil, apiError(err)
		}
		if sk.Source == "skael" {
			return nil, huma.Error409Conflict("Skael manages this skill; change it in Skael")
		}
		if in.Version == sk.CurrentVersion {
			return nil, huma.Error409Conflict("this version is current")
		}
		v, err := a.Skills.Version(ctx, sk, in.Version)
		if err != nil {
			return nil, apiError(err)
		}
		files, err := a.Skills.Files(ctx, sk, v)
		if err != nil {
			return nil, err
		}
		if _, _, err := a.Skills.Store(ctx, actorOf(p), in.Space, files, sk.Source, 0); err != nil {
			return nil, huma.Error422UnprocessableEntity(err.Error())
		}
		return nil, nil
	})
}

// registerProposeSkill adds propose_skill.
func (a *App) registerProposeSkill() {
	a.Agent.ProposeSkill = a.proposeSkill
	a.Agent.Tools.Add(agent.Tool{
		Name:        "propose_skill",
		Description: "Propose a new skill, or a new version of a skill that you have, with a card that shows its text or its diff. An owner applies or declines it, and you do not wait. Use it only when the person asks to save or change how work is done, or agrees after you offer it.",
		Class:       envelopes.ClassAdmin,
		HardAsk:     true,
		NoSubagent:  true,
		Schema:      json.RawMessage(proposeSchema),
		Run: func(context.Context, *agent.ToolEnv, json.RawMessage) (agent.ToolOutput, error) {
			return agent.ToolOutput{}, errors.New("propose_skill runs in the loop")
		},
	})
}
