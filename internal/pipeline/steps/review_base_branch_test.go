package steps

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// The integration branch already has the template's first change. Only the
// next commit belongs to a PR that targets integration.
func TestReviewStep_ScopesAgainstPRBase(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, configured, override, wantBranch string
	}{
		{"default", "", "", "main"},
		{"configured", "integration", "", "integration"},
		{"override", "main", "integration", "integration"},
		{"override back to default", "integration", "main", "main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, mainTip, integrationTip := setupGitRepo(t)
			gitCmd(t, dir, "branch", "integration")
			writeFixtureFile(t, dir, "change.txt", "new work\n")
			gitCmd(t, dir, "add", "change.txt")
			gitCmd(t, dir, "commit", "-m", "feature change")
			head := gitCmd(t, dir, "rev-parse", "HEAD")

			wantBase := integrationTip
			wantPaths := []string{"change.txt"}
			if tc.wantBranch == "main" {
				wantBase = mainTip
				wantPaths = append(wantPaths, "feature.txt")
			}
			findings := cleanReviewFindings()
			findings.ReviewedPaths = wantPaths
			ag := newStaticReviewAgent(findingsJSON(t, findings))
			// A repeat submission has no push delta. Review must still cover
			// the full change against the chosen branch.
			sctx := newTestContextWithDBRecords(t, ag, dir, head, head, config.Commands{})
			sctx.Config.PR.BaseBranch = tc.configured
			if tc.override != "" {
				sctx.Run.PRBaseBranch = &tc.override
			}

			out, err := (&ReviewStep{}).Execute(sctx)
			if err != nil {
				t.Fatal(err)
			}
			if got := slices.Sorted(slices.Values(out.ReviewablePaths)); !slices.Equal(got, wantPaths) || out.NeedsApproval {
				t.Fatalf("reviewable paths = %v, needs approval = %t, want %v with full coverage", got, out.NeedsApproval, wantPaths)
			}
			if out.ReviewBase.Branch != tc.wantBranch || out.ReviewBase.SHA != wantBase {
				t.Fatalf("review base = %+v, want %s at %s", out.ReviewBase, tc.wantBranch, wantBase)
			}
			prompt := lastReviewPrompt(t, ag)
			scope := fmt.Sprintf("branch changes between %s and %s", wantBase, head)
			if !strings.Contains(prompt, scope) || !strings.Contains(prompt, "- base branch: "+tc.wantBranch+"\n") {
				t.Fatalf("review prompt must name %s and scope the review to %q", tc.wantBranch, scope)
			}
			if tc.override != "" {
				return
			}

			recordReviewOutcome(t, sctx, out)
			sctx.Config.PR.BaseBranch = "integration"
			if tc.wantBranch == "integration" {
				sctx.Config.PR.BaseBranch = "main"
			}
			sctx.Config.Commands = config.Commands{Test: "exit 0", Lint: "exit 0"}
			sctx.Fixing = true
			sctx.PreviousFindings = `{"findings":[{"severity":"warning","description":"repair the change","action":"ask-user"}]}`
			gate := &CustomGateStep{Gate: config.Gate{Name: "check", After: types.StepLint, Command: "exit 0"}}
			for _, step := range []pipeline.Step{&TestStep{}, &DocumentStep{}, &LintStep{}, gate} {
				t.Run(string(step.Name())+" repair after config change", func(t *testing.T) {
					start := len(ag.calls)
					if _, err := step.Execute(sctx); err != nil {
						t.Fatal(err)
					}
					if len(ag.calls) == start {
						t.Fatal("expected a repair turn")
					}
					for _, call := range ag.calls[start:] {
						if !strings.Contains(call.Prompt, "- base commit: "+wantBase+"\n") {
							t.Fatalf("%s must compare against %s on %s", call.Purpose, wantBase, tc.wantBranch)
						}
						if step.Name() == types.StepDocument && !strings.Contains(call.Prompt, "- base branch: "+tc.wantBranch+"\n") {
							t.Fatalf("document repair must name the reviewed branch %s", tc.wantBranch)
						}
					}
				})
			}
		})
	}
}

func TestReviewStep_StopsWhenPRBaseDisappears(t *testing.T) {
	t.Parallel()
	dir, base, head := setupGitRepo(t)
	ag := newStaticReviewAgent("")
	sctx := newTestContextWithDBRecords(t, ag, dir, base, head, config.Commands{})
	target := "removed-integration"
	sctx.Run.PRBaseBranch = &target

	_, err := (&ReviewStep{}).Execute(sctx)
	if err == nil || !strings.Contains(err.Error(), target) || len(ag.calls) != 0 {
		t.Fatalf("expected a fetch error for %q before review, got %v and %d calls", target, err, len(ag.calls))
	}
}

func integrationAfterRebase(t *testing.T, ag *mockAgent) (mergeFixture, *pipeline.StepContext) {
	t.Helper()
	f := newMergeFixture(t, false)
	gitCmd(t, f.upstream, "update-ref", "refs/heads/integration", f.baseSHA)
	sctx := newTestContextWithDBRecords(t, ag, f.dir, f.headSHA, f.headSHA, config.Commands{})
	sctx.Repo.UpstreamURL = f.upstream
	sctx.Run.Branch = "refs/heads/integration"
	sctx.Config.PR.BaseBranch = "integration"
	out, err := (&RebaseStep{}).Execute(sctx)
	if err != nil || out.NeedsApproval || out.SkipRemaining {
		t.Fatalf("expected rebase to proceed to review, got %+v, %v", out, err)
	}
	return f, sctx
}

func TestReviewStep_PRBaseFetchPreservesPushLease(t *testing.T) {
	t.Parallel()
	findings := cleanReviewFindings()
	findings.ReviewedPaths = []string{"feature.txt"}
	f, sctx := integrationAfterRebase(t, newStaticReviewAgent(findingsJSON(t, findings)))
	advanced := gitCmd(t, f.upstream, "commit-tree", "main^{tree}", "-p", f.baseSHA, "-m", "other contributor")
	gitCmd(t, f.upstream, "update-ref", sctx.Run.Branch, advanced, f.baseSHA)

	out, err := (&ReviewStep{}).Execute(sctx)
	if err != nil || out.NeedsApproval || !slices.Equal(out.ReviewablePaths, findings.ReviewedPaths) {
		t.Fatalf("review of feature change = %+v, %v", out, err)
	}
	if got := gitCmd(t, f.dir, "rev-parse", "refs/remotes/origin/integration"); got != f.baseSHA {
		t.Fatalf("review moved the push lease from %s to %s", f.baseSHA, got)
	}
	if refs := gitCmd(t, f.dir, "for-each-ref", "refs/no-mistakes/fetch"); refs != "" {
		t.Fatalf("review left comparison refs: %s", refs)
	}
	recordReviewOutcome(t, sctx, out)
	if _, err := (&PushStep{}).Execute(sctx); err == nil || !strings.Contains(err.Error(), "refusing to force-push") {
		t.Fatalf("expected refusal to discard the new integration commit, got %v", err)
	}
	if got := gitCmd(t, f.upstream, "rev-parse", sctx.Run.Branch); got != advanced {
		t.Fatalf("remote integration = %s, want %s", got, advanced)
	}
}

func TestReviewStep_StopsWhenPRBaseHasUnrelatedHistory(t *testing.T) {
	t.Parallel()
	for _, stale := range []bool{false, true} {
		t.Run(fmt.Sprintf("staleLocal=%t", stale), func(t *testing.T) {
			ag := newStaticReviewAgent("")
			f, sctx := integrationAfterRebase(t, ag)
			if stale {
				gitCmd(t, f.dir, "branch", "integration", f.headSHA)
			}
			unrelated := gitCmd(t, f.upstream, "commit-tree", "main^{tree}", "-m", "replacement history")
			gitCmd(t, f.upstream, "update-ref", sctx.Run.Branch, unrelated, f.baseSHA)

			gate := &CustomGateStep{Gate: config.Gate{Name: "check", Command: "true"}}
			for _, step := range []pipeline.Step{&ReviewStep{}, &TestStep{}, &DocumentStep{}, &LintStep{}, gate, &RebaseStep{}} {
				sctx.Fixing = step == gate
				out, err := step.Execute(sctx)
				if err == nil || !strings.Contains(err.Error(), "merge base") || !strings.Contains(err.Error(), "integration") || len(ag.calls) != 0 {
					t.Fatalf("%s must refuse unrelated history before approval, got %+v, %v, %d agent calls", step.Name(), out, err, len(ag.calls))
				}
			}
		})
	}
}
