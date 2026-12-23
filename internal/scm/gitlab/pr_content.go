package gitlab

import (
	"context"
	"fmt"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/scm"
)

// GetPRContent reads glab's single-MR JSON description, never rendered HTML.
// A missing/null description is unproven, not an empty author narrative.
func (h *Host) GetPRContent(ctx context.Context, pr *scm.PR) (scm.PRContent, error) {
	id, err := mergeRequestNumber(pr)
	if err != nil {
		return scm.PRContent{}, err
	}
	mr, err := h.viewMR(ctx, id)
	if err != nil {
		return scm.PRContent{}, err
	}
	if fmt.Sprint(mr.IID) == id {
		pr.State = normalizePRState(mr.State)
		if strings.TrimSpace(mr.Title) != "" && mr.Description != nil {
			pr.ObserveBaseBranch(mr.TargetBranch)
			return scm.PRContent{Title: mr.Title, Body: *mr.Description}, nil
		}
	}
	return scm.PRContent{}, fmt.Errorf("glab mr view: incomplete or mismatched raw content")
}

var _ scm.PRContentReader = (*Host)(nil)
