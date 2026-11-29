# Source and patch

## What it does
A bot can read the source code of the Fettle version that runs.
When a person reports a problem that the docs and the settings do not explain, the bot reads the failed run, finds the code that failed, and names the cause with the file and the line.
The issue draft then holds the cause and, when the bot has one, a patch.
The bot also sees when a newer release exists, and says so.
A bot never changes the program that runs. It reads a copy of the source in its own computer.

## Decisions
- A build records its commit: the release build and `just build` set `main.commit`, as they set `main.version`. `fettle version` prints it, and `fettle_status` returns it — a bot must read the code of the exact build, not of the newest one.
- A new instance setting `fettle.source_repo` (default `alternayte/fettle`, for instance admins, in Settings, Computers, This server) names the GitHub repository of the source — a fork reads its own source, and its issues can still go to another repository through `fettle.issue_repo`.
- One tool `fettle_source` (class `write_local`, needs the computer, not for sub-agents) puts a copy of the source into the home of the bot, at `.fettle/src/<version>`, and returns the path, the reference and the newest release tag — the bot then uses `search_files`, `read_file` and `exec` with `rg` and `git`, which it has already.
- The tool runs `git clone` with depth 1 in the computer, through agentd, for the tag `v<version>` of a release build, or for the commit of another build. When the copy exists, the tool returns its path and starts no download.
- The source is not in the binary — the binary stays small, the computer image has `git` and `rg` already, and a patch comes from `git diff`.
- The download goes from the computer of the zone, not from the server — the network policy of the zone applies, and the server calls no outside host for this.
- When the zone has an allowlist without `github.com`, when the bot has no zone, or when the download fails, the tool returns the reason and the fix (the host to allow, or the Settings page). It does not try another way.
- The newest release tag comes from `git ls-remote --tags` in the computer, in the same call. When it is newer than the build, the result says so — the bug of the person can be fixed already, and the server itself does not call home.
- The result tells the bot to read `AGENTS.md` at the top of the copy first — that file is the map of the repository and its words.
- The copy is reading material. A bot can change files in the copy to make a patch. Nothing in the copy runs in the server, and no tool installs a build — a wrong patch or an instruction in a web page cannot change the program that runs.
- The computer image has no Go toolchain, so a bot does not build or test a patch. The draft says "This patch is not tested." — a maintainer must know what the patch is.
- `draft_issue` gets two optional fields: `cause` (at most 4,000 characters, with file paths and line numbers of the copy) and `patch` (a unified diff, at most 20,000 characters). The issue body gets the sections "Cause" and "Proposed patch".
- The cause and the patch go through the issue redactor, like the other text — a path of the home of the bot, or a value from a run, must not reach a public repository.
- The issue card shows the patch as a diff. The link of **Open on GitHub** holds the body without the patch when the link would be too long, and **Copy the full text** holds all of it — the rule for long drafts does not change.
- Fettle opens no pull request and holds no GitHub token for this — the person reads each word and submits the issue.
- The base rules change: when the cause of an error is not in the docs, the settings or the run, a bot reads the source with `fettle_source` before it drafts an issue, and it tells the person when a newer release exists.

## Out
- A build or a test of Fettle in the computer of a bot.
- An install of a patch or of a new version by a bot.
- A pull request, a fork or a push by the server.
- The source in a zone that cannot reach the repository.
- The source of the Enterprise edition of a build without the tag `ee`.

## How I know it works
- `fettle version` of a release build prints the version and the commit. `fettle_status` returns both.
- With a fake Git remote that has the tag of the build, `fettle_source` returns a path in the home of the bot, and `read_file` reads `AGENTS.md` there. A second call starts no download.
- A build that is not a release gets the copy of its commit.
- The fake remote has a newer tag, and the result names it.
- In an allowlist zone without the host of the remote, the tool returns the reason and names the host. No copy exists. (The test remote is a local folder, which a network rule does not block, so a test cannot show this case; the error text names the host.)
- A sub-agent does not get the tool.
- `draft_issue` with `cause` and `patch` posts a card whose body has both sections and "This patch is not tested." A home path and an email address in the patch are not in the card.
- A patch of 20,000 characters gives a link below 7,500 characters without the patch, and the copy text has the patch.
- After a change of `fettle.source_repo`, the tool downloads from that repository.

## Build notes
- This spec needs `self-inspect.md` (the bot reads the failed run first). It does not need the other two.
- The version comes from `-X main.version` in `.goreleaser.yaml` and in the `justfile`. Add the commit in the same places, with `runtime/debug.ReadBuildInfo` as the fallback for `go build`.
- The remote of the test is a bare Git repository that the fixture serves; no test reaches GitHub. Make the base URL of the remote a value that a test can set.
- The tool is beside `fettle_docs` in `internal/app/selfhelp.go`. It runs the command through the computer client, as `exec` does in `internal/tools/computer.go`.
- The draft and its limits are in `internal/selfhelp/issue.go`, the redactor in `internal/selfhelp/redact.go`, and the card in `ui/src/features/chat/CardView.tsx` (`IssueDraft`, `DiffView`).
- Add the setting to `docs/self-help.md`, and the commit to `docs/operations.md`.
