package cmd

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"renart/internal/web/matlog"
	webscheduler "renart/internal/web/scheduler"
)

func newResumeEvidenceServer(t *testing.T) (*webServer, *matlog.Store) {
	t.Helper()
	schedulerStore, err := webscheduler.OpenStore(filepath.Join(t.TempDir(), "state.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = schedulerStore.Close() })
	store := matlog.NewStore(schedulerStore.DB())
	return &webServer{matlogStore: store}, store
}

func recordResumeWriter(t *testing.T, store *matlog.Store, target, completionID string, at time.Time) {
	t.Helper()
	require.NoError(t, store.Record(context.Background(), matlog.Materialization{
		AssetID: "pipeline:" + target, Environment: "prod", Fingerprint: "v2:" + target,
		OwnContent: "own", VarsHash: "vars", RunID: completionID,
		TargetIdentity: "renart-physical-target-v1:" + target,
		CompletionID:   completionID, MaterializedAt: at,
	}))
}

func resumeCompleted(target, sourceRun string, position int) webscheduler.RunResumeCompletedAsset {
	return webscheduler.RunResumeCompletedAsset{
		AssetName: "analytics." + target, AssetID: "pipeline:" + target,
		TargetIdentity: "renart-physical-target-v1:" + target,
		SourceRunID:    sourceRun, Position: position,
	}
}

func TestValidateResumeCompletedResultsAcceptsUntouchedDestinations(t *testing.T) {
	server, store := newResumeEvidenceServer(t)
	recordResumeWriter(t, store, "orders", "run-1/unit/0", time.Date(2026, 7, 17, 11, 0, 0, 0, time.UTC))

	err := server.validateResumeCompletedResults(context.Background(), webscheduler.RunResumeValidationRequest{
		OriginalRunID: "run-1",
		Completed:     []webscheduler.RunResumeCompletedAsset{resumeCompleted("orders", "run-1", 0)},
	})

	assert.NoError(t, err)
}

func TestValidateResumeCompletedResultsAcceptsAKeptUnitFromAnEarlierRun(t *testing.T) {
	server, store := newResumeEvidenceServer(t)
	recordResumeWriter(t, store, "orders", "run-1/unit/0", time.Date(2026, 7, 17, 11, 0, 0, 0, time.UTC))

	// run-2 resumed run-1 and kept unit 0; resuming run-2 still points at run-1.
	err := server.validateResumeCompletedResults(context.Background(), webscheduler.RunResumeValidationRequest{
		OriginalRunID: "run-2",
		Completed:     []webscheduler.RunResumeCompletedAsset{resumeCompleted("orders", "run-1", 0)},
	})

	assert.NoError(t, err)
}

func TestValidateResumeCompletedResultsRejectsADestinationWrittenSince(t *testing.T) {
	server, store := newResumeEvidenceServer(t)
	recordResumeWriter(t, store, "orders", "run-1/unit/0", time.Date(2026, 7, 17, 11, 0, 0, 0, time.UTC))
	recordResumeWriter(t, store, "orders", "other-run", time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC))

	err := server.validateResumeCompletedResults(context.Background(), webscheduler.RunResumeValidationRequest{
		OriginalRunID: "run-1",
		Completed:     []webscheduler.RunResumeCompletedAsset{resumeCompleted("orders", "run-1", 0)},
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "analytics.orders was written by another run since it completed")
}

func TestValidateResumeCompletedResultsFailsClosedWithoutAWriterRecord(t *testing.T) {
	server, _ := newResumeEvidenceServer(t)

	err := server.validateResumeCompletedResults(context.Background(), webscheduler.RunResumeValidationRequest{
		OriginalRunID: "run-1",
		Completed:     []webscheduler.RunResumeCompletedAsset{resumeCompleted("orders", "run-1", 0)},
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "analytics.orders cannot be confirmed")
}

func TestValidateResumeCompletedResultsFailsClosedWhileAWriteIsOpen(t *testing.T) {
	server, store := newResumeEvidenceServer(t)
	recordResumeWriter(t, store, "orders", "run-1/unit/0", time.Date(2026, 7, 17, 11, 0, 0, 0, time.UTC))
	require.NoError(t, store.ClaimTargetWrite(context.Background(), matlog.TargetWriteClaim{
		TargetIdentity: "renart-physical-target-v1:orders",
		CompletionID:   "other-run", AssetID: "pipeline:orders",
	}))

	err := server.validateResumeCompletedResults(context.Background(), webscheduler.RunResumeValidationRequest{
		OriginalRunID: "run-1",
		Completed:     []webscheduler.RunResumeCompletedAsset{resumeCompleted("orders", "run-1", 0)},
	})

	require.Error(t, err, "another run is writing the destination right now")
}

func TestValidateResumeCompletedResultsRequiresALedger(t *testing.T) {
	err := (&webServer{}).validateResumeCompletedResults(context.Background(), webscheduler.RunResumeValidationRequest{})
	require.Error(t, err)
}
