package steps

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/agent"
	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/scm"
)

func TestEffectivePRBaseBranch_PerRunOverrideWinsOverRepoConfig(t *testing.T) {
	t.Parallel()
	runBase := "epic/feature"
	sctx := &pipeline.StepContext{
		Run:  &db.Run{PRBaseBranch: &runBase},
		Repo: &db.Repo{DefaultBranch: "main"},
		Config: &config.Config{
			PR: config.PR{BaseBranch: "develop"},
		},
	}
	if got := effectivePRBaseBranch(sctx); got != runBase {
		t.Fatalf("effectivePRBaseBranch = %q, want %q", got, runBase)
	}
}

func TestEffectivePRBaseBranch_RepoConfigWhenNoRunOverride(t *testing.T) {
	t.Parallel()
	sctx := &pipeline.StepContext{
		Run:  &db.Run{},
		Repo: &db.Repo{DefaultBranch: "main"},
		Config: &config.Config{
			PR: config.PR{BaseBranch: "develop"},
		},
	}
	if got := effectivePRBaseBranch(sctx); got != "develop" {
		t.Fatalf("effectivePRBaseBranch = %q, want develop", got)
	}
}

func TestEffectivePRBaseBranch_DefaultBranchWhenUnset(t *testing.T) {
	t.Parallel()
	sctx := &pipeline.StepContext{
		Run:    &db.Run{},
		Repo:   &db.Repo{DefaultBranch: "main"},
		Config: &config.Config{},
	}
	if got := effectivePRBaseBranch(sctx); got != "main" {
		t.Fatalf("effectivePRBaseBranch = %q, want main", got)
	}
}

func TestValidateRunPRBaseBranchName_RejectsInvalidBranch(t *testing.T) {
	t.Parallel()
	_, err := ValidateRunPRBaseBranchName("bad..branch")
	if err == nil {
		t.Fatal("expected error for invalid branch name")
	}
}

func TestPRStep_UsesPerRunBaseBranch(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	ensureLocalBranch(t, dir, "epic/feature", baseSHA)
	env, logFile := fakeGH(t, "")

	sctx := newTestContextWithDBRecords(t, &mockAgent{name: "test"}, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env
	sctx.Config.PR.BaseBranch = "develop"
	runBase := "epic/feature"
	sctx.Run.PRBaseBranch = &runBase

	if _, err := (&PRStep{}).Execute(sctx); err != nil {
		t.Fatal(err)
	}

	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logData), "pr create --head feature --base epic/feature") {
		t.Fatalf("expected per-run base branch in PR creation, got:\n%s", logData)
	}
}

func TestPRStep_PerRunBaseBranchOverridesRepoConfig(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	ensureLocalBranch(t, dir, "epic/feature", baseSHA)
	env, logFile := fakeGH(t, "")

	sctx := newTestContextWithDBRecords(t, &mockAgent{name: "test"}, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env
	sctx.Config.PR.BaseBranch = "develop"
	runBase := "epic/feature"
	sctx.Run.PRBaseBranch = &runBase

	if _, err := (&PRStep{}).Execute(sctx); err != nil {
		t.Fatal(err)
	}

	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(logData), "--base develop") {
		t.Fatalf("repo config base should lose to per-run override, got:\n%s", logData)
	}
}

func TestPRStep_RefusesMismatchedOverrideWithoutRetargeting(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	ensureLocalBranch(t, dir, "epic/feature", baseSHA)
	owned := "https://github.com/test/repo/pull/42"
	env, logFile := fakeGHWithBase(t, owned, "develop")

	sctx := newTestContextWithDBRecords(t, &mockAgent{name: "test"}, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env
	sctx.Run.PRBaseBranch = strptr("epic/feature")
	sctx.Run.PRURL = &owned

	_, err := (&PRStep{}).Execute(sctx)
	if err == nil || !strings.Contains(err.Error(), "epic/feature") || !strings.Contains(err.Error(), "no-mistakes rerun --base-branch 'develop'") {
		t.Fatalf("expected rerun guidance for the live PR, got %v", err)
	}
	assertNoPRWrite(t, logFile)
}

func TestPRStep_StopsWhenPRTargetChangesDuringDraft(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"ordinary", "template"} {
		t.Run(mode, func(t *testing.T) {
			sctx, ag, _ := templateTestContext(t)
			if mode == "ordinary" {
				sctx.Config.PR.Template = ""
			}
			baseFile := filepath.Join(t.TempDir(), "target")
			draft := ag.runFn
			ag.runFn = func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
				if err := os.WriteFile(baseFile, []byte("integration"), 0o600); err != nil {
					t.Fatal(err)
				}
				return draft(ctx, opts)
			}
			env, logFile := fakeGHWithBase(t, "https://github.com/test/repo/pull/42", "main")
			sctx.Env = append(env, "FAKE_CLI_PR_BASE_FILE="+baseFile)
			_, err := (&PRStep{}).Execute(sctx)
			if err == nil || !strings.Contains(err.Error(), "rerun --base-branch 'integration'") || len(ag.calls) != 1 {
				t.Fatalf("expected refusal after drafting, got %v and %d draft calls", err, len(ag.calls))
			}
			assertNoPRWrite(t, logFile)
		})
	}
}

func assertNoPRWrite(t *testing.T, logFile string) {
	t.Helper()
	logData, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	log := string(logData)
	if !strings.Contains(log, "pr list --head feature ") || strings.Contains(log, "pr edit") || strings.Contains(log, "pr create") {
		t.Fatalf("expected branch lookup without edits or creation, got:\n%s", log)
	}
}

func TestPRStep_PrefersPersistedPRWhenFindPRReturnsSibling(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	ensureLocalBranch(t, dir, "epic/feature", baseSHA)
	env, logFile := fakeGHWithBase(t, "https://github.com/test/repo/pull/99", "epic/feature")
	env = append(env, `FAKE_CLI_PR_LIST_JSON=[{"number":99,"url":"https://github.com/test/repo/pull/99","baseRefName":"develop","headRefName":"feature","isCrossRepository":false}]`)

	sctx := newTestContextWithDBRecords(t, &mockAgent{name: "test"}, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env
	runBase := "epic/feature"
	sctx.Run.PRBaseBranch = &runBase
	owned := "https://github.com/test/repo/pull/42"
	sctx.Run.PRURL = &owned

	if _, err := (&PRStep{}).Execute(sctx); err != nil {
		t.Fatal(err)
	}

	logData, readErr := os.ReadFile(logFile)
	if readErr != nil {
		t.Fatal(readErr)
	}
	ghLog := string(logData)
	if strings.Contains(ghLog, "--json baseRefName") {
		t.Fatalf("expected the content read to supply the persisted PR target, got:\n%s", ghLog)
	}
	if strings.Contains(ghLog, "pr edit 99") {
		t.Fatalf("sibling FindPR hit must not be mutated, got:\n%s", ghLog)
	}
	if !strings.Contains(ghLog, "pr edit 42") {
		t.Fatalf("expected persisted PR #42 to be updated, got:\n%s", ghLog)
	}
	if strings.Contains(ghLog, "pr create") {
		t.Fatalf("owned PR must be updated, not duplicated, got:\n%s", ghLog)
	}
}

func TestPRStep_OverrideRequiresTargetFromExistingPR(t *testing.T) {
	t.Parallel()
	dir, base, head := setupGitRepo(t)
	sctx := newTestContextWithDBRecords(t, &mockAgent{name: "test"}, dir, base, head, config.Commands{})
	sctx.Run.PRBaseBranch = strptr("main")
	recordReviewApproval(t, sctx, head)
	env, logFile := fakeGH(t, "https://github.com/test/repo/pull/42")
	sctx.Env = env
	if err := attestHeadBeforePush(sctx, head, nil); err == nil || !strings.Contains(err.Error(), "cannot confirm") {
		t.Fatalf("expected pre-push refusal without a target for the override, got %v", err)
	}
	if _, err := (&PRStep{}).Execute(sctx); err == nil || !strings.Contains(err.Error(), "cannot confirm") {
		t.Fatalf("expected refusal without a target for the override, got %v", err)
	}
	assertNoPRWrite(t, logFile)
}

func TestBindExistingPR_DiscardsClosedListing(t *testing.T) {
	t.Parallel()
	owned := "https://github.com/test/repo/pull/42"
	sctx := &pipeline.StepContext{Run: &db.Run{Branch: "refs/heads/feature", PRURL: &owned}}
	pr := &scm.PR{Number: "42", URL: owned, BaseBranch: "main"}
	host := &prStateHost{state: scm.PRStateClosed}
	if got, err := bindExistingPR(context.Background(), sctx, host, pr, "main"); err != nil || got != nil {
		t.Fatalf("closed listing selected for update: %+v, %v", got, err)
	}
	pr.HasOtherOpen = true
	if got, err := bindExistingPR(context.Background(), sctx, host, pr, "main"); err == nil || got != nil {
		t.Fatalf("discarded evidence of another open PR: %+v, %v", got, err)
	}
	pr.HasOtherOpen = false
	sctx.Run.PRBaseBranch = strptr("main")
	if got, err := bindExistingPR(context.Background(), sctx, host, pr, "main"); err == nil || got != nil {
		t.Fatalf("expected stale identity refusal for an ordinary override: %+v, %v", got, err)
	}
	pr.HasOtherOpen = true
	host.state = scm.PRStateOpen
	if got, err := bindExistingPR(context.Background(), sctx, host, pr, "main"); err != nil || got != pr {
		t.Fatalf("open saved PR lost precedence: %+v, %v", got, err)
	}
}

func TestBindExistingPR_PrefersPersistedURLOverSibling(t *testing.T) {
	t.Parallel()
	owned := "https://github.com/test/repo/pull/42"
	sctx := &pipeline.StepContext{Ctx: context.Background(), Run: &db.Run{PRURL: &owned}, Log: func(string) {}}
	sibling := &scm.PR{Number: "99", URL: "https://github.com/test/repo/pull/99", BaseBranch: "develop"}
	host := &prStateHost{state: scm.PRStateOpen}

	got, err := bindExistingPR(context.Background(), sctx, host, sibling, "main")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || !samePRIdentity(owned, got) {
		t.Fatalf("bindExistingPR = %+v, want persisted %s", got, owned)
	}
	if got == sibling {
		t.Fatal("bindExistingPR returned the sibling pointer")
	}
	if host.stateCalls != 1 {
		t.Fatalf("GetPRState calls = %d, want 1 before prefer-owned", host.stateCalls)
	}
}

func TestPRStep_StaleIdentityRefusesAnotherPRWithOverride(t *testing.T) {
	t.Parallel()
	for _, state := range []scm.PRState{scm.PRStateClosed, scm.PRStateMerged} {
		t.Run(string(state), func(t *testing.T) {
			owned := "https://github.com/test/repo/pull/42"
			sctx := &pipeline.StepContext{
				Run: &db.Run{PRURL: &owned, PRBaseBranch: strptr("epic/feature")},
				Log: func(string) {},
			}
			host := &prStateHost{state: state}
			discovered := &scm.PR{
				Number:     "99",
				URL:        "https://github.com/test/repo/pull/99",
				BaseBranch: "develop",
			}

			bound, err := bindExistingPR(context.Background(), sctx, host, discovered, "epic/feature")
			if err == nil {
				t.Fatal("expected stale identity to prevent an update")
			}
			if bound != nil {
				t.Fatalf("bindExistingPR = %+v, want nil for a stale identity", bound)
			}
			if host.stateCalls != 1 {
				t.Fatalf("GetPRState calls = %d, want 1", host.stateCalls)
			}
			if !strings.Contains(err.Error(), "stale") && !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(string(state))) {
				t.Fatalf("error = %v, want stale/closed/merged identity", err)
			}
		})
	}
}

func TestBindExistingPR_OverrideRequiresReadableTarget(t *testing.T) {
	t.Parallel()
	owned := "https://gitea.example.com/owner/repo/pulls/7"
	sctx := &pipeline.StepContext{Run: &db.Run{PRURL: &owned, PRBaseBranch: strptr("epic/feature")}}
	pr := &scm.PR{Number: "7", URL: owned}
	if _, err := bindExistingPR(context.Background(), sctx, &prStateHost{state: scm.PRStateOpen}, pr, "epic/feature"); err == nil {
		t.Fatal("expected refusal without a confirmed target for the override")
	}
}

type prStateHost struct {
	scm.Host
	stateCalls int
	state      scm.PRState
}

func (h *prStateHost) GetPRState(_ context.Context, _ *scm.PR) (scm.PRState, error) {
	h.stateCalls++
	return h.state, nil
}

func strptr(s string) *string { return &s }

func TestPRStep_SkipsWhenBranchEqualsPerRunBase(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	env, _ := fakeGH(t, "")

	sctx := newTestContextWithDBRecords(t, &mockAgent{name: "test"}, dir, baseSHA, headSHA, config.Commands{})
	sctx.Env = env
	sctx.Run.Branch = "epic/feature"
	runBase := "epic/feature"
	sctx.Run.PRBaseBranch = &runBase

	outcome, err := (&PRStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if !outcome.Skipped {
		t.Fatal("expected PR step to skip when branch equals per-run base")
	}
}

func TestCIStep_AutoFixStillPrefersExistingPRForgeBase(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	upstream := t.TempDir()
	gitCmd(t, upstream, "init", "--bare")
	gitCmd(t, dir, "remote", "add", "origin", upstream)
	gitCmd(t, dir, "push", "origin", "main")
	gitCmd(t, dir, "checkout", "-b", "develop")
	if err := os.WriteFile(filepath.Join(dir, "develop.txt"), []byte("develop\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "develop")
	developTip := gitCmd(t, dir, "rev-parse", "HEAD")
	gitCmd(t, dir, "push", "origin", "develop")

	sctx := newTestContext(t, &mockAgent{name: "test"}, dir, baseSHA, headSHA, config.Commands{})
	sctx.Repo.UpstreamURL = "https://github.com/test/repo.git"
	sctx.Run.Branch = "refs/heads/feature"
	runBase := "epic/feature"
	sctx.Run.PRBaseBranch = &runBase
	sctx.Config.PR.BaseBranch = "main"
	sctx.Config.AutoFix = config.AutoFix{CI: 1}
	pr := &scm.PR{Number: "42", URL: "https://github.com/test/repo/pull/42", BaseBranch: "develop"}

	var prompt string
	sctx.Agent = &mockAgent{name: "test", runFn: func(ctx context.Context, opts agent.RunOpts) (*agent.Result, error) {
		prompt = opts.Prompt
		return &agent.Result{}, nil
	}}
	sctx.Env = fakeCIGHMergeable(t, "OPEN", `[{"name":"build","state":"SUCCESS","bucket":"pass"}]`, "CONFLICTING")
	host, skip := buildHost(sctx, scm.ProviderGitHub)
	if host == nil {
		t.Fatal(skip)
	}
	if _, err := (&CIStep{}).autoFixCI(sctx, host, pr, ciTargetsFor(nil, true)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "base commit: "+developTip) {
		t.Fatalf("expected existing PR forge base %s to win over per-run override, got:\n%s", developTip, prompt)
	}
}

func TestRebaseStep_UsesPerRunPRBaseBranch(t *testing.T) {
	t.Parallel()
	upstream := t.TempDir()
	gitCmd(t, upstream, "init", "--bare")

	dir := t.TempDir()
	gitCmd(t, dir, "init")
	gitCmd(t, dir, "config", "user.name", "test")
	gitCmd(t, dir, "config", "user.email", "test@test.com")
	gitCmd(t, dir, "checkout", "-b", "main")
	gitCmd(t, dir, "remote", "add", "origin", upstream)
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "base")
	gitCmd(t, dir, "push", "origin", "main")

	gitCmd(t, dir, "checkout", "-b", "epic/feature")
	if err := os.WriteFile(filepath.Join(dir, "epic.txt"), []byte("epic\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "epic integration")
	epicSHA := gitCmd(t, dir, "rev-parse", "HEAD")
	gitCmd(t, dir, "push", "origin", "epic/feature")

	gitCmd(t, dir, "checkout", "-b", "task")
	if err := os.WriteFile(filepath.Join(dir, "task.txt"), []byte("task\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, dir, "add", "-A")
	gitCmd(t, dir, "commit", "-m", "task")
	headSHA := gitCmd(t, dir, "rev-parse", "HEAD")

	sctx := newTestContextWithDBRecords(t, &mockAgent{name: "test"}, dir, epicSHA, headSHA, config.Commands{})
	sctx.Run.Branch = "refs/heads/task"
	sctx.Repo.UpstreamURL = upstream
	sctx.Config.PR.BaseBranch = "main"
	runBase := "epic/feature"
	sctx.Run.PRBaseBranch = &runBase

	outcome, err := (&RebaseStep{}).Execute(sctx)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.NeedsApproval {
		t.Fatalf("unexpected approval: %s", outcome.Findings)
	}
	if got := gitCmd(t, dir, "merge-base", "HEAD", "origin/epic/feature"); got != epicSHA {
		t.Fatalf("merge-base with per-run base = %s, want epic %s", got, epicSHA)
	}
}
