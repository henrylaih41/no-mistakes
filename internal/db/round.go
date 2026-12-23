package db

import (
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/kunchenguid/no-mistakes/internal/types"
)

const (
	RoundSelectionSourceUser    = "user"
	RoundSelectionSourceAutoFix = "auto_fix"
	// RoundSelectionSourceUserOverride is a user selection made at the review
	// fix-round cap gate, where a fix needs an explicit reason
	// (StepRound.FixOverrideReason). It is a human decision like
	// RoundSelectionSourceUser; IsUserFixSelection reads both.
	RoundSelectionSourceUserOverride = "user_override"
	// RoundSelectionSourceUserDeclined records that a human resolved the
	// round's approval gate without selecting any finding to fix: approve,
	// skip, or abort. Before this existed, those three resolutions wrote no
	// finding-level state at all, so "the human declined every finding" and
	// "there were no findings" were the same row and no later step or run
	// could tell them apart. The decline itself is still stored the way a
	// partial selection stores one, as the complement of
	// SelectedFindingIDs, so this source is written with an explicit empty
	// JSON array rather than a NULL.
	RoundSelectionSourceUserDeclined = "user_declined"
)

// DeclinedSelectionJSON is the SelectedFindingIDs value written alongside
// RoundSelectionSourceUserDeclined. It must be an empty JSON *array* and not
// an empty string: readers derive the declined set as
// findings_json minus selected_finding_ids, and a NULL column means "no
// decision was recorded" rather than "nothing was selected".
const DeclinedSelectionJSON = "[]"

type ReviewBase struct {
	Branch string
	SHA    string
}

// StepRound represents one execution round within a pipeline step.
type StepRound struct {
	ID           string
	StepResultID string
	Round        int
	// Trigger is "initial", "auto_fix", or "answer" (a review turn resumed
	// once every question it left open was answered - not a fix round, since
	// no code changed); legacy "user_fix" is treated as "auto_fix".
	Trigger          string
	FindingsJSON     *string // nullable - findings produced by this round
	ReviewedHeadSHA  *string // non-authoritative commit candidate captured by a review round
	ReviewBase       ReviewBase
	StartingHeadSHA  *string
	TrustedConfigSHA *string
	GlobalConfigYAML []byte
	RepoConfigYAML   []byte
	// UserFindingsJSON, when non-nil, is the merged finding list that was
	// dispatched to the fix agent after the user edited per-finding
	// instructions or added their own findings. It includes both the
	// selected agent-produced findings (with any attached user
	// instructions) and the user-authored findings.
	UserFindingsJSON *string
	// SelectedFindingIDs, when non-nil, is a JSON array of finding IDs that
	// were chosen (by the user or auto-fix filter) to be fixed AFTER this
	// round. It is populated on the round whose findings triggered the next
	// round, so that later rounds' prompts can tell which findings were
	// deliberately left unselected.
	SelectedFindingIDs *string
	SelectionSource    *string
	// FixOverrideReason is the operator's reason for a fix selected past the
	// review fix-round cap; set only with RoundSelectionSourceUserOverride.
	FixOverrideReason *string
	// FixSummary, when non-nil, records a fix round's result.
	FixSummary      *string
	RepairPublished bool
	DurationMS      int64
	CreatedAt       int64
}

// StepRoundStats summarizes execution rounds for a step. It lets status
// surfaces show whether a running/fixing step is in an initial pass or a fix
// pass without reloading every round in callers.
type StepRoundStats struct {
	TotalRounds        int
	FixRounds          int
	LatestRound        int
	LatestTrigger      string
	LatestSelection    string
	LatestRoundAt      int64
	LatestFixRound     int
	LatestFixRoundAt   int64
	SelectedForFix     bool
	AutoSelectedForFix bool
	PendingFixSource   string
}

// IsUserFixSelection reports whether a round's selection source records a
// human choosing findings to fix, with or without a fix-round-cap override.
func IsUserFixSelection(source string) bool {
	return source == RoundSelectionSourceUser || source == RoundSelectionSourceUserOverride
}

// IsFixRound reports whether this round was a fix attempt. Legacy "user_fix"
// rounds count: they were fix rounds dispatched by an explicit user selection.
func (r *StepRound) IsFixRound() bool {
	return r.Trigger == "auto_fix" || r.Trigger == "user_fix"
}

// StepFixSummaries returns one result per fix round for a step, in round order.
func (d *DB) StepFixSummaries(stepResultID string) ([]string, error) {
	rounds, err := d.GetRoundsByStep(stepResultID)
	if err != nil {
		return nil, err
	}
	var summaries []string
	for _, r := range rounds {
		if !r.IsFixRound() {
			continue
		}
		summary := ""
		if r.FixSummary != nil {
			summary = *r.FixSummary
		}
		summaries = append(summaries, summary)
	}
	return summaries, nil
}

// StepRoundStats returns aggregate round information for a step result.
func (d *DB) StepRoundStats(stepResultID string) (StepRoundStats, error) {
	rounds, err := d.GetRoundsByStep(stepResultID)
	if err != nil {
		return StepRoundStats{}, err
	}
	var stats StepRoundStats
	latestSelectedRound := 0
	latestSelectedSource := ""
	for _, r := range rounds {
		stats.TotalRounds++
		stats.LatestRound = r.Round
		stats.LatestTrigger = r.Trigger
		stats.LatestRoundAt = r.CreatedAt
		if r.SelectionSource != nil {
			stats.LatestSelection = *r.SelectionSource
		}
		if hasSelectedFinding(r.SelectedFindingIDs) {
			stats.SelectedForFix = true
			stats.AutoSelectedForFix = r.SelectionSource != nil && *r.SelectionSource == RoundSelectionSourceAutoFix
			latestSelectedRound = r.Round
			latestSelectedSource = stats.LatestSelection
		}
		if r.IsFixRound() {
			stats.FixRounds++
			stats.LatestFixRound = stats.FixRounds
			stats.LatestFixRoundAt = r.CreatedAt
		}
	}
	if latestSelectedRound == stats.LatestRound {
		stats.PendingFixSource = latestSelectedSource
	}
	return stats, nil
}

func hasSelectedFinding(raw *string) bool {
	if raw == nil {
		return false
	}
	var ids []string
	if json.Unmarshal([]byte(*raw), &ids) != nil {
		return false
	}
	for _, id := range ids {
		if id != "" {
			return true
		}
	}
	return false
}

// InsertStepRound creates a new round record for a step result. fixSummary may
// be nil for non-fix rounds or when the agent produced no summary.
func (d *DB) InsertStepRound(stepResultID string, round int, trigger string, findingsJSON *string, fixSummary *string, durationMS int64) (*StepRound, error) {
	return d.InsertStepRoundWithRepair(stepResultID, round, trigger, findingsJSON, fixSummary, false, durationMS)
}

func (d *DB) InsertStepRoundWithRepair(stepResultID string, round int, trigger string, findingsJSON *string, fixSummary *string, repairPublished bool, durationMS int64) (*StepRound, error) {
	return d.InsertRound(StepRound{
		StepResultID: stepResultID, Round: round, Trigger: trigger, FindingsJSON: findingsJSON,
		FixSummary: fixSummary, RepairPublished: repairPublished, DurationMS: durationMS,
	})
}

// InsertReviewStepRound persists a review round's examined commit as a
// non-authoritative candidate. A recovered parked gate can promote this exact
// candidate only after approval; merely storing it grants no push authority.
func (d *DB) InsertReviewStepRound(stepResultID string, round int, trigger string, findingsJSON *string, fixSummary *string, reviewedHeadSHA string, durationMS int64) (*StepRound, error) {
	return d.InsertReviewStepRoundWithProvenance(stepResultID, round, trigger, findingsJSON, fixSummary, reviewedHeadSHA, "", "", nil, nil, durationMS)
}

func (d *DB) InsertReviewStepRoundWithProvenance(stepResultID string, round int, trigger string, findingsJSON *string, fixSummary *string, reviewedHeadSHA, startingHeadSHA, trustedConfigSHA string, globalConfigYAML, repoConfigYAML []byte, durationMS int64) (*StepRound, error) {
	var reviewed, starting, trusted *string
	if reviewedHeadSHA != "" {
		reviewed = &reviewedHeadSHA
	}
	if startingHeadSHA != "" {
		starting = &startingHeadSHA
	}
	if trustedConfigSHA != "" {
		trusted = &trustedConfigSHA
	}
	return d.InsertRound(StepRound{
		StepResultID: stepResultID, Round: round, Trigger: trigger, FindingsJSON: findingsJSON,
		ReviewedHeadSHA: reviewed, StartingHeadSHA: starting, TrustedConfigSHA: trusted,
		GlobalConfigYAML: globalConfigYAML, RepoConfigYAML: repoConfigYAML, FixSummary: fixSummary, DurationMS: durationMS,
	})
}

func (d *DB) InsertRound(r StepRound) (*StepRound, error) {
	r.ID = newID()
	r.CreatedAt = now()
	r.GlobalConfigYAML = append([]byte(nil), r.GlobalConfigYAML...)
	r.RepoConfigYAML = append([]byte(nil), r.RepoConfigYAML...)
	_, err := d.sql.Exec(
		`INSERT INTO step_rounds (id, step_result_id, round, trigger_type, findings_json, reviewed_head_sha, review_base_branch, review_base_sha, starting_head_sha, trusted_config_sha, global_config_yaml, repo_config_yaml, user_findings_json, selected_finding_ids, selection_source, fix_override_reason, fix_summary, repair_published, duration_ms, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.StepResultID, r.Round, r.Trigger, r.FindingsJSON, r.ReviewedHeadSHA, r.ReviewBase.Branch, r.ReviewBase.SHA, r.StartingHeadSHA, r.TrustedConfigSHA, r.GlobalConfigYAML, r.RepoConfigYAML, r.UserFindingsJSON, r.SelectedFindingIDs, r.SelectionSource, r.FixOverrideReason, r.FixSummary, r.RepairPublished, r.DurationMS, r.CreatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("insert step round: %w", err)
	}
	return &r, nil
}

func (d *DB) ApprovedReviewBaseBranch(runID string) (branch string, approved bool, err error) {
	err = d.sql.QueryRow(`SELECT COALESCE(sr.review_base_branch, '') FROM runs r
		LEFT JOIN step_results s ON s.run_id = r.id AND s.step_name = ?
		LEFT JOIN step_rounds sr ON sr.step_result_id = s.id AND sr.reviewed_head_sha = r.review_approved_head_sha
		WHERE r.id = ? AND r.review_approved_head_sha <> ''
		ORDER BY sr.round DESC LIMIT 1`, types.StepReview, runID).Scan(&branch)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	return branch, err == nil, err
}

// SetStepRoundSelection records which findings were selected for fix AFTER the
// given round produced its findings, along with whether that selection came
// from the user or auto-fix filtering.
//
// Passing nil or an empty *string* clears both columns, which means "no
// decision was recorded". Passing DeclinedSelectionJSON ("[]") with a source
// is different and deliberate: it records a real decision that selected
// nothing, so readers can distinguish a decline from an unresolved round.
func (d *DB) SetStepRoundSelection(id string, selectedFindingIDs *string, source string) error {
	var selectionSource *string
	if selectedFindingIDs != nil && *selectedFindingIDs != "" && source != "" {
		selectionSource = &source
	}
	if _, err := d.sql.Exec(
		`UPDATE step_rounds SET selected_finding_ids = ?, selection_source = ? WHERE id = ?`,
		selectedFindingIDs, selectionSource, id,
	); err != nil {
		return fmt.Errorf("set step round selection: %w", err)
	}
	return nil
}

// SetStepRoundUserDecision records the user's resolution of a round: which
// findings were selected for fix, how the selection was made, and the merged
// finding list dispatched to the fix agent. The same empty-string versus
// DeclinedSelectionJSON distinction described on SetStepRoundSelection
// applies here.
func (d *DB) SetStepRoundUserDecision(id string, selectedFindingIDs *string, source string, userFindingsJSON *string) error {
	var selectionSource *string
	if selectedFindingIDs != nil && *selectedFindingIDs != "" && source != "" {
		selectionSource = &source
	}
	if _, err := d.sql.Exec(
		`UPDATE step_rounds SET selected_finding_ids = ?, selection_source = ?, user_findings_json = ? WHERE id = ?`,
		selectedFindingIDs, selectionSource, userFindingsJSON, id,
	); err != nil {
		return fmt.Errorf("set step round user decision: %w", err)
	}
	return nil
}

// SetStepRoundFixOverride records a user's fix selection past the review
// fix-round cap together with the reason that authorized it, in one write so
// the override round is never persisted unattributed.
func (d *DB) SetStepRoundFixOverride(id string, selectedFindingIDs *string, userFindingsJSON *string, reason string) error {
	if reason == "" {
		return fmt.Errorf("set step round fix override: empty reason")
	}
	res, err := d.sql.Exec(
		`UPDATE step_rounds SET selected_finding_ids = ?, selection_source = ?, user_findings_json = ?, fix_override_reason = ? WHERE id = ?`,
		selectedFindingIDs, RoundSelectionSourceUserOverride, userFindingsJSON, reason, id,
	)
	if err != nil {
		return fmt.Errorf("set step round fix override: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("set step round fix override: round %s not found", id)
	}
	return nil
}

// SetStepRoundSelectedFindingIDs preserves the old API for callers that do not
// need to distinguish how the selection was made.
func (d *DB) SetStepRoundSelectedFindingIDs(id string, selectedFindingIDs *string) error {
	return d.SetStepRoundSelection(id, selectedFindingIDs, RoundSelectionSourceUser)
}

// SetStepRoundUserFindings records the merged finding list (with user
// instructions attached and user-added findings appended) that was
// dispatched to the fix agent for the round. Passing nil clears the column.
func (d *DB) SetStepRoundUserFindings(id string, userFindingsJSON *string) error {
	if _, err := d.sql.Exec(
		`UPDATE step_rounds SET user_findings_json = ? WHERE id = ?`,
		userFindingsJSON, id,
	); err != nil {
		return fmt.Errorf("set step round user findings: %w", err)
	}
	return nil
}

// GetRoundsByStep returns all rounds for a step result, ordered by round number.
func (d *DB) GetRoundsByStep(stepResultID string) ([]*StepRound, error) {
	rows, err := d.sql.Query(
		`SELECT id, step_result_id, round, trigger_type, findings_json, reviewed_head_sha, review_base_branch, review_base_sha, starting_head_sha, trusted_config_sha, global_config_yaml, repo_config_yaml, user_findings_json, selected_finding_ids, selection_source, fix_override_reason, fix_summary, repair_published, duration_ms, created_at FROM step_rounds WHERE step_result_id = ? ORDER BY round`,
		stepResultID,
	)
	if err != nil {
		return nil, fmt.Errorf("get rounds by step: %w", err)
	}
	defer rows.Close()
	var rounds []*StepRound
	for rows.Next() {
		r := &StepRound{}
		if err := rows.Scan(&r.ID, &r.StepResultID, &r.Round, &r.Trigger, &r.FindingsJSON, &r.ReviewedHeadSHA, &r.ReviewBase.Branch, &r.ReviewBase.SHA, &r.StartingHeadSHA, &r.TrustedConfigSHA, &r.GlobalConfigYAML, &r.RepoConfigYAML, &r.UserFindingsJSON, &r.SelectedFindingIDs, &r.SelectionSource, &r.FixOverrideReason, &r.FixSummary, &r.RepairPublished, &r.DurationMS, &r.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan step round: %w", err)
		}
		rounds = append(rounds, r)
	}
	return rounds, rows.Err()
}
