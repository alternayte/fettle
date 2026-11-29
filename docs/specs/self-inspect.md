# See inside Fettle

Status: planned. No release has this yet. Remove this line when the build has it.

## What it does
A bot can read what a person can read in the Fettle UI: the settings, the models, the connectors, the zones, the bots, the routines, the rules, the usage, the runs with their steps, and the log of the server.
A bot can run the tests that the Settings pages have: the model provider test, the connector test, the computer test, the network check and the web search test.
A person can ask "Why did the weekly report fail?" or "Why is Research slow?", and the bot reads the run, tests the part that failed, and names the cause.
A failed run in a chat has the action "Find the cause", which starts this work.
This spec gives no way to change something. `settings-from-chat.md` does that.

## Decisions
- One tool `fettle_get` (class `read`) takes `what`, and optional `id`, `query`, `bot` and `limit` — each prompt holds one schema, not one schema for each page of Settings.
- `fettle_get` with no `what` lists the values of `what` with one line each — the bot finds the right read without a guess, as with `fettle_docs`.
- The values of `what` are:

| `what` | Result | Same rights as |
| --- | --- | --- |
| `settings` | Each space setting: key, value, default, doc, revision. For an instance admin also the instance settings. With `id`, one key with its history. | `list-settings`, `setting-history`, `list-instance-settings` |
| `models` | The model providers without keys, with the last test result, and the targets of each role for the space and for one bot. | `list-model-providers`, `list-model-roles` |
| `connectors` | The connectors, their accounts, their tools with class and state. | `list-connectors` |
| `web_search` | The web search provider without its key. | `get-web-search` |
| `zones` | The zones with network, hosts, size, provider, grants and computer state. | `list-zones`, `list-computer-providers` |
| `bots` | The bots with job, zone, state and skills. With `id`, one bot with its instructions and their versions. | `list-bots`, `get-bot`, `list-instruction-versions` |
| `routines` | The routines with schedule, state and the last 5 runs of each. | `list-routines`, `routine-runs` |
| `skills` | The skill library with versions and the bots of each skill. | `list-skills`, `get-skill` |
| `policy` | The approval mode and the rules. | `list-policy` |
| `vault` | The vault items: name, kind, site, user name. Never a value. | `list-vault-items` |
| `usage` | The cost view, grouped as `query` says. | `usage-view` |
| `runs` | The last runs of the space or of one bot, with status, step, cost, duration and error. `query` filters by status. | `list-runs` |
| `run` | One run by `id`: its line, its timings and its events. | `get-run` |
| `audit` | The last entries of the audit log. `query` filters by action. | `list-audit` |
| `logs` | The last log records of the server. `query` filters by text, level or run ID. | instance admin |

- A read needs the same role as the API route in the table, for the person who started the work — a bot never shows a member what the UI hides from that member.
- Work that no person started (a routine, a webhook) reads only the bot's own things: its setup, its runs, its routines and its skills — no person is there whose rights apply.
- `fettle_get` returns the view types of the API routes as JSON, and the result goes through the vault redactor — a view type never holds a secret, and one type serves the UI and the bot (SI-01).
- A result is at most 100 rows. The default `limit` is 20 — the 8 KB rule for tool output (§8.1) does the rest.
- `run` returns each event with its type, time, duration, tool name and error. For a run of the bot itself, or of a bot in the same zone, each event also has its data, cut to 1 KB — a bot must not read through a journal what a bot of another zone read with its logins (SI-04).
- The result of `run` with event data, and the result of `logs`, count as outside content: later memory writes and `admin` actions of the run need a card (§11.3) — a journal holds text from web pages and emails.
- The server keeps the last 2,000 log records in memory, after redaction — `logs` works the same in `fettle serve`, `fettle up`, the systemd service and the desktop app, and no log file is read.
- A second tool `fettle_test` (class `write_local`, not for sub-agents) takes `target` and optional `id` and `model`. The targets are `model_provider`, `connector`, `web_search`, `computer`, `network` and `doctor` — a test starts a computer or costs one model call, so it is not `read`, and it changes nothing outside Fettle.
- `fettle_test` calls the same code as the test routes (`test-model-provider`, `test-connector`, `test-web-search`, `test-zone-computer`, `check-zone-network`, `diagnostics`) and needs the same role as the route — the bot and the Settings page give the same result.
- `doctor` in `fettle_test` runs the checks now and replaces the kept result of `fettle_status` — after a fix, the person does not wait 60 s for a new result.
- One run can start at most 5 tests — a loop cannot spend money on tests.
- `fettle_status` stays as it is — it is the cheap first call, and `fettle_get` is the detail.
- A failed run line in a chat has the action "Find the cause". It sends work to the bot of the run with the goal "Find the cause of the failure of this run" and a reference to the run — the person does not have to know what to ask.
- "Find the cause" does not show when no model turn of the run succeeded. The run line then links to Settings, Models and to Diagnostics — a bot whose model fails cannot find the cause of its own model failure.
- The base rules change: for one of its own errors, a bot reads the failed run with `fettle_get`, tests the part that failed with `fettle_test`, and then names the cause and the fix.

## Out
- Changes to settings. See `settings-from-chat.md`.
- The data of another space.
- The files of a computer of another zone.
- The messages of other chats. `search_history` has its own rules.
- SQL queries by a bot.

## How I know it works
- A bot asked "Which model do you use for checks?" calls `fettle_get` with `models` and names the targets of the verifier role.
- For each value of `what`, a member, an owner and an instance admin get from `fettle_get` what the route in the table gives that role, and a refusal where the route refuses. One test walks the table.
- A run that a routine started gets the routines of its own bot and a refusal for `settings`.
- No result of `fettle_get` or `fettle_test` contains the value of a model key, a vault item or a connector secret that the test put in the space.
- A bot reads a failed run of its own with the tool error in the event data. For a run of a bot in another zone, it gets the event types and the error, and no event data.
- After `fettle_get` with `run` and event data, a `remember` call in the same run posts a card.
- `logs` for a member who is not an instance admin is refused. For an admin it returns the record that the test wrote, without the secret that the record held.
- With a model provider whose key is wrong, `fettle_test` with `model_provider` returns the failed check and the reason. The sixth test in one run is refused.
- A failed run line shows "Find the cause", and the action starts work with the run reference. A run with no successful model turn shows the links and not the action.

## Build notes
- Build this spec first. The other self-management specs use `fettle_get`.
- Put the tools in `internal/app/selfhelp.go`, or in a new file beside it. `requesterIsAdmin` in that file finds the person of a run; make it return the space role too.
- Take the rights from the route code, not from a second table: call the same function that the route calls, after the same `ctxSpace` check with the person of the run as the principal (`auth.WithPrincipal`).
- The log records come from a second `slog.Handler` behind `redactHandler` in `internal/app/logging.go`.
- The outside-content mark is `readData` in `internal/agent/state.go`. It follows the origin of a tool result today; add a way for a tool result to set it.
- Change `baseRules` in `internal/agent/context.go`, `docs/self-help.md`, and `docs/specs/self-help.md` where they name what a bot can read.
- Test the class of each new tool and that a sub-agent does not get `fettle_test`.
