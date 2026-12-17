package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	bruinscheduler "github.com/bruin-data/bruin/pkg/scheduler"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"renart/internal/web/identity"
)

func setPipelineRetries(t *testing.T, workspaceRoot string, retries int) {
	t.Helper()
	path := filepath.Join(workspaceRoot, "analytics", "pipeline.yml")
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, append([]byte("retries: "+strconv.Itoa(retries)+"\n"), body...), 0o644))
}

func resumeTestUnits() []PipelineExecutionUnit {
	assetID := identity.AssetID("pipeline-target-callback-id", "analytics.customers")
	return []PipelineExecutionUnit{
		{Position: 0, AssetID: assetID, AssetName: "analytics.customers", StartDate: "2026-07-17T09:00:00Z", EndDate: "2026-07-17T10:00:00Z", Reason: "coverage_gap"},
		{Position: 1, AssetID: assetID, AssetName: "analytics.customers", StartDate: "2026-07-17T10:00:00Z", EndDate: "2026-07-17T11:00:00Z", Reason: "coverage_gap", DependencyPositions: []int{0}},
	}
}

func TestDirectRunPipelineResumeDoesNotRunReusedUnits(t *testing.T) {
	workspaceRoot, _ := createSuccessfulDuckDBWorkspace(t)
	addExecutionSnapshotPipelineID(t, workspaceRoot)
	executor, closeManager := executionSnapshotTestExecutor(t, workspaceRoot)
	defer closeManager()

	var assetEvents []ExecutionAssetEvent
	var unitEvents []PipelineExecutionUnitEvent
	output, err := executor.RunPipeline(context.Background(), RunPipelineRequest{
		Target:         "analytics",
		SelectionMode:  PipelinePlanSelectionNeeded,
		PlanVersion:    PipelineExecutionPlanVersionV3,
		MaxActiveSteps: 1,
		ExecutionUnits: resumeTestUnits(),
		ReusedUnits:    []int{0},
		AssetEvent: func(event ExecutionAssetEvent) error {
			assetEvents = append(assetEvents, event)
			return nil
		},
		UnitEvent: func(event PipelineExecutionUnitEvent) error {
			unitEvents = append(unitEvents, event)
			return nil
		},
	}, nil)

	require.NoError(t, err)
	require.Len(t, unitEvents, 2, "only the unit that was not kept reports")
	assert.Equal(t, []int{1, 1}, []int{unitEvents[0].Position, unitEvents[1].Position})
	assert.Equal(t, []string{"running", "success"}, []string{unitEvents[0].Status, unitEvents[1].Status})
	assert.Equal(t, 1, unitEvents[1].Attempts, "a unit that ran once reports one attempt")
	assert.Zero(t, unitEvents[0].Attempts)
	for _, event := range assetEvents {
		assert.Equal(t, 1, event.UnitPosition)
	}
	assert.Contains(t, string(output), "Resuming: 1 of 2 execution units were completed by an earlier run")
}

func TestDirectRunPipelineResumeReportsAttemptsOfARetriedUnit(t *testing.T) {
	workspaceRoot, _ := createSuccessfulDuckDBWorkspace(t)
	addExecutionSnapshotPipelineID(t, workspaceRoot)
	executor, closeManager := executionSnapshotTestExecutor(t, workspaceRoot)
	defer closeManager()
	attempts := failMainTasks(executor, 2, errors.New("connection reset by peer"))
	executor.SetDirectRetryDelay(func(int) time.Duration { return 0 })
	// The shared fixture has no retry setting, so add one to pipeline.yml.
	setPipelineRetries(t, workspaceRoot, 2)

	var unitEvents []PipelineExecutionUnitEvent
	_, err := executor.RunPipeline(context.Background(), RunPipelineRequest{
		Target:         "analytics",
		SelectionMode:  PipelinePlanSelectionNeeded,
		PlanVersion:    PipelineExecutionPlanVersionV3,
		MaxActiveSteps: 1,
		ExecutionUnits: resumeTestUnits()[:1],
		UnitEvent: func(event PipelineExecutionUnitEvent) error {
			unitEvents = append(unitEvents, event)
			return nil
		},
	}, nil)

	require.NoError(t, err)
	assert.EqualValues(t, 3, attempts.Load())
	require.Len(t, unitEvents, 2)
	assert.Equal(t, "success", unitEvents[1].Status)
	assert.Equal(t, 3, unitEvents[1].Attempts)
}

func TestDirectRunPipelineRejectsMalformedReusedUnits(t *testing.T) {
	for name, reused := range map[string][]int{
		"outside the plan": {5},
		"negative":         {-1},
		"listed twice":     {0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			workspaceRoot, _ := createSuccessfulDuckDBWorkspace(t)
			addExecutionSnapshotPipelineID(t, workspaceRoot)
			executor, closeManager := executionSnapshotTestExecutor(t, workspaceRoot)
			defer closeManager()
			ran := false
			executor.SetDirectTaskGate(func(_ context.Context, instance bruinscheduler.TaskInstance) error {
				ran = true
				return nil
			})

			_, err := executor.RunPipeline(context.Background(), RunPipelineRequest{
				Target:         "analytics",
				SelectionMode:  PipelinePlanSelectionNeeded,
				PlanVersion:    PipelineExecutionPlanVersionV3,
				MaxActiveSteps: 1,
				ExecutionUnits: resumeTestUnits(),
				ReusedUnits:    reused,
			}, nil)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "reused execution unit")
			assert.False(t, ran, "nothing may run when the resume request is corrupt")
		})
	}
}

func TestDirectRunPipelineLegacyPlanRefusesReusedUnits(t *testing.T) {
	workspaceRoot, _ := createSuccessfulDuckDBWorkspace(t)
	addExecutionSnapshotPipelineID(t, workspaceRoot)
	executor, closeManager := executionSnapshotTestExecutor(t, workspaceRoot)
	defer closeManager()

	units := resumeTestUnits()
	for index := range units {
		units[index].DependencyPositions = nil
	}
	_, err := executor.RunPipeline(context.Background(), RunPipelineRequest{
		Target:         "analytics",
		SelectionMode:  PipelinePlanSelectionNeeded,
		ExecutionUnits: units,
		ReusedUnits:    []int{0},
	}, nil)

	require.Error(t, err, "a plan without dependencies cannot prove the kept units' dependents are safe")
	assert.Contains(t, err.Error(), "reused execution units require")
}
