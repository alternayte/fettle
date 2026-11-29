package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/alternayte/fettle/agentd/client"
	"github.com/alternayte/fettle/internal/agent"
	"github.com/alternayte/fettle/internal/computers"
	"github.com/alternayte/fettle/internal/desktop"
	"github.com/alternayte/fettle/internal/envelopes"
	"github.com/alternayte/fettle/internal/selfhelp"
	"github.com/alternayte/fettle/internal/settings"
)

// The source of the build that runs, for a bot that looks for the cause of a Fettle bug
// (docs/specs/source-and-patch.md). The copy is in the computer of the bot; nothing in it
// runs in the server.

func init() {
	settings.Register(settings.Def{Key: "fettle.source_repo", Scope: "instance", Default: selfhelp.DefaultRepo, Admin: true,
		Doc: "The GitHub repository, as owner/name, of the source that bots read with fettle_source."})
}

// DefaultSourceBase is the base of the Git remote of the source.
const DefaultSourceBase = "https://github.com/"

// describeBuild matches a version from git describe, which is not a release tag.
var describeBuild = regexp.MustCompile(`-\d+-g[0-9a-f]{7,}|dirty`)

// releaseVersion matches a release version such as 1.0.0 or v1.0.0-rc.3.
var releaseVersion = regexp.MustCompile(`^v?\d+\.\d+\.\d+(-[0-9A-Za-z.]+)?$`)

// sourceRef returns the Git reference of the build that runs: the tag of a release, else
// the commit. tag is true for a tag; an empty ref means the default branch.
func sourceRef(version, commit string) (ref string, tag bool) {
	v := strings.TrimSpace(version)
	if releaseVersion.MatchString(v) && !describeBuild.MatchString(v) {
		return "v" + strings.TrimPrefix(v, "v"), true
	}
	return strings.TrimSpace(commit), false
}

// shq quotes a word for sh.
func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// newestTag returns the newest release tag of git ls-remote output.
func newestTag(out string) string {
	best := ""
	for _, line := range strings.Split(out, "\n") {
		_, ref, ok := strings.Cut(strings.TrimSpace(line), "refs/tags/")
		if !ok || !releaseVersion.MatchString(ref) {
			continue
		}
		if best == "" || desktop.Newer(ref, best) {
			best = ref
		}
	}
	return best
}

// sourceRemote returns the Git remote of the source repository.
func (a *App) sourceRemote(ctx context.Context) string {
	base := a.Cfg.SourceBase
	if base == "" {
		base = DefaultSourceBase
	}
	repo := selfhelp.Repo(a.Settings.String(ctx, nil, "fettle.source_repo"))
	return strings.TrimRight(base, "/") + "/" + repo + ".git"
}

func (a *App) fettleSource(ctx context.Context, env *agent.ToolEnv) (agent.ToolOutput, error) {
	b, err := a.Bots.Get(ctx, env.SpaceID, env.BotID)
	if err != nil {
		return agent.ToolOutput{}, err
	}
	if b.ZoneID == nil {
		return agent.ToolOutput{}, errors.New("you have no zone, so you have no computer for the source")
	}
	remote := a.sourceRemote(ctx)
	ref, tag := sourceRef(a.Cfg.Version, a.Cfg.Commit)
	name := ref
	if name == "" {
		name = "default-branch"
	}
	if len(name) > 40 {
		name = name[:40]
	}
	dir := path.Join(".fettle", "src", strings.NewReplacer("/", "-", " ", "-").Replace(name))
	var get string
	switch {
	case ref == "":
		get = "git clone --quiet --depth 1 " + shq(remote) + ` "$d.tmp"`
	case tag:
		get = "git clone --quiet --depth 1 --branch " + shq(ref) + " " + shq(remote) + ` "$d.tmp"`
	default:
		get = `git init -q "$d.tmp" && git -C "$d.tmp" fetch -q --depth 1 ` + shq(remote) + " " + shq(ref) + ` && git -C "$d.tmp" checkout -q FETCH_HEAD`
	}
	script := "set -e\nd=" + shq(dir) + "\n" +
		`if [ -e "$d/.git" ]; then echo FETTLE_HAVE; else rm -rf "$d.tmp"; mkdir -p "$(dirname "$d")"; ` + get + `; mv "$d.tmp" "$d"; echo FETTLE_NEW; fi` + "\n" +
		"echo FETTLE_TAGS\ngit ls-remote --tags --refs " + shq(remote) + " 'v*' 2>/dev/null || true\n"
	l, err := a.Computers.Acquire(ctx, *b.ZoneID)
	if err != nil {
		return agent.ToolOutput{}, err
	}
	defer l.Release()
	if err := a.Computers.EnsureBotHome(ctx, l, env.BotID); err != nil {
		return agent.ToolOutput{}, err
	}
	var out strings.Builder
	res, err := l.Client.Exec(ctx, client.ExecRequest{Shell: script, Cwd: computers.BotHome(env.BotID), TimeoutMS: 180000}, func(_, data string) { out.WriteString(data) })
	if err != nil {
		return agent.ToolOutput{}, err
	}
	text := out.String()
	if res.ExitCode != 0 || res.TimedOut {
		host := remote
		if u, err := url.Parse(remote); err == nil && u.Host != "" {
			host = u.Host
		}
		tail := text
		if len(tail) > 600 {
			tail = tail[len(tail)-600:]
		}
		return agent.ToolOutput{}, fmt.Errorf("the download of the source failed: %s. When the zone has an allowlist, it must allow %s: ask with fettle_change zone.update, or see /settings/computers",
			strings.TrimSpace(a.redactFor(ctx, env.SpaceID, tail)), host)
	}
	_, tags, _ := strings.Cut(text, "FETTLE_TAGS")
	var b2 strings.Builder
	what := "Fettle " + a.Cfg.Version
	switch {
	case ref == "":
		what += " (no tag or commit is known, so this is the default branch)"
	case !tag:
		what += " at commit " + ref
	}
	fmt.Fprintf(&b2, "The source of %s is in %s in your home.\n", what, dir)
	if strings.Contains(text, "FETTLE_HAVE") {
		b2.WriteString("The copy was there already.\n")
	}
	b2.WriteString("Read AGENTS.md there first: it is the map of the repository. Use search_files, read_file and exec with rg and git. You can change files in the copy to make a patch with git diff, but nothing in it runs in Fettle, and you cannot build or test it.\n")
	if newest := newestTag(tags); newest != "" {
		if tag && desktop.Newer(newest, ref) {
			fmt.Fprintf(&b2, "A newer release exists: %s. Tell the person; the bug can be fixed there.\n", newest)
		} else {
			fmt.Fprintf(&b2, "The newest release is %s.\n", newest)
		}
	}
	return agent.ToolOutput{Text: b2.String(), Origin: agent.OriginTool}, nil
}

// registerSelfSource adds fettle_source.
func (a *App) registerSelfSource() {
	a.Agent.Tools.Add(agent.Tool{
		Name:          "fettle_source",
		Description:   "Put a copy of the source code of the Fettle version that runs into your home, and tell you where it is and whether a newer release exists. Use it to find the cause of a Fettle bug that the docs, the settings and the run do not explain.",
		Class:         envelopes.ClassWriteLocal,
		NeedsComputer: true,
		NoSubagent:    true,
		Schema:        json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		Run: func(ctx context.Context, env *agent.ToolEnv, _ json.RawMessage) (agent.ToolOutput, error) {
			return a.fettleSource(ctx, env)
		},
	})
}
