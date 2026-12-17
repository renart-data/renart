package scheduler

import (
	"context"
	"io/fs"
	"path/filepath"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type resumeFixture struct {
	store   *Store
	service *Service
	run     PipelineRun
	plan    PipelineRunPlan

	requests    chan RunRequest
	validations chan RunResumeValidationRequest
	// runUnit lets a test decide how the resumed run's remaining unit ends.
	runUnit func(context.Context, RunRequest) PipelineRunUnitStatus
	// resumeErr, when set, is returned by the evidence check.
	resumeErr error
}

// newResumeFixture admits a V3 run with two units (orders, then items) and ends
// it as failed. `finish` records how each unit ended before finalization.
func newResumeFixture(
	t *testing.T,
	runStatus RunStatus,
	finish func(t *testing.T, ctx context.Context, store *Store, runID string),
) *resumeFixture {
	t.Helper()
	stateDir := t.TempDir()
	store, err := OpenStore(filepath.Join(stateDir, "state.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	start := time.Date(2026, 7, 17, 11, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	executionTime := end
	plan := validPipelineRunPlanV3(t)
	plan.ExecutionTime = executionTime.Format(time.RFC3339Nano)
	plan.Artifact = pipelineRunPlanArtifact(t, plan)
	original := PipelineRun{
		ID: "failed-original", PipelineID: plan.PipelineID, PipelineUUID: plan.PipelineUUID,
		Pipeline: "analytics", Environment: "prod", Trigger: RunTriggerSchedule,
		Status: RunStatusQueued, WinStart: &start, WinEnd: &end,
		SnapshotVersionID: "snapshot-id", ExecutionTime: &executionTime,
	}
	spec := scheduledRunSpec(original, pipelineRunJobArgs{
		PipelineUUID: original.PipelineUUID, Environment: original.Environment,
		Schedule: "@hourly", Timezone: "UTC", SnapshotVersionID: original.SnapshotVersionID,
		ConfirmedEnvironment: "prod",
	})
	spec.Expected = &runExpectedIdentity{SourceMerkle: plan.SourceMerkle, ConfigurationDigest: plan.ConfigurationDigest}
	ctx := context.Background()
	_, err = store.CreateWithSpecAndPlan(ctx, original, spec, plan)
	require.NoError(t, err)
	snapshot := testExecutionTargetSnapshot()
	snapshot.Version = ExecutionTargetSnapshotVersionV3
	snapshot.Entries["analytics.items"] = ExecutionTargetSnapshotEntry{
		AssetID:        "pipeline-uuid:analytics.items",
		TargetIdentity: "renart-physical-target-v1:items",
		TargetFidelity: ExecutionTargetFidelityExact,
		Fingerprint:    "v2:items", OwnContent: "v2:items-own",
		ConsumedVarsHash: "consumed-items", VarsHash: "all-vars", CoverageMode: "marker",
	}
	for name, entry := range snapshot.Entries {
		entry.WriteResourceKind = "pipeline"
		entry.WriteResourceFidelity = ExecutionTargetFidelityRuntimeOnly
		snapshot.Entries[name] = entry
	}
	// The reviewed-plan cross checks of SetRunExecutionTargetSnapshot are not
	// what this test is about, so the stored identity is written directly.
	body, err := marshalExecutionTargetSnapshot(snapshot)
	require.NoError(t, err)
	_, err = store.db.ExecContext(ctx, `UPDATE pipeline_runs SET execution_target_snapshot = ? WHERE id = ?`, string(body), original.ID)
	require.NoError(t, err)
	finish(t, ctx, store, original.ID)
	require.NoError(t, store.FinalizeExecution(ctx, original.ID, runStatus, end.Add(time.Minute), nil, "", nil))

	fixture := &resumeFixture{
		store: store, run: original, plan: plan,
		requests:    make(chan RunRequest, 4),
		validations: make(chan RunResumeValidationRequest, 4),
	}
	fixture.service = New(Options{
		Store: store, StateDir: stateDir,
		ValidateReexecution: func(context.Context, RunReexecutionValidationRequest) error { return nil },
		ValidateResume: func(_ context.Context, req RunResumeValidationRequest) error {
			select {
			case fixture.validations <- req:
			default:
			}
			return fixture.resumeErr
		},
		Runner: func(runCtx context.Context, req RunRequest, _ func(string)) RunResult {
			fixture.requests <- req
			// A run records its own target snapshot when execution begins; a run
			// resumed later keeps results this run pinned.
			_, _ = store.db.ExecContext(runCtx, `
				UPDATE pipeline_runs
				SET execution_target_snapshot = (SELECT execution_target_snapshot FROM pipeline_runs WHERE id = ?)
				WHERE id = ?`, original.ID, req.RunID)
			if req.OnContextResolved != nil {
				_ = req.OnContextResolved(RunExecutionContext{
					Environment: req.Environment, WinStart: start, WinEnd: end, SensorMode: "wait",
				})
			}
			status := PipelineRunUnitSuccess
			if fixture.runUnit != nil {
				status = fixture.runUnit(runCtx, req)
			}
			now := time.Now().UTC()
			_ = req.OnUnit(PipelineRunUnitEvent{Position: 1, Status: PipelineRunUnitRunning, StartedAt: &now})
			_ = req.OnUnit(PipelineRunUnitEvent{Position: 1, Status: status, FinishedAt: &now, Attempts: 3})
			if status != PipelineRunUnitSuccess {
				return RunResult{Status: "error", Error: "unit failed"}
			}
			return RunResult{Status: "ok"}
		},
	})
	serviceCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, fixture.service.Start(serviceCtx))
	t.Cleanup(fixture.service.Stop)
	return fixture
}

// capability reads the resume action the way run details do: the source and
// configuration are verified once by GetRunReexecution and reused.
func (f *resumeFixture) capability(ctx context.Context, runID string) (PipelineRunResume, error) {
	reexecution, err := f.service.GetRunReexecution(ctx, runID)
	if err != nil {
		return PipelineRunResume{}, err
	}
	return f.service.GetRunResume(ctx, runID, reexecution)
}

func failSecondUnit(t *testing.T, ctx context.Context, store *Store, runID string) {
	t.Helper()
	started := time.Date(2026, 7, 17, 11, 0, 0, 0, time.UTC)
	finished := started.Add(time.Minute)
	require.NoError(t, store.UpdateRunUnit(ctx, runID, PipelineRunUnitEvent{Position: 0, Status: PipelineRunUnitRunning, StartedAt: &started}))
	require.NoError(t, store.UpdateRunUnit(ctx, runID, PipelineRunUnitEvent{Position: 0, Status: PipelineRunUnitSuccess, FinishedAt: &finished, Attempts: 2}))
	require.NoError(t, store.UpdateRunUnit(ctx, runID, PipelineRunUnitEvent{Position: 1, Status: PipelineRunUnitRunning, StartedAt: &finished}))
	require.NoError(t, store.UpdateRunUnit(ctx, runID, PipelineRunUnitEvent{Position: 1, Status: PipelineRunUnitFailed, FinishedAt: &finished, Error: "boom", Attempts: 3}))
}

func waitForRun(t *testing.T, store *Store, runID string, want RunStatus) PipelineRun {
	t.Helper()
	var run PipelineRun
	require.Eventually(t, func() bool {
		var err error
		run, _, _, err = store.Get(context.Background(), runID)
		return err == nil && run.Status == want
	}, 5*time.Second, 20*time.Millisecond, "run %s should become %s", runID, want)
	return run
}

func TestResumeRunKeepsCompletedUnitsAndRunsTheRest(t *testing.T) {
	fixture := newResumeFixture(t, RunStatusFailed, failSecondUnit)
	ctx := context.Background()

	capability, err := fixture.capability(ctx, fixture.run.ID)
	require.NoError(t, err)
	assert.Equal(t, PipelineRunResume{
		Applicable: true, Available: true, ReusedUnits: 1, RunUnits: 1,
		InterruptedUnits: 1, InterruptedAssets: []string{"analytics.items"},
	}, capability)
	validation := <-fixture.validations
	assert.Equal(t, fixture.run.ID, validation.OriginalRunID)
	assert.Equal(t, []RunResumeCompletedAsset{{
		AssetName: "analytics.orders", AssetID: "pipeline-uuid:analytics.orders",
		TargetIdentity: "renart-physical-target-v1:orders",
		SourceRunID:    fixture.run.ID, Position: 0,
	}}, validation.Completed)

	resumed, err := fixture.service.ResumeRun(ctx, fixture.run.ID)
	require.NoError(t, err)
	assert.NotEqual(t, fixture.run.ID, resumed.ID)
	assert.Equal(t, RunTriggerManual, resumed.Trigger)

	request := <-fixture.requests
	assert.Equal(t, []int{0}, request.ReusedUnitPositions)
	require.NotNil(t, request.ConfirmedPlan)
	assert.Equal(t, fixture.plan, *request.ConfirmedPlan, "the reviewed plan is kept whole so its digests still hold")

	finished := waitForRun(t, fixture.store, resumed.ID, RunStatusSuccess)
	assert.Equal(t, resumed.ID, finished.ID)
	units, err := fixture.store.ListRunUnits(ctx, resumed.ID)
	require.NoError(t, err)
	require.Len(t, units, 2)
	assert.Equal(t, PipelineRunUnitSkipped, units[0].Status, "kept units are never recorded as work this run did")
	assert.Equal(t, fixture.run.ID, units[0].ReusedFromRunID)
	assert.Equal(t, 2, units[0].Attempts)
	assert.NotNil(t, units[0].FinishedAt)
	assert.Equal(t, PipelineRunUnitSuccess, units[1].Status)
	assert.Empty(t, units[1].ReusedFromRunID)
	assert.Equal(t, 3, units[1].Attempts)

	original, err := fixture.store.ListRunUnits(ctx, fixture.run.ID)
	require.NoError(t, err)
	assert.Equal(t, PipelineRunUnitFailed, original[1].Status, "the original run's record is untouched")

	afterwards, err := fixture.capability(ctx, resumed.ID)
	require.NoError(t, err)
	assert.False(t, afterwards.Applicable, "a run that succeeded has nothing to resume")
}

func TestResumeOfAResumedRunKeepsTheOriginalSourceRun(t *testing.T) {
	fixture := newResumeFixture(t, RunStatusFailed, failSecondUnit)
	ctx := context.Background()
	fixture.runUnit = func(context.Context, RunRequest) PipelineRunUnitStatus { return PipelineRunUnitFailed }

	first, err := fixture.service.ResumeRun(ctx, fixture.run.ID)
	require.NoError(t, err)
	waitForRun(t, fixture.store, first.ID, RunStatusFailed)

	fixture.runUnit = nil
	second, err := fixture.service.ResumeRun(ctx, first.ID)
	require.NoError(t, err)
	waitForRun(t, fixture.store, second.ID, RunStatusSuccess)

	units, err := fixture.store.ListRunUnits(ctx, second.ID)
	require.NoError(t, err)
	assert.Equal(t, fixture.run.ID, units[0].ReusedFromRunID,
		"the kept result is attributed to the run that produced it, not to the intermediate resume")
	assert.Equal(t, PipelineRunUnitSuccess, units[1].Status)
}

func TestResumeRunIsBlockedWhenTheCompletedResultsChanged(t *testing.T) {
	fixture := newResumeFixture(t, RunStatusFailed, failSecondUnit)
	fixture.resumeErr = assert.AnError
	ctx := context.Background()

	capability, err := fixture.capability(ctx, fixture.run.ID)
	require.NoError(t, err)
	assert.True(t, capability.Applicable)
	assert.False(t, capability.Available)
	assert.Equal(t, assert.AnError.Error(), capability.Reason)

	_, err = fixture.service.ResumeRun(ctx, fixture.run.ID)
	var unavailable *RunResumeUnavailableError
	require.ErrorAs(t, err, &unavailable)
	assert.Equal(t, assert.AnError.Error(), unavailable.Reason)
	assert.ErrorIs(t, err, ErrRunResumeUnavailable)
	select {
	case <-fixture.requests:
		t.Fatal("a blocked resume must not start a run")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestARunCanBeResumedOnlyOnce(t *testing.T) {
	fixture := newResumeFixture(t, RunStatusFailed, failSecondUnit)
	ctx := context.Background()

	first, err := fixture.service.ResumeRun(ctx, fixture.run.ID)
	require.NoError(t, err)
	waitForRun(t, fixture.store, first.ID, RunStatusSuccess)

	capability, err := fixture.capability(ctx, fixture.run.ID)
	require.NoError(t, err)
	assert.True(t, capability.Applicable)
	assert.False(t, capability.Available)
	assert.Contains(t, capability.Reason, first.ID)
	_, err = fixture.service.ResumeRun(ctx, fixture.run.ID)
	assert.ErrorIs(t, err, ErrRunResumeUnavailable)

	// The database also refuses a second claim, so two concurrent resumes of
	// one run cannot both be admitted.
	err = fixture.store.claimRunResume(ctx, fixture.store.db, fixture.run.ID, fixture.run.ID)
	require.Error(t, err)
	assert.True(t, isRunResumeClaimConstraint(err), "unexpected error: %v", err)
}

func TestResumeRunFailsClosedWhenAKeptDestinationWasNotPinnedExactly(t *testing.T) {
	fixture := newResumeFixture(t, RunStatusFailed, failSecondUnit)
	ctx := context.Background()
	_, err := fixture.store.db.ExecContext(ctx, `
		UPDATE pipeline_runs
		SET execution_target_snapshot = json_remove(json_set(execution_target_snapshot,
			'$.entries."analytics.orders".target_fidelity', 'runtime_only',
			'$.entries."analytics.orders".target_identity', ''),
			'$.entries."analytics.orders".target_write_evidence_required')
		WHERE id = ?`, fixture.run.ID)
	require.NoError(t, err)

	capability, err := fixture.capability(ctx, fixture.run.ID)
	require.NoError(t, err)
	assert.True(t, capability.Applicable)
	assert.False(t, capability.Available)
	assert.Contains(t, capability.Reason, "analytics.orders")
	assert.Contains(t, capability.Reason, "not recorded exactly")
	select {
	case <-fixture.validations:
		t.Fatal("an unpinned result must not reach the writer check, which would have nothing to compare")
	default:
	}
}

func TestResumeRunIsBlockedWhenTheSourceChanged(t *testing.T) {
	fixture := newResumeFixture(t, RunStatusFailed, failSecondUnit)
	fixture.service.validateReexecution = func(context.Context, RunReexecutionValidationRequest) error {
		return assert.AnError
	}

	capability, err := fixture.capability(context.Background(), fixture.run.ID)
	require.NoError(t, err)
	assert.True(t, capability.Applicable)
	assert.False(t, capability.Available)
	assert.Equal(t, assert.AnError.Error(), capability.Reason)
	select {
	case <-fixture.validations:
		t.Fatal("the data check is pointless once the source has changed")
	default:
	}
}

func TestGetRunResumeIsNotApplicableWithoutKeptWork(t *testing.T) {
	ctx := context.Background()

	t.Run("nothing completed", func(t *testing.T) {
		fixture := newResumeFixture(t, RunStatusFailed, func(t *testing.T, ctx context.Context, store *Store, runID string) {
			started := time.Date(2026, 7, 17, 11, 0, 0, 0, time.UTC)
			require.NoError(t, store.UpdateRunUnit(ctx, runID, PipelineRunUnitEvent{Position: 0, Status: PipelineRunUnitRunning, StartedAt: &started}))
			require.NoError(t, store.UpdateRunUnit(ctx, runID, PipelineRunUnitEvent{Position: 0, Status: PipelineRunUnitFailed, Error: "boom"}))
		})
		capability, err := fixture.capability(ctx, fixture.run.ID)
		require.NoError(t, err)
		assert.False(t, capability.Applicable)
		assert.Contains(t, capability.Reason, "nothing to keep")
		_, err = fixture.service.ResumeRun(ctx, fixture.run.ID)
		assert.ErrorIs(t, err, ErrRunResumeUnavailable)
	})
	t.Run("run succeeded", func(t *testing.T) {
		fixture := newResumeFixture(t, RunStatusSuccess, func(t *testing.T, ctx context.Context, store *Store, runID string) {
			finished := time.Date(2026, 7, 17, 11, 0, 0, 0, time.UTC)
			for position := 0; position < 2; position++ {
				require.NoError(t, store.UpdateRunUnit(ctx, runID, PipelineRunUnitEvent{Position: position, Status: PipelineRunUnitRunning, StartedAt: &finished}))
				require.NoError(t, store.UpdateRunUnit(ctx, runID, PipelineRunUnitEvent{Position: position, Status: PipelineRunUnitSuccess, FinishedAt: &finished}))
			}
		})
		capability, err := fixture.capability(ctx, fixture.run.ID)
		require.NoError(t, err)
		assert.False(t, capability.Applicable)
	})
	t.Run("plan predates per-unit tracking", func(t *testing.T) {
		store, err := OpenStore(filepath.Join(t.TempDir(), "state.db"))
		require.NoError(t, err)
		defer store.Close()
		start := time.Date(2026, 7, 17, 11, 0, 0, 0, time.UTC)
		windowEnd := start.Add(time.Hour)
		plan := validPipelineRunPlan(t)
		original := PipelineRun{
			ID: "v1-run", PipelineID: plan.PipelineID, PipelineUUID: plan.PipelineUUID, Pipeline: "analytics",
			Environment: "prod", Trigger: RunTriggerSchedule, Status: RunStatusQueued, WinStart: &start, WinEnd: &windowEnd,
			SnapshotVersionID: "snapshot-id",
		}
		spec := scheduledRunSpec(original, pipelineRunJobArgs{
			PipelineUUID: original.PipelineUUID, Environment: "prod", Schedule: "@hourly", Timezone: "UTC",
			SnapshotVersionID: "snapshot-id",
		})
		spec.Expected = &runExpectedIdentity{SourceMerkle: plan.SourceMerkle, ConfigurationDigest: plan.ConfigurationDigest}
		spec.Requested.ExecutionTime = &windowEnd
		_, err = store.CreateWithSpecAndPlan(ctx, original, spec, plan)
		require.NoError(t, err)
		require.NoError(t, store.FinalizeExecution(ctx, original.ID, RunStatusFailed, start, nil, "", nil))
		capability, err := New(Options{Store: store}).GetRunResume(ctx, original.ID, PipelineRunReexecution{})
		require.NoError(t, err)
		assert.False(t, capability.Applicable)
		assert.Contains(t, capability.Reason, "per-unit")
	})
}

func TestMigrationAddsUnitAttemptsAndReuseColumnsWithSafeDefaults(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "state.db"))
	require.NoError(t, err)
	defer store.Close()
	ctx := context.Background()

	plan := validPipelineRunPlan(t)
	start := time.Date(2026, 7, 17, 11, 0, 0, 0, time.UTC)
	windowEnd := start.Add(time.Hour)
	run := PipelineRun{
		ID: "plain-run", PipelineID: plan.PipelineID, PipelineUUID: plan.PipelineUUID, Pipeline: "analytics",
		Environment: "prod", Trigger: RunTriggerSchedule, Status: RunStatusQueued, WinStart: &start, WinEnd: &windowEnd,
		SnapshotVersionID: "snapshot-id",
	}
	spec := scheduledRunSpec(run, pipelineRunJobArgs{
		PipelineUUID: run.PipelineUUID, Environment: "prod", Schedule: "@hourly", Timezone: "UTC",
		SnapshotVersionID: "snapshot-id",
	})
	spec.Expected = &runExpectedIdentity{SourceMerkle: plan.SourceMerkle, ConfigurationDigest: plan.ConfigurationDigest}
	spec.Requested.ExecutionTime = &windowEnd
	_, err = store.CreateWithSpecAndPlan(ctx, run, spec, plan)
	require.NoError(t, err)

	units, err := store.ListRunUnits(ctx, run.ID)
	require.NoError(t, err)
	require.Len(t, units, 1)
	assert.Zero(t, units[0].Attempts)
	assert.Empty(t, units[0].ReusedFromRunID)

	_, err = store.db.ExecContext(ctx, `UPDATE pipeline_run_units SET reused_from_run_id = '' WHERE run_id = ?`, run.ID)
	assert.Error(t, err, "an empty reuse marker is rejected so 'reused' always names a run")
}

func TestRunUnitAttemptMigrationKeepsLegacyUnitsAndDowngradesCleanly(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.db")
	store, err := OpenStore(path)
	require.NoError(t, err)
	ctx := context.Background()
	migrations, err := fs.Sub(schedulerMigrations, "storedb/migrations")
	require.NoError(t, err)
	provider, err := goose.NewProvider(goose.DialectSQLite3, store.db, migrations)
	require.NoError(t, err)
	_, err = provider.DownTo(ctx, 28)
	require.NoError(t, err)
	_, err = store.db.ExecContext(ctx, `
		INSERT INTO pipeline_runs (id, pipeline_id, pipeline, environment, trigger, status)
		VALUES ('legacy-run', 'pipeline-id', 'analytics', 'prod', 'manual', 'failed')`)
	require.NoError(t, err)
	_, err = store.db.ExecContext(ctx, `
		INSERT INTO pipeline_run_units (run_id, position, asset_id, asset_name, start_date, end_date, render_index, reason, status)
		VALUES ('legacy-run', 0, 'pipeline-id:analytics.orders', 'analytics.orders', '2026-07-17T11:00:00Z', '2026-07-17T12:00:00Z', 0, 'selected_all', 'success')`)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	store, err = OpenStore(path)
	require.NoError(t, err)
	units, err := store.ListRunUnits(ctx, "legacy-run")
	require.NoError(t, err)
	require.Len(t, units, 1)
	assert.Equal(t, PipelineRunUnitSuccess, units[0].Status)
	assert.Zero(t, units[0].Attempts, "units from before attempt tracking report no attempts")
	assert.Empty(t, units[0].ReusedFromRunID)
	assert.True(t, unitSatisfied(units[0]), "a legacy successful unit can be kept by a resume")

	migrations, err = fs.Sub(schedulerMigrations, "storedb/migrations")
	require.NoError(t, err)
	provider, err = goose.NewProvider(goose.DialectSQLite3, store.db, migrations)
	require.NoError(t, err)
	_, err = provider.DownTo(ctx, 28)
	require.NoError(t, err)
	assert.Equal(t, 0, countRows(t, store, `
		SELECT COUNT(*) FROM pragma_table_info('pipeline_run_units')
		WHERE name IN ('attempts', 'reused_from_run_id')`))
	assert.Zero(t, countRows(t, store, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'pipeline_run_resumes'`))
	assert.Equal(t, 1, countRows(t, store, `SELECT COUNT(*) FROM pipeline_run_units WHERE run_id = 'legacy-run'`))
	require.NoError(t, store.Close())
}
