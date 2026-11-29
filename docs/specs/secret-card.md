# Secret card

Status: planned. No release has this yet. Remove this line when the build has it.

## What it does
When a change needs a key, a password or a token, the bot asks with a secret card.
The person types the value into the card. The value goes from the browser to the server and into the vault.
The bot gets the name of the stored thing and the result of its test. The value never enters the chat, the model context, the journal or a log.
A person can thus say "Add my OpenRouter key" or "Connect the Acme API", and the bot does all steps but the typing of the secret.
For an OAuth connector, the connect card signs in from the chat.

## Decisions
- One tool `request_secret` (class `admin`, not for sub-agents) takes `purpose`, the plain fields of the thing, and `reason`. The values of `purpose` are `model_provider`, `web_search`, `connector_account` and `vault_item` — these are the four places where Fettle stores a secret for a space.
- The plain fields are the fields of the API route of the thing, without its secret: for `model_provider` the preset or the name, the API type and the URL; for `web_search` the kind; for `connector_account` the connector, the account name, and for a new header connector its name, URL and header name; for `vault_item` the name, the kind, the site and the user name.
- The tool posts a card of the new kind `secret`, and the run waits. The card is the approval: there is no second card — the person who types a key into a card that names its use has allowed that use.
- The card shows the plain fields as rows that the person cannot edit, one password field for each secret of the thing, **Save** and **Decline** — the bot proposes the exact thing, and the person adds only the secret.
- **Save** sends the values to a new route, `POST /spaces/{space}/cards/{card}/secret` — the answer route writes the value of an answer into the audit log and the journal, and a secret must not go there.
- The secret route gives each value to the redactor before any other step. It writes the card ID, the purpose, the name of the thing and the person to the audit log and to the journal. It writes no value (SI-01).
- The route then creates the thing with the same service function as the Settings page, and runs its test at once: the four provider checks, one search, or the tool list of the connector. A vault item has no test.
- When the test fails, the route removes the thing, the card stays open and shows the reason, and the person can type the value again — a wrong key from a paste is the most frequent error, and it must not leave a broken provider.
- When the test passes, the card closes as "Saved", and the run continues. The tool result has the purpose, the name of the thing and "The test passed." It has no value and not the last characters of a value.
- Only an owner of the space can save the card. The tool works only in a run that a person started. Only the primary bot can ask for a `model_provider`, a `web_search` or a `connector_account`; each bot can ask for a `vault_item` — the same rule as `settings-from-chat.md`.
- A `vault_item` from the card has no grant. The bot asks for the grant with `grant.add`, which has its own card — a stored secret and the right of a zone to use it are two decisions (§11.2).
- **Decline** closes the card, and the tool result says that the person declined. The bot does not ask again in the same run.
- A `secret` card is a hard ask: a card in each mode, and no "Always allow".
- The base rules tell each bot: "Never ask for a key, a password or a token in a chat message. Use `request_secret`."
- A connect card of today opens Settings, Connectors. A connect card for an OAuth connector that exists gets **Sign in**. It calls `authorize-connector` and opens the returned URL in a new tab. When the sign-in ends, the card closes — the person does not have to find the connector on the Settings page.

## Out
- A check of chat messages for a key that a person pastes.
- A change of a stored secret. A person removes the thing and adds it again, or uses the Settings page.
- The master key, the instance secrets and the Enterprise secrets.
- Secrets for a run that no person started.

## How I know it works
- A bot asked "Add my OpenRouter key" calls `request_secret` with `model_provider` and the preset. The card shows the preset and one password field.
- After Save with a key that the fake model server accepts, the provider exists, its test passed, the card says "Saved", and the run continues with a result that names the provider.
- The key value is in no chat message, no card, no run event, no audit entry, no log record and no model request of the test. One test searches all of them for the value.
- After Save with a key that the server refuses, no provider exists, the card is open with the reason, and a second Save with a good key works.
- A member cannot save the card (403). The tool in a run of a routine is refused. A bot that is not primary is refused for `model_provider` and can ask for a `vault_item`.
- A `vault_item` from a card is not usable by `fill_login` before a `grant.add` card is allowed.
- **Sign in** on a connect card opens the authorize URL of the fake OAuth server, and the card closes when the account exists.

## Build notes
- Build `settings-from-chat.md` first. This spec uses its rules for who can ask and who can allow.
- `request_secret` runs in the loop, as `ask_user` does (`internal/agent/loop.go` handles the call): it posts the card with the run ID and parks the run, and the answer wakes the run.
- The service functions are `Models.Create` (the field `Key` of `ProviderInput`), `Set` of `internal/web/service.go`, the account functions of `internal/connectors`, and `Vault` create (`vault.Input`).
- The vault redactor knows a vault value only after it is stored. Give it the value when the request arrives, with `Redactor.Register` (`internal/vault/redact.go`), and call `Forget` when the thing is removed after a failed test.
- The card view is `ui/src/features/chat/CardView.tsx`. The password fields use `autocomplete="off"`, and the UI drops the values after the request.
- Add the route to the OpenAPI document with `just gen`. The body of the route must not appear in the request log.
