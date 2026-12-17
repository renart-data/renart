package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	webscheduler "renart/internal/web/scheduler"
	"renart/internal/web/service"
)

func TestPipelineRunSpecFromSchedulerRequestPreservesDestructiveContext(t *testing.T) {
	req := webscheduler.RunRequest{
		RunID:                "run-id",
		PipelineID:           "pipeline-id",
		Environment:          "prod",
		Start:                "2026-07-16T08:00:00Z",
		End:                  "2026-07-16T09:00:00Z",
		Scheduled:            false,
		SnapshotVersionID:    "snapshot-id",
		FullRefresh:          true,
		Backfill:             true,
		ConfirmedEnvironment: "prod",
		SensorMode:           "skip",
		VariableOverrides:    map[string]any{"region": "eu"},
	}

	spec := pipelineRunSpecFromSchedulerRequest(req)
	assert.Equal(t, req.RunID, spec.RunID)
	assert.Equal(t, req.PipelineID, spec.PipelineID)
	assert.Equal(t, req.Environment, spec.Environment)
	assert.Equal(t, req.Start, spec.StartDate)
	assert.Equal(t, req.End, spec.EndDate)
	assert.Equal(t, req.Scheduled, spec.Scheduled)
	assert.Equal(t, req.SnapshotVersionID, spec.SnapshotVersionID)
	assert.Equal(t, req.FullRefresh, spec.FullRefresh)
	assert.Equal(t, req.Backfill, spec.Backfill)
	assert.Equal(t, req.ConfirmedEnvironment, spec.ConfirmedEnvironment)
	assert.Equal(t, req.SensorMode, spec.SensorMode)
	assert.Equal(t, req.VariableOverrides, spec.VariableOverrides)
}

func TestPersistSchedulerResolvedExecutionUnitsPreservesRuntimePlan(t *testing.T) {
	t.Parallel()
	var persisted []webscheduler.PipelineRunExecutionUnit
	req := webscheduler.RunRequest{
		RunID: "run-id",
		OnExecutionUnitsResolved: func(units []webscheduler.PipelineRunExecutionUnit) error {
			persisted = append([]webscheduler.PipelineRunExecutionUnit(nil), units...)
			return nil
		},
	}
	units := []service.PipelineExecutionUnit{
		{
			Position: 0, AssetID: "pipeline:left", AssetName: "analytics.left",
			StartDate: "2026-07-28T08:00:00Z", EndDate: "2026-07-28T09:00:00Z",
			RenderIndex: 0, Reason: "all",
		},
		{
			Position: 1, AssetID: "pipeline:right", AssetName: "analytics.right",
			StartDate: "2026-07-28T08:00:00Z", EndDate: "2026-07-28T09:00:00Z",
			RenderIndex: 1, Reason: "all", DependencyPositions: []int{0},
		},
	}

	require.NoError(t, persistSchedulerResolvedExecutionUnits(req, units))
	require.Len(t, persisted, 2)
	assert.Equal(t, units[1].AssetID, persisted[1].AssetID)
	assert.Equal(t, units[1].RenderIndex, persisted[1].RenderIndex)
	assert.Equal(t, []int{0}, persisted[1].DependencyPositions)

	units[1].Position = 4
	require.ErrorContains(t, persistSchedulerResolvedExecutionUnits(req, units), "has position 4")
}

func resumedRunRequest(t *testing.T) (webscheduler.RunRequest, *[]webscheduler.RunStepEvent) {
	t.Helper()
	var steps []webscheduler.RunStepEvent
	plan := &webscheduler.PipelineRunPlan{
		Version:   webscheduler.PipelineRunPlanVersionV3,
		Selection: webscheduler.PipelineRunPlanSelection{Mode: service.PipelinePlanSelectionNeeded},
		ExecutionUnits: []webscheduler.PipelineRunExecutionUnit{
			{AssetID: "pipeline:orders", AssetName: "analytics.orders"},
			{AssetID: "pipeline:orders", AssetName: "analytics.orders", DependencyPositions: []int{0}},
			{AssetID: "pipeline:orders", AssetName: "analytics.orders", DependencyPositions: []int{1}},
		},
	}
	return webscheduler.RunRequest{
		RunID: "resumed", ConfirmedPlan: plan,
		// Units 0 and 1 were completed by the original run.
		ReusedUnitPositions: []int{0, 1},
		OnStep: func(event webscheduler.RunStepEvent) error {
			steps = append(steps, event)
			return nil
		},
	}, &steps
}

func TestPipelineRunSpecFromSchedulerRequestCarriesReusedUnits(t *testing.T) {
	req, _ := resumedRunRequest(t)

	spec := pipelineRunSpecFromSchedulerRequest(req)

	require.NotNil(t, spec.Plan)
	assert.Equal(t, []int{0, 1}, spec.Plan.ReusedUnits)
}

func TestSchedulerRunEventBridgeOpensAndClosesAnAssetStepAroundTheUnitsItRuns(t *testing.T) {
	req, steps := resumedRunRequest(t)
	bridge := newSchedulerRunEventBridge(req)

	// Only unit 2 runs. It is the first and the last unit of this run for the
	// asset, so it must both open and close the step even though earlier units
	// of the same asset belong to the original run.
	require.NoError(t, bridge.Handle(service.ExecutionAssetEvent{
		Asset: "analytics.orders", Status: "running", UnitPosition: 2, HasUnitPosition: true,
	}))
	require.NoError(t, bridge.Handle(service.ExecutionAssetEvent{
		Asset: "analytics.orders", Status: "success", UnitPosition: 2, HasUnitPosition: true,
	}))

	require.Len(t, *steps, 2)
	assert.Equal(t, webscheduler.RunStatusRunning, (*steps)[0].Status)
	assert.Equal(t, webscheduler.RunStatusSuccess, (*steps)[1].Status)
}
