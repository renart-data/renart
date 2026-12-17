package scheduler

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
)

var ErrRunResumeUnavailable = errors.New("run resume is unavailable")

// RunResumeUnavailableError explains why a finished run cannot be continued.
// Like ExactReexecutionUnavailableError it never carries private RunSpec data.
type RunResumeUnavailableError struct {
	Reason string
}

func (e *RunResumeUnavailableError) Error() string {
	if e == nil || strings.TrimSpace(e.Reason) == "" {
		return ErrRunResumeUnavailable.Error()
	}
	return fmt.Sprintf("%s: %s", ErrRunResumeUnavailable, strings.TrimSpace(e.Reason))
}

func (e *RunResumeUnavailableError) Unwrap() error { return ErrRunResumeUnavailable }

// PipelineRunResume describes the "resume failed" action on run details.
// Applicable says continuing makes sense for this run at all (it finished
// without success and part of its plan completed); Available says it can be
// done now, exactly. When Applicable is true and Available is false, Reason
// says what changed and the current-settings re-run is the remaining option.
type PipelineRunResume struct {
	Applicable bool   `json:"applicable"`
	Available  bool   `json:"available"`
	Reason     string `json:"reason,omitempty"`
	// ReusedUnits completed earlier and are kept; RunUnits will run.
	ReusedUnits int `json:"reused_units,omitempty"`
	RunUnits    int `json:"run_units,omitempty"`
	// InterruptedUnits are among RunUnits and had already started before the
	// run ended (whether they failed, were stopped, or were cut off), so they
	// start again from the beginning. InterruptedAssets names their assets so
	// the person can check the ones that append before resuming.
	InterruptedUnits  int      `json:"interrupted_units,omitempty"`
	InterruptedAssets []string `json:"interrupted_assets,omitempty"`
}

// RunResumeCompletedAsset names the last completed unit of an asset the resumed
// run will keep, so the server can prove nothing else has written its target.
type RunResumeCompletedAsset struct {
	AssetName      string
	AssetID        string
	TargetIdentity string
	// SourceRunID and Position identify the execution that produced the result.
	SourceRunID string
	Position    int
}

// RunResumeValidationRequest is private server-to-server input for the
// evidence check that complements RunReexecutionValidationRequest.
type RunResumeValidationRequest struct {
	OriginalRunID string
	Completed     []RunResumeCompletedAsset
}

type resumeCandidate struct {
	// runID is the canonical id of the run being resumed.
	runID  string
	exact  exactReexecutionCandidate
	reused []PipelineRunUnit
	// reusedFrom maps a reused position to the run that executed it.
	reusedFrom map[int]string
	summary    PipelineRunResume
	completed  []RunResumeCompletedAsset
}

// unitSatisfied reports whether a unit's result can be kept: it succeeded, or
// an earlier resume already kept it.
func unitSatisfied(unit PipelineRunUnit) bool {
	return unit.Status == PipelineRunUnitSuccess ||
		(unit.Status == PipelineRunUnitSkipped && unit.ReusedFromRunID != "")
}

func notApplicableResume(reason string) *resumeCandidate {
	return &resumeCandidate{summary: PipelineRunResume{Reason: reason}}
}

// resumeCandidateFor builds the resume capability. A caller that has already
// verified the source and configuration for the same run passes that outcome,
// so the (non-trivial) verification is not repeated; nil verifies here.
func (s *Service) resumeCandidateFor(
	ctx context.Context,
	runID string,
	verified *PipelineRunReexecution,
) (*resumeCandidate, error) {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil, errors.New("run id is required")
	}
	run, _, _, err := s.store.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	switch run.Status {
	case RunStatusFailed, RunStatusCancelled:
	case RunStatusSuccess:
		return notApplicableResume("the run succeeded"), nil
	default:
		return notApplicableResume("the run has not finished"), nil
	}
	plan, found, err := s.store.GetRunPlan(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	if !found || plan.Blocked {
		return notApplicableResume("the run has no executable reviewed plan"), nil
	}
	if plan.Version < PipelineRunPlanVersionV3 {
		return notApplicableResume("the run predates per-unit tracking"), nil
	}
	units, err := s.store.ListRunUnits(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	if len(units) != len(plan.ExecutionUnits) {
		return notApplicableResume("the run's units do not match its plan"), nil
	}

	candidate := &resumeCandidate{runID: run.ID, reusedFrom: make(map[int]string)}
	lastCompleted := make(map[string]RunResumeCompletedAsset)
	var assetOrder []string
	// A kept result can only be proven unchanged when the run pinned the
	// asset's destination exactly. Anything else fails closed.
	unpinned := make(map[string]struct{})
	interrupted := make(map[string]struct{})
	for _, unit := range units {
		if !unitSatisfied(unit) {
			candidate.summary.RunUnits++
			if unit.StartedAt != nil {
				candidate.summary.InterruptedUnits++
				interrupted[unit.AssetName] = struct{}{}
			}
			continue
		}
		sourceRun := run.ID
		if unit.ReusedFromRunID != "" {
			sourceRun = unit.ReusedFromRunID
		}
		candidate.reused = append(candidate.reused, unit)
		candidate.reusedFrom[unit.Position] = sourceRun
		if _, seen := lastCompleted[unit.AssetName]; !seen {
			assetOrder = append(assetOrder, unit.AssetName)
		}
		completed := RunResumeCompletedAsset{
			AssetName: unit.AssetName, AssetID: unit.AssetID,
			SourceRunID: sourceRun, Position: unit.Position,
		}
		entry, pinned := ExecutionTargetSnapshotEntry{}, false
		if run.ExecutionTargetSnapshot != nil {
			entry, pinned = run.ExecutionTargetSnapshot.Entries[unit.AssetName]
		}
		if pinned && entry.TargetFidelity == ExecutionTargetFidelityExact {
			completed.TargetIdentity = entry.TargetIdentity
		} else {
			unpinned[unit.AssetName] = struct{}{}
		}
		lastCompleted[unit.AssetName] = completed
	}
	candidate.summary.InterruptedAssets = sortedKeys(interrupted)
	candidate.summary.ReusedUnits = len(candidate.reused)
	if candidate.summary.ReusedUnits == 0 {
		return notApplicableResume("no unit completed, so there is nothing to keep"), nil
	}
	if candidate.summary.RunUnits == 0 {
		return notApplicableResume("every unit already completed"), nil
	}
	for _, assetName := range assetOrder {
		if completed := lastCompleted[assetName]; completed.TargetIdentity != "" {
			candidate.completed = append(candidate.completed, completed)
		}
	}
	candidate.summary.Applicable = true

	if resumedBy, found, err := s.store.resumedBy(ctx, run.ID); err != nil {
		return nil, err
	} else if found {
		candidate.summary.Reason = fmt.Sprintf("run %s already resumed this run; resume or re-run that one instead", resumedBy)
		return candidate, nil
	}
	if len(unpinned) > 0 {
		candidate.summary.Reason = fmt.Sprintf(
			"the completed result of %s cannot be confirmed because its destination was not recorded exactly",
			strings.Join(sortedKeys(unpinned), ", "))
		return candidate, nil
	}

	exact, err := s.exactReexecutionCandidate(ctx, run.ID)
	if err != nil {
		var unavailable *ExactReexecutionUnavailableError
		if errors.As(err, &unavailable) {
			candidate.summary.Reason = unavailable.Reason
			return candidate, nil
		}
		return nil, err
	}
	candidate.exact = exact
	if verified != nil {
		if verified.Mode != PipelineRunReexecutionExact {
			candidate.summary.Reason = verified.Reason
			return candidate, nil
		}
	} else if s.validateReexecution == nil {
		candidate.summary.Reason = "the original source and selected configuration cannot be verified by this server"
		return candidate, nil
	} else if err := s.validateReexecution(ctx, exact.validation); err != nil {
		candidate.summary.Reason = err.Error()
		return candidate, nil
	}
	if s.validateResume == nil {
		candidate.summary.Reason = "the completed results cannot be verified by this server"
		return candidate, nil
	}
	if err := s.validateResume(ctx, RunResumeValidationRequest{
		OriginalRunID: run.ID,
		Completed:     candidate.completed,
	}); err != nil {
		candidate.summary.Reason = err.Error()
		return candidate, nil
	}
	candidate.summary.Available = true
	return candidate, nil
}

// GetRunResume derives the run-details action from durable state and verifies
// that the completed results still hold. reexecution is the outcome of
// GetRunReexecution for the same run, which already verified the original
// source and configuration.
func (s *Service) GetRunResume(ctx context.Context, runID string, reexecution PipelineRunReexecution) (PipelineRunResume, error) {
	if s == nil || s.store == nil {
		return PipelineRunResume{}, errors.New("scheduler is not configured")
	}
	candidate, err := s.resumeCandidateFor(ctx, runID, &reexecution)
	if err != nil {
		return PipelineRunResume{}, err
	}
	return candidate.summary, nil
}

// ResumeRun admits a new manual run that keeps the original reviewed plan and
// every completed unit, and runs only the failed, cancelled and skipped ones.
// The completed units are recorded on the new run as skipped rows that name
// the run which executed them; they are never run again.
func (s *Service) ResumeRun(ctx context.Context, runID string) (PipelineRun, error) {
	if s == nil || s.store == nil || s.runner == nil {
		return PipelineRun{}, errors.New("scheduler is not configured")
	}
	if err := s.RequireOwner(); err != nil {
		return PipelineRun{}, err
	}
	s.mu.Lock()
	client := s.riverClient
	s.mu.Unlock()
	if client == nil {
		return PipelineRun{}, errors.New("scheduler is not running")
	}

	candidate, err := s.resumeCandidateFor(ctx, runID, nil)
	if err != nil {
		return PipelineRun{}, err
	}
	if !candidate.summary.Applicable {
		return PipelineRun{}, &RunResumeUnavailableError{Reason: candidate.summary.Reason}
	}
	if !candidate.summary.Available {
		return PipelineRun{}, &RunResumeUnavailableError{Reason: candidate.summary.Reason}
	}

	spec := candidate.exact.spec
	spec.Origin = RunTriggerManual
	spec.Dispatch = runDispatchRiver
	spec.Schedule = nil
	if err := spec.validate(); err != nil {
		return PipelineRun{}, &RunResumeUnavailableError{Reason: "the retained execution contract is no longer valid"}
	}
	run := applyRunSpec(PipelineRun{Status: RunStatusQueued}, spec)
	run.ExecutionContextResolved = false
	return s.admitQueuedRunKeepingUnits(ctx, client, run, spec, &candidate.exact.plan, candidate.reused, candidate.reusedFrom, candidate.runID)
}

func sortedKeys(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
