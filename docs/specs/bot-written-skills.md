# Skills that a bot writes

## What it does
A bot can write a skill from work that it did, or change one of its skills, when a person asks for it.
A person says "Save how you did this" or "Next time, check the totals first", and the bot proposes the skill with a card.
The card shows the text of a new skill, or the diff of a changed one. An owner selects **Apply** or **Decline**.
A bot can also propose a change of its own instructions, with a diff, through `settings-from-chat.md`.
Fettle thus gets better from a chat, not only from the Skills page.

## Decisions
- One tool `propose_skill` (class `admin`, not for sub-agents) takes `name`, `description`, `body` (the text of `SKILL.md` after the frontmatter), optional `files`, `reason` and `assign`. The run does not wait for the card — the person decides in their own time, as with `propose_bot`.
- The card is a `patch` card, the kind that the daily skill patches use (§14.3): the same diff view, **Apply** and **Decline**, and only an owner can apply — one review for each change of a skill, whoever wrote it.
- A name that is not in the library proposes a new skill, and the card shows its full text. A name that is in the library proposes a new version, and the card shows the diff to the current version.
- Each bot can propose a change of a skill that it has, and a new skill. Only the primary bot can propose a change of a skill that it does not have — a specialist changes its own way of work, not the way of other bots.
- A skill that Skael syncs cannot be changed. The tool says to change it in Skael — Skael manages those skills.
- The tool works only in a run that a person started — a routine must not grow the skill library alone.
- The tool description and the base rules say when to use it: when the person asks to save or change how work is done, or after the bot offers it in a reply and the person agrees. A bot does not call it at the end of each piece of work — a chat full of skill cards is noise.
- Limits: the name follows the skill name rule, the body is at most 16 KB, at most 5 files, text only, at most 64 KB in total — a skill from a chat is instructions, not a program.
- `propose_skill` is a hard ask: a card each time, in each mode, with no "Always allow" — a skill stays in the context of later runs, so text from a web page must not get there without a person.
- When the run read outside content before the call, the card has the line "This run read outside content. Read the text with care." (§11.3).
- A change of a skill that has `evals.json` runs the eval gate of §14.3 before the card, and the card shows the result. A patch that the gate rejects gets no card, and the tool result has the reason. A new skill, and a skill without `evals.json`, get the card with the line "No evals ran." — the gate keeps a tested skill from getting worse, and a new skill has nothing to compare.
- **Apply** saves the version with the same service function as the Skills page, and refuses when the skill got a newer version after the card, as a skill patch does.
- With `assign` true, **Apply** of a new skill also gives the skill to the bot that proposed it — the bot can use at once what it wrote.
- **Decline** records a steering signal with the reason, as a declined patch does.
- An older version stays in the history of the skill. The skill page gets **Make current** on each older version, which saves a new version with the files of the old one (a new route, for owners) — this is the undo, and no skill page has it today.
- A skill from this tool never changes instructions, approval rules, zones or grants (§14.3).
- For its own instructions, a bot uses `fettle_change` with `bot.update`. The card shows the diff, and each version stays in the instructions history.

## Out
- A skill proposal that no person asked for. The daily patches from steering signals stay as they are.
- Programs and binary files in a skill from a chat.
- A public skill registry, and the import of a skill from a URL by a bot.
- A change of a skill of another space.

## How I know it works
- A bot asked "Save how you did this as a skill" calls `propose_skill`. A `patch` card shows the full text, and the run ends without a wait.
- After **Apply** with `assign` true, the library has the skill at version 1, and the skill index of the bot has it in the next run.
- A proposal for a skill of the bot shows the diff to the current version. **Apply** makes version 2, and version 1 is still in the history.
- A member cannot apply the card (403).
- A bot that is not primary is refused for a skill that it does not have. A skill from Skael is refused with the reason.
- The tool in a run of a routine is refused.
- With the approval mode `never`, the call still posts a card with no "Always allow".
- After a `web_fetch` in the run, the card has the line about outside content.
- For a skill with `evals.json`, a body that fails a case that passed before gets no card, and the tool result names the case. A body that passes gets a card with the eval result.
- A body of 17 KB, a sixth file, or a binary file is refused.
- **Apply** after a newer version of the skill says that the skill changed, and saves nothing.
- **Decline** with a reason records a `card_declined` steering signal for the bot and the run.
- **Make current** on version 1 of a skill at version 2 makes version 3 with the files of version 1.

## Build notes
- This spec needs the rules of `settings-from-chat.md` for who can ask. Build it after that spec.
- The patch card, its data (`skill_id`, `base_version`, `patch`, `diff`) and `applyPatch` are in `internal/app/patches.go`. A new skill has no `skill_id`; give the card the files, and let apply store them with `Skills.Store` or `Skills.StoreMD` (`internal/skills/skills.go`).
- The eval gate is in the same file and in `internal/learning`. It runs in the tool call now. When it takes longer than a tool call can, move it to a job: the tool result then says that the card comes after the evals.
- The eval gate of a proposal has no test of its own yet; the gate code is the code of the daily patches, which `TestSCN_LRN` tests cover.
- `propose_skill` runs in the loop, as `propose_bot` does in `internal/agent/propose.go`.
- Change `baseRules` in `internal/agent/context.go`, and add the tool to `docs/skills.md` under "Make a skill".
