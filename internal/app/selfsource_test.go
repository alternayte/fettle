package app_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/alternayte/fettle/internal/app"
	"github.com/alternayte/fettle/internal/apptest"
	"github.com/alternayte/fettle/internal/audit"
	fakemodel "github.com/alternayte/fettle/internal/fakes/model"
)

// gitRemote makes a bare repository acme/fettle.git under a new folder with the tags, and
// returns the folder as a file URL base.
func gitRemote(t *testing.T, tags ...string) string {
	t.Helper()
	base := t.TempDir()
	bare := filepath.Join(base, "acme", "fettle.git")
	work := t.TempDir()
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Acme", "GIT_AUTHOR_EMAIL=dev@acme.test", "GIT_COMMITTER_NAME=Acme", "GIT_COMMITTER_EMAIL=dev@acme.test")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	run(bare, "init", "-q", "--bare")
	run(work, "init", "-q")
	if err := os.WriteFile(filepath.Join(work, "AGENTS.md"), []byte("# AGENTS.md\n\nThe map of the acme test source.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(work, "add", ".")
	run(work, "commit", "-q", "-m", "First")
	for _, tg := range tags {
		run(work, "tag", tg)
	}
	run(work, "push", "-q", "--tags", bare, "HEAD:refs/heads/main")
	return "file://" + base
}

// hostComputerApp starts an app whose zones use the host provider.
func hostComputerApp(t *testing.T, opts ...apptest.Option) *apptest.Env {
	t.Helper()
	if os.Getenv("FETTLE_AGENTD_BIN") == "" {
		bin := filepath.Join(t.TempDir(), "fettle-agentd")
		_, file, _, _ := goruntime.Caller(0)
		cmd := exec.Command("go", "build", "-o", bin, "./cmd/fettle-agentd")
		cmd.Dir = filepath.Join(filepath.Dir(file), "..", "..")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build agentd: %v\n%s", err, out)
		}
		t.Setenv("FETTLE_AGENTD_BIN", bin)
	}
	t.Setenv("FETTLE_DEFAULT_PROVIDER", "host")
	e := apptest.Start(t, "sqlite", opts...)
	if err := e.App.Computers.SetEnabled(context.Background(), audit.System, nil, "host", true); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestBotReadsTheSourceOfTheBuildThatRuns(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	base := gitRemote(t, "v0.9.0", "v1.2.0")
	e := hostComputerApp(t, func(c *app.Config) { c.Version, c.SourceBase = "0.9.0", base })
	e.SetupModel("openai-chat", "", 128000)
	ctx := context.Background()
	if _, err := e.App.Settings.Set(ctx, audit.System, nil, "fettle.source_repo", "acme/fettle"); err != nil {
		t.Fatal(err)
	}
	chief := e.Chief()
	e.Fake.AddScript(fakemodel.Script{Name: "source", Match: fakemodel.Match{User: "Read your source"}, Steps: []fakemodel.Step{
		toolStep("fettle_source", map[string]any{}),
		toolStep("read_file", map[string]any{"path": ".fettle/src/v0.9.0/AGENTS.md"}),
		toolStep("fettle_source", map[string]any{}),
		{Text: "Read."},
	}})
	run, _ := e.Post(chief.ChatID, "Read your source")
	r := e.WaitRun(run, "done")
	src := sideResults(r, "fettle_source")
	if len(src) != 2 {
		t.Fatalf("fettle_source results %v; %s", src, r.EventTypes())
	}
	if !strings.Contains(src[0], ".fettle/src/v0.9.0") || !strings.Contains(src[0], "A newer release exists: v1.2.0") {
		t.Fatalf("first result %q", src[0])
	}
	if !strings.Contains(src[1], "was there already") {
		t.Fatalf("second result %q", src[1])
	}
	if got := toolResults(t, r)["read_file"]; !strings.Contains(got, "The map of the acme test source") {
		t.Fatalf("read_file %q", got)
	}
	// A sub-agent does not get the tool.
	tl, _ := e.App.Agent.Tools.Get("fettle_source")
	if !tl.NoSubagent {
		t.Fatal("a sub-agent gets fettle_source")
	}
}
