# Settings from chat

## What it does
A person asks a bot to change Fettle in the chat, for example "Use the cheaper model for checks", "Let Research reach example.com" or "Give Inbox a budget of 5 dollars a day".
The bot finds the right change and asks with a card. The card shows each field with its value now and its new value.
Nothing changes before a person with the right to make the change selects **Allow**.
After the change, the card has **Undo**.
A bot changes Fettle only through this path. It gets no file, no shell and no API token of the server.

## Decisions
- This replaces the decision "Bots do not change Fettle settings" of `self-help.md` — a bot that explains a fix and cannot make it sends each person to a Settings page, and a card keeps the person in control of each change.
- One tool `fettle_change` (class `admin`, not for sub-agents) takes `change` (a kind from the table), `args` and `reason` — each prompt holds one schema, and the kinds are data.
- `fettle_get` with `what` `changes` lists the kinds with one line each. With `id`, it returns the JSON schema of the `args` of one kind — the bot loads a schema only when it needs it.
- A kind is one entry in the change registry of `internal/agent/changes.go`. An entry has the kind, a title, the schema of its `args`, who can allow it (owner or instance admin), a guarded mark, and the functions prepare, apply and undo — the Settings pages and the bots use the same registry, and the kinds `zone.create`, `grant.add`, `provider.enable_host`, `approval.mode` and `bot.primary` exist there today.
- A bot cannot make a change that has no kind — there is no general "call the API" tool, so each change that a bot can make has a schema, a preview and a test.
- Each `fettle_change` call is a hard ask: a card in each approval mode, each time, and the card never offers "Always allow" (SI-07) — no rule and no mode lets a bot change Fettle without a person.
- Prepare runs before the card. It checks `args` against the schema and against the state now, changes names to IDs, and returns the rows of the card: the field, the value now and the new value. Wrong `args` give a tool error with the reason and no card. A change that changes nothing gives "It is already so." and no card — a person never sees a card that cannot work.
- The card is an approval card of the run, and the run waits for it. Its data names the kind and who can allow it. The UI shows the rows as "field: now → new", and long text (instructions) as a diff. A person cannot edit the values on the card — the bot proposes the exact change, and the person allows or denies exactly that.
- Only a person who can make the same change in Settings can allow the card: an owner of the space, or an instance admin for an instance setting. Another member sees the card with "An owner must allow this" — a card must not give a member more rights than the Settings page.
- `fettle_change` works only in a run that a person started. A run from a routine, a webhook or a handoff of such a run gets a refusal — no person is there who asked for the change. Such a run does not get the tool at all, because its work has no `admin` capability.
- A bot can change its own things: its instructions, its job text, its routines, the bots of its skills, and its own role targets. Only the primary bot can change the things of the space and of other bots — one bot is the contact for administration, and a specialist bot that reads the web all day cannot ask to change the space.
- A guarded kind is a kind that gives bots more reach or fewer checks. The table marks them. A guarded kind is refused after the run read outside content (§11.3). Its card has the line "This change gives bots more reach." — text from a web page or an email must not be able to ask for more reach, and a person must not allow it by habit.
- Apply runs after Allow, in the tool call, with an intent event before it and a result event after it (§7.3). It checks again that the values that the card showed as "now" are still the values, and that the person who allowed has the right. When a value changed, nothing is applied, and the result says "This changed after the card. Ask again." — the person allowed one exact change.
- Apply calls the API route of the change in process, as the person who allowed the card — the checks of the route (rights, limits, the policy pack of an organization, types) hold for a bot. The kinds that have a hard-ask card of their own on the Settings page (`zone.create`, `grant.add`, `provider.enable_host`, `approval.mode`, `bot.primary`) use the applier of that card, because the `fettle_change` card is already the hard ask.
- The audit entry of a change names the bot as the actor, with the card and the person who allowed it — the audit log shows who asked and who decided.
- Undo: apply keeps on the card the `args` that put the old values back. **Undo** on an allowed card applies them when the values are still the values that the change set, with the same rights as Allow. Each kind in the table says if it has Undo. A card of a kind without Undo has the line "This cannot be undone." before Allow.
- A change of a model provider, or of the owner role targets, that the bot of the run uses now: apply first runs the provider test with the new target. When the test fails, nothing changes, and the result has the reason — a bot must not cut off its own model.
- One run can make at most 10 changes — a loop cannot fill the chat with cards.
- `setting.set` takes only keys that are not internal and not secret. A key that an environment variable locks is refused with the name of the variable.
- No `args` schema has a field for a key, a password or a token. A change that needs a secret uses `secret-card.md`.
- `create_routine`, `update_routine` and `update_self` stay as they are, with "Always allow" — they change only the bot itself, and people use them often.
- `propose_bot` and `propose_team` stay the only way for a bot to create a bot.
- The base rules change: "You cannot change settings" becomes "To change Fettle, find the kind with `fettle_get` `changes` and ask with `fettle_change`. Read the state with `fettle_get` first. Never ask for a key in the chat."
- The kinds:

| Kind | Changes | Allows | Guarded | Undo |
| --- | --- | --- | --- | --- |
| `setting.set` | One space setting. | owner | the `approval.*` keys | yes |
| `setting.set` | One instance setting that the admin page shows. | admin | no | yes |
| `approval.mode` | The approval mode. | owner | yes | yes |
| `rule.add`, `rule.remove` | One allow, ask or block rule. | owner | an allow rule, and the removal of an ask or block rule | yes |
| `model_role.set` | The ordered targets of one role, for the space or for one bot. | owner | no | yes |
| `model_provider.update` | The name, the URL or the headers of a provider. Not its key. | owner | no | yes |
| `model_provider.remove` | One provider and its key. | owner | no | no |
| `web_search.remove` | The web search provider and its key. | owner | no | no |
| `connector.add` | An MCP connector without a secret: remote with no sign-in or with OAuth, or stdio with plain variables. | owner | yes | yes |
| `connector.update`, `connector.remove` | One connector. | owner | no | update only |
| `connector.tool` | The class of one connector tool, or its state. | owner | a lower class | yes |
| `bot.update` | The name, the job, the description or the instructions of a bot. | owner | no | yes |
| `bot.archive`, `bot.restore` | One bot. | owner | no | yes |
| `bot.zone` | The zone of a bot. | owner | yes | yes |
| `bot.primary` | The primary bot. | owner | yes | yes |
| `routine.create`, `routine.update`, `routine.delete` | A routine of another bot. | owner | no | yes |
| `skill.assign` | Gives a bot a skill, or takes it away. | owner | no | yes |
| `zone.create` | A new zone. | owner | yes | no |
| `zone.update` | The network, the hosts, the size, the idle time or the provider of a zone. | owner | the network and the hosts | yes |
| `grant.add` | A grant of a vault item or a connector account to a zone. | owner | yes | no |
| `provider.enable_host` | The host provider. | owner | yes | no |
| `computer.stop` | Puts the computer of a zone to sleep. | owner | no | no |

## Out
- Members, invites, access tokens, passkeys and the account of a person.
- The delete of a vault item, a skill, a bot or a space.
- Export, import, backup and the master key.
- Telemetry and the Enterprise settings (licence, SSO, SCIM, policy pack).
- An update of Fettle, and a restart of the server.
- Changes without a card, in each mode.

## How I know it works
- A bot asked "Use model B for checks" calls `fettle_change` with `model_role.set`. The card shows "verifier: A → B". After Allow, the role has B, and the audit log has the bot, the card and the person.
- **Undo** on that card puts A back. After a second change of the role in Settings, Undo says that the value changed, and changes nothing.
- A member cannot allow the card (403). An owner can. A card for an instance setting needs an instance admin.
- `fettle_change` in a run of a routine is refused. A bot that is not primary gets a refusal for `setting.set`, and can change its own instructions with `bot.update`.
- After a `web_fetch` in the run, `approval.mode` is refused, and `model_role.set` still posts a card.
- With the approval mode `never` and an allow rule for `fettle_change`, the call still posts a card, and the card has no "Always allow".
- Wrong `args` give a tool error and no card. The same value as now gives "It is already so." and no card.
- When the setting changes between the card and Allow, Allow applies nothing, and the tool result says so.
- A change of the owner role to a target whose test fails changes nothing, and the result has the reason of the test.
- Each kind in the table has a test that applies it through `fettle_change` and compares the state with the same change through its API route.
- No `args` schema has a field whose name holds `password`, `token`, `secret`, `api_key` or `credential`, and `setting.set` refuses a secret setting. One test walks the registry. (`setting.set` has the fields `key` and `value` for the name and the value of a setting.)
- A crash between the intent and the result of an apply leaves an uncertain step, and the change is not applied again (SI-10).

## Build notes
- Build `self-inspect.md` first.
- The policy code already posts a card for each `admin` call and makes the run wait (`authorize` and `postApproval` in `internal/agent/approval.go`). Set `HardAsk` for the tool. Put the rows of prepare in `env.Checked` (the card preview takes them), and the values to check again under keys with the prefix `expect_`, as `browser_act` does.
- `AnswerCard` in `internal/agent/inbox.go` and the answer route in `internal/app/api_chats.go` need the check of who can allow, the refusal of an edited draft for these cards, and the action `undo`.
- Move the five kinds of `registerChanges` (`internal/app/api_zones.go`) and `registerPrimaryChange` (`internal/app/botlife.go`) to the new entry type. `PostChange` keeps its work for the Settings pages.
- The card view is `ui/src/features/chat/CardView.tsx`. It has `DiffView` for the instructions.
- Change `baseRules` in `internal/agent/context.go`, `docs/self-help.md` (the part "A bot cannot change settings") and the decision and the Out list of `docs/specs/self-help.md`.
- The hard asks of §11.2 stay hard asks. This spec adds to that list; it removes nothing.
