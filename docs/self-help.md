# Help from your bots

Each bot knows Fettle. You can ask a bot about Fettle in its chat, for example "How do I add a model?" or "Why can't you use the browser?".
A bot can also draft a GitHub issue about a bug in Fettle. You read the draft and open it on GitHub yourself.

## What a bot can read

| Tool | What it does |
| --- | --- |
| `fettle_docs` | Lists the pages of these docs, searches them, and reads one page or one section. The binary holds the docs of the version that runs, so the bot needs no network. |
| `fettle_status` | Shows the Fettle version, the OS, the mode, the bot's models per role, its zone, network policy, computer provider and computer state, its skills, the connectors and the web search of the space, and the errors of its last 5 failed runs. |
| `fettle_get` | Reads what you can read in the UI: the settings, the models, the connectors, the web search, the zones, the bots, the routines, the skills, the approval rules, the vault items without values, the usage, the runs, one run with its steps, the audit log and the server log. |
| `fettle_test` | Runs a test of a Settings page: a model provider, a connector, the web search, a computer, the network of a zone or the doctor checks. |
| `fettle_change` | Asks for one change of Fettle with a card. See [Changes from a chat](#changes-from-a-chat). |
| `fettle_source` | Puts a copy of the source code of the Fettle version that runs into the home of the bot, and says when a newer release exists. |
| `propose_skill` | Proposes a new skill, or a new version of a skill, with a skill card. See [Skills and routines](skills.md#make-a-skill). |
| `request_secret` | Asks for a key or a sign-in with a secret card. See [Keys and sign-ins from a chat](#keys-and-sign-ins-from-a-chat). |

These tools never show a key, a password or a vault value, or a part of one.
Only an instance admin gets the doctor checks of the instance in `fettle_status`. Other members get the setup of the bot only. An admin also sees the doctor checks in **Admin**, **Diagnostics**.

### Your rights apply

A bot reads and tests with the rights of the person who started the work:

- A member reads the bots, the routines, the skills and the runs, as on the pages for members. Settings, models, connectors, zones, the vault, the rules, the usage and the audit log are for owners.
- Only an instance admin gets the server settings, the server log and the doctor checks.
- Work that no person started, such as a routine, reads only the bot's own setup, runs, routines and skills. It cannot run tests.
- A bot reads the steps of its own runs and of the runs of bots in its zone. For a run of a bot in another zone, it sees the step types and the errors, not their data.

A test can start a computer or cost one model call. One piece of work can run at most 5 tests.
After a bot reads the steps of a run or the server log, its memory writes and its changes to bots, routines or settings need a card, as after a web page. A run and a log can hold text from web pages and emails.

### Find the cause

When a run fails, its line in the chat has **Find the cause**. The bot of the run then reads the run, tests the part that failed, and tells you the cause and the fix.
When no model turn of the run worked, the bot cannot check the failure with the same model. The line then links to **Settings**, **Models** and to **Diagnostics**.

## Changes from a chat

You can ask a bot to change Fettle, for example "Use the small model for checks", "Let Research reach example.com" or "Pause the weekly report".

1. The bot reads the setup with `fettle_get`.
2. The bot asks with `fettle_change`. A card shows each value now and its new value. For instructions, the card shows the difference.
3. Nothing changes before a person selects **Allow**. **Deny** stops the change.
4. After the change, the card has **Undo**. Undo puts the old values back when nobody changed them after the card.

The rules:

- Each change needs a card, in every approval mode. The card has no **Always allow** button, and you cannot edit its values. To change the values, deny the card and ask again.
- Only an owner of the space can allow or undo a change. A change of a server setting needs an instance admin. A member can ask; an owner allows.
- A bot asks for changes only in work that a person started, not in a routine or from a webhook.
- Only the primary bot can change the things of the space and of other bots. Each bot can change its own instructions, routines, skills and models.
- After a bot reads a web page, an email, a connector result, the steps of a run or the log, it cannot ask for a change that gives bots more reach: the approval mode and the other approval settings, an allow rule, the removal of an ask or block rule, a new connector, a lower class of a connector tool, a new zone, the network or the hosts of a zone, a grant, the `host` provider, the zone of a bot or the primary bot. Ask again in a new message.
- When the value changes after the card and before **Allow**, nothing changes. The bot reads the state again and asks again.
- A change of the owner model of the bot tests the new model first. When the test fails, nothing changes.
- One piece of work can ask for at most 10 changes.
- A bot never puts a key, a password or a token in a change. For a secret, it uses a secret card. See [Keys and sign-ins from a chat](#keys-and-sign-ins-from-a-chat).
- A bot cannot change members, invites, access tokens, the vault, export and import, telemetry or the Enterprise settings, or delete a bot, a skill or a space.

These changes have no **Undo**: remove a model provider, remove the web search, remove a connector, create a zone, give a zone access, turn on the `host` provider, and put a computer to sleep. Their card says "This cannot be undone."

`fettle_get` with `changes` lists all changes that a bot can ask for.

## Keys and sign-ins from a chat

You can say "Add my OpenRouter key" or "Connect the Acme API", and the bot does all the steps but the typing of the secret.

1. The bot calls `request_secret`. A secret card shows what the secret is for, for example the provider, the connector or the vault item.
2. Type the secret into the card and select **Save**. The secret goes from your browser to the vault. It never goes into the chat, the model, the steps of the run or the log.
3. Fettle tests the secret at once: the provider checks for a model key, one search for a web search key, and the tool list for a connector key. A vault item has no test.
4. When the test passes, the card says the answer, and the bot continues. The bot gets only the name of what Fettle saved.
5. When the test fails, Fettle keeps nothing. The card stays open with the reason, and you can type the secret again.

For a connector with an OAuth sign-in, the card has **Sign in**. A sign-in page opens in a new tab. When you finish the sign-in, the card closes, and the bot continues.

The rules:

- Only an owner of the space can save a secret card. **Decline** closes the card, and the bot does not ask again in the same work.
- Only the primary bot can ask for a model key, a web search key or a connector key. Each bot can ask for a vault item.
- A vault item from a card has no grant. The bot asks for the grant with a separate change card.
- A bot asks for secrets only in work that a person started.
- A bot never asks for a secret in a chat message. Do not paste a secret in a chat.

When no change fits, the bot tells you the fix and the Settings page. These are the routes of the Settings pages:

| Page | Route |
| --- | --- |
| Models | `/settings/models` |
| Computers and zones | `/settings/computers` |
| Connectors | `/settings/connectors` |
| Web search | `/settings/web` |
| Vault | `/settings/vault` |
| Approvals | `/settings/approvals` |
| Budgets and usage | `/settings/budgets`, `/settings/usage` |
| Members and space | `/settings/members`, `/settings/space` |
| Account, notifications and tokens | `/settings/account`, `/settings/notifications`, `/settings/tokens` |
| Server settings and diagnostics (instance admins) | `/admin` |

## The source of Fettle

When the docs, the settings and the run do not explain a problem, a bot can read the source code of the Fettle version that runs.

- `fettle_source` downloads the source of this version with Git, into `.fettle/src/<version>` in the home of the bot. The download goes from the computer of the zone, so the network rules of the zone apply. An allowlist zone must allow `github.com`.
- A release build reads the tag of its version, for example `v1.0.0`. Another build reads its commit.
- The bot reads the files with its file tools, and can make a patch with `git diff`. Nothing in the copy runs in Fettle, and the bot cannot build or test it.
- When a newer release exists, the bot tells you. Your problem can be fixed there.
- An issue draft can then hold the cause, with file paths and line numbers, and the patch. The draft says "This patch is not tested."

## Report a problem

There are two ways to report a problem:

- Ask a bot. When the cause is a bug in Fettle, the bot offers to draft an issue. It calls `draft_issue`, and an issue card comes into the chat. The run does not wait for the card.
- Select **Help**, **Report a problem** at the bottom of the side bar. Type a title, what happened, what you expected and the steps.

Both add a diagnostics block: the version, the OS and architecture, the mode, the computer provider, the kinds of model providers, and the failed doctor checks (for an instance admin).

Before you see the draft, Fettle removes these details from it:

- email addresses, IP addresses and the user part of URLs with credentials
- host names, except public hosts such as `github.com`, `openrouter.ai` and the other model and search providers
- home folder paths (`/home/<name>`, `/Users/<name>`, `C:\Users\<name>`)
- your name, your email and the user name of the computer account that runs Fettle
- keys, tokens and vault values

Read the draft. Then select **Open on GitHub**. Your browser opens a new-issue page with the title and the text. Nothing goes to GitHub before you submit the issue there. Fettle needs no GitHub token for this.

A browser cannot open a very long link. When the draft is longer than the link can hold, the link has only the start of the text. Select **Copy the full text** and paste it on the GitHub page.

## Settings

| Setting | Default | What it does |
| --- | --- | --- |
| `fettle.source_repo` | `alternayte/fettle` | The GitHub repository, as owner/name, of the source that `fettle_source` reads. A fork reads its own source. |
| `fettle.issue_repo` | `alternayte/fettle` | The GitHub repository, as owner/name, that gets the issues. Change it in **Settings**, **Computers**, **This server** (instance admins) to send reports to a fork. |
