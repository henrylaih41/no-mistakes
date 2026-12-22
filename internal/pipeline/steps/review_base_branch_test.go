package steps

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/config"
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
			raw, err := json.Marshal(findings)
			if err != nil {
				t.Fatal(err)
			}
			ag := newStaticReviewAgent(string(raw))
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
			prompt := lastReviewPrompt(t, ag)
			scope := fmt.Sprintf("branch changes between %s and %s", wantBase, head)
			if !strings.Contains(prompt, scope) || !strings.Contains(prompt, "- base branch: "+tc.wantBranch+"\n") {
				t.Fatalf("review prompt must name %s and scope the review to %q", tc.wantBranch, scope)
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
