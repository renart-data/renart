package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bruin-data/bruin/pkg/pipeline"
	bruinscheduler "github.com/bruin-data/bruin/pkg/scheduler"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func intPtr(value int) *int { return &value }

func TestResolveDirectRetryPolicyPrecedence(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		pipelineValue *int
		assetValue    *int
		want          int
	}{
		{name: "unset means no retries", want: 0},
		{name: "pipeline value applies", pipelineValue: intPtr(3), want: 3},
		{name: "asset value wins", pipelineValue: intPtr(3), assetValue: intPtr(1), want: 1},
		{name: "explicit zero on the asset disables retries", pipelineValue: intPtr(3), assetValue: intPtr(0), want: 0},
		{name: "negative is ignored", pipelineValue: intPtr(-2), want: 0},
		{name: "huge value is bounded", pipelineValue: intPtr(500), want: directRetryMaxRetries},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			pl := &pipeline.Pipeline{Retries: test.pipelineValue}
			asset := &pipeline.Asset{Retries: test.assetValue}
			assert.Equal(t, test.want, resolveDirectRetryPolicy(pl, asset).retries)
		})
	}
}

func TestDirectRetryPolicyDelay(t *testing.T) {
	t.Parallel()

	t.Run("cooldown is a fixed wait", func(t *testing.T) {
		t.Parallel()
		policy := resolveDirectRetryPolicy(
			&pipeline.Pipeline{Retries: intPtr(2)},
			&pipeline.Asset{RetriesDelay: intPtr(7)},
		)
		assert.Equal(t, 7*time.Second, policy.delay(1))
		assert.Equal(t, 7*time.Second, policy.delay(2))
	})
	t.Run("asset cooldown wins over the pipeline cooldown", func(t *testing.T) {
		t.Parallel()
		policy := resolveDirectRetryPolicy(
			&pipeline.Pipeline{Retries: intPtr(2), RetriesDelay: intPtr(30)},
			&pipeline.Asset{RetriesDelay: intPtr(1)},
		)
		assert.Equal(t, time.Second, policy.delay(1))
	})
	t.Run("a zero delay retries at once", func(t *testing.T) {
		t.Parallel()
		policy := resolveDirectRetryPolicy(
			&pipeline.Pipeline{Retries: intPtr(2), RetriesDelay: intPtr(0)},
			&pipeline.Asset{},
		)
		assert.Zero(t, policy.delay(1))
	})
	t.Run("without a cooldown the wait backs off with a cap", func(t *testing.T) {
		t.Parallel()
		policy := resolveDirectRetryPolicy(&pipeline.Pipeline{Retries: intPtr(9)}, &pipeline.Asset{})
		withinJitter := func(want, got time.Duration) bool {
			return got >= time.Duration(float64(want)*0.8) && got <= time.Duration(float64(want)*1.2)
		}
		assert.True(t, withinJitter(5*time.Second, policy.delay(1)))
		assert.True(t, withinJitter(10*time.Second, policy.delay(2)))
		assert.True(t, withinJitter(20*time.Second, policy.delay(3)))
		assert.True(t, withinJitter(directRetryMaxDelay, policy.delay(9)))
	})
}

func TestClassifyDirectRetry(t *testing.T) {
	t.Parallel()

	sqlAsset := func(mode string) *pipeline.Asset {
		asset := &pipeline.Asset{Name: "a.b", Type: pipeline.AssetTypeDuckDBQuery}
		switch mode {
		case "":
		case "view":
			asset.Materialization.Type = pipeline.MaterializationTypeView
		case "table":
			asset.Materialization.Type = pipeline.MaterializationTypeTable
		default:
			asset.Materialization.Type = pipeline.MaterializationTypeTable
			asset.Materialization.Strategy = pipeline.MaterializationStrategy(mode)
		}
		return asset
	}
	withHooks := sqlAsset("table")
	withHooks.Hooks.Post = []pipeline.Hook{{Query: "grant select on a.b to reader"}}
	pythonManaged := &pipeline.Asset{Name: "a.py", Type: pipeline.AssetTypePython}
	pythonManaged.Materialization.Type = pipeline.MaterializationTypeTable
	api := &pipeline.Asset{Name: "a.api", Type: pipeline.AssetType(apiAssetType)}
	apiAppend := &pipeline.Asset{Name: "a.api", Type: pipeline.AssetType(apiAssetType)}
	apiAppend.Materialization.Type = pipeline.MaterializationTypeTable
	apiAppend.Materialization.Strategy = pipeline.MaterializationStrategyAppend

	tests := []struct {
		name  string
		asset *pipeline.Asset
		want  directRetryClass
	}{
		{"nil asset", nil, directRetryNever},
		{"view", sqlAsset("view"), directRetryAlways},
		{"table create+replace", sqlAsset("table"), directRetryAlways},
		{"truncate+insert", sqlAsset("truncate+insert"), directRetryAlways},
		{"delete+insert", sqlAsset("delete+insert"), directRetryAlways},
		{"merge", sqlAsset("merge"), directRetryAlways},
		{"time_interval", sqlAsset("time_interval"), directRetryAlways},
		{"append", sqlAsset("append"), directRetryNever},
		{"scd2", sqlAsset("scd2_by_time"), directRetryNever},
		{"data vault", sqlAsset("datavault_hub"), directRetryNever},
		{"ddl", sqlAsset("ddl"), directRetryNever},
		{"free-form SQL", sqlAsset(""), directRetryNever},
		{"hooks", withHooks, directRetryNever},
		{"managed python load", pythonManaged, directRetryBeforeWrite},
		{"plain python", &pipeline.Asset{Name: "a.py", Type: pipeline.AssetTypePython}, directRetryNever},
		{"ingestr", &pipeline.Asset{Name: "a.i", Type: pipeline.AssetTypeIngestr}, directRetryNever},
		{"seed", &pipeline.Asset{Name: "a.s", Type: pipeline.AssetTypeDuckDBSeed}, directRetryAlways},
		{"sensor", &pipeline.Asset{Name: "a.w", Type: pipeline.AssetType("bq.sensor.query")}, directRetryAlways},
		{"api replace", api, directRetryAlways},
		{"api append", apiAppend, directRetryBeforeWrite},
		{"unknown type", &pipeline.Asset{Name: "a.x", Type: pipeline.AssetType("custom.thing")}, directRetryNever},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, reason := classifyDirectRetry(test.asset)
			assert.Equal(t, test.want, got)
			if got == directRetryNever {
				assert.NotEmpty(t, reason, "an unsafe asset explains itself in the log")
			}
		})
	}
}

func TestDecideDirectRetry(t *testing.T) {
	t.Parallel()

	failure := errors.New("connection reset by peer")
	policy := directRetryPolicy{retries: 2}
	live := context.Background()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name      string
		ctx       context.Context
		policy    directRetryPolicy
		class     directRetryClass
		attempt   int
		started   bool
		err       error
		wantRetry bool
		wantWhy   string
	}{
		{name: "idempotent asset retries", ctx: live, policy: policy, class: directRetryAlways, attempt: 1, err: failure, wantRetry: true},
		{name: "last retry is still allowed", ctx: live, policy: policy, class: directRetryAlways, attempt: 2, err: failure, wantRetry: true},
		{name: "budget exhausted", ctx: live, policy: policy, class: directRetryAlways, attempt: 3, err: failure, wantWhy: "all 2 retries were used"},
		{name: "no retries configured stays silent", ctx: live, policy: directRetryPolicy{}, class: directRetryAlways, attempt: 1, err: failure},
		{name: "unsafe asset is explained", ctx: live, policy: policy, class: directRetryNever, attempt: 1, err: failure, wantWhy: "unsafe"},
		{name: "before the write", ctx: live, policy: policy, class: directRetryBeforeWrite, attempt: 1, err: failure, wantRetry: true},
		{name: "after the write started", ctx: live, policy: policy, class: directRetryBeforeWrite, attempt: 1, started: true, err: failure, wantWhy: "already started"},
		{name: "permanent error", ctx: live, policy: policy, class: directRetryAlways, attempt: 1, err: markNonRetryable(failure, "not configured"), wantWhy: "not configured"},
		{name: "cancelled run", ctx: cancelled, policy: policy, class: directRetryAlways, attempt: 1, err: failure},
		{name: "cancellation error", ctx: live, policy: policy, class: directRetryAlways, attempt: 1, err: fmt.Errorf("stopped: %w", context.Canceled)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			decision := decideDirectRetry(test.ctx, test.policy, test.class, "unsafe", test.attempt, test.started, test.err)
			assert.Equal(t, test.wantRetry, decision.retry)
			if test.wantWhy == "" {
				assert.Empty(t, decision.reason)
			} else {
				assert.Contains(t, decision.reason, test.wantWhy)
			}
		})
	}
}

func TestNonRetryableErrorKeepsItsMessage(t *testing.T) {
	t.Parallel()

	base := errors.New("connection \"warehouse\" not found")
	marked := markNonRetryable(base, "the asset's connections are not configured")
	assert.Equal(t, base.Error(), marked.Error())
	assert.ErrorIs(t, marked, base)
	assert.Nil(t, markNonRetryable(nil, "unused"))
}

func TestTrackTargetWriteStartReportsAndForwards(t *testing.T) {
	t.Parallel()

	var forwarded []string
	ctx := withTargetWriteStartCallback(context.Background(), func(name string) error {
		forwarded = append(forwarded, name)
		return nil
	})
	tracked, started := trackTargetWriteStart(ctx)
	assert.False(t, started())
	require.NoError(t, reportTargetWriteStarting(tracked, "analytics.orders"))
	assert.True(t, started())
	assert.Equal(t, []string{"analytics.orders"}, forwarded)

	bare, bareStarted := trackTargetWriteStart(context.Background())
	require.NoError(t, reportTargetWriteStarting(bare, "analytics.orders"))
	assert.True(t, bareStarted())
}

// createRetryWorkspace writes one DuckDB pipeline with a single asset. The
// asset's front matter lines are inserted verbatim so tests can pick a
// materialization strategy.
func createRetryWorkspace(t *testing.T, pipelineYAML, assetFrontMatter string) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "analytics", "assets"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "duckdb-files"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".bruin.yml"), []byte(strings.TrimSpace(`
default_environment: default
environments:
  default:
    connections:
      duckdb:
        - name: duck-main
          path: duckdb-files/main.db
`)+"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "analytics", "pipeline.yml"), []byte(pipelineYAML), 0o644))
	asset := "/* @bruin\nname: analytics.orders\ntype: duckdb.sql\nconnection: duck-main\n" +
		assetFrontMatter + "@bruin */\nselect 1 as value\n"
	require.NoError(t, os.WriteFile(filepath.Join(root, "analytics", "assets", "orders.sql"), []byte(asset), 0o644))
	return root
}

// failMainTasks makes the first `failures` physical attempts of the asset fail
// and returns the number of attempts seen so far.
func failMainTasks(executor *HybridBruinExecutor, failures int32, err error) *atomic.Int32 {
	var attempts atomic.Int32
	executor.SetDirectTaskGate(func(_ context.Context, instance bruinscheduler.TaskInstance) error {
		if instance.GetType() != bruinscheduler.TaskInstanceTypeMain {
			return nil
		}
		if attempts.Add(1) <= failures {
			return err
		}
		return nil
	})
	return &attempts
}

func TestDirectPipelineRunRetriesTransientFailureWithinOneStep(t *testing.T) {
	root := createRetryWorkspace(t, "id: pipeline-retry\nname: analytics\nretries: 2\n", "materialization:\n  type: table\n")
	executor := newCompatDirectExecutor(root, "")
	var waits []int
	executor.SetDirectRetryDelay(func(retryNumber int) time.Duration {
		waits = append(waits, retryNumber)
		return 0
	})
	attempts := failMainTasks(executor, 2, errors.New("connection reset by peer"))
	var assetEvents []string
	output, err := executor.RunPipeline(context.Background(), RunPipelineRequest{
		Target: "analytics",
		AssetEvent: func(event ExecutionAssetEvent) error {
			assetEvents = append(assetEvents, event.Asset+":"+event.Status)
			return nil
		},
	}, nil)

	require.NoError(t, err)
	assert.EqualValues(t, 3, attempts.Load(), "two failures and one success")
	assert.Equal(t, []int{1, 2}, waits)
	text := string(output)
	assert.Contains(t, text, "Attempt 1 of 3 failed: connection reset by peer. Retrying in")
	assert.Contains(t, text, "Attempt 2 of 3 failed")
	assert.Contains(t, text, "Succeeded on attempt 3.")
	assert.Equal(t,
		[]string{"analytics.orders:running", "analytics.orders:success"},
		assetEvents,
		"retries stay inside one running step; a failed event would mark the target dirty",
	)
}

func TestDirectPipelineRunWithoutRetriesFailsOnFirstAttempt(t *testing.T) {
	root := createRetryWorkspace(t, "id: pipeline-retry\nname: analytics\n", "materialization:\n  type: table\n")
	executor := newCompatDirectExecutor(root, "")
	attempts := failMainTasks(executor, 1, errors.New("connection reset by peer"))

	output, err := executor.RunPipeline(context.Background(), RunPipelineRequest{Target: "analytics"}, nil)

	require.Error(t, err)
	assert.EqualValues(t, 1, attempts.Load())
	assert.NotContains(t, string(output), "Retrying")
}

func TestDirectPipelineRunExplainsWhyAnUnsafeAssetIsNotRetried(t *testing.T) {
	root := createRetryWorkspace(t,
		"id: pipeline-retry\nname: analytics\nretries: 3\n",
		"materialization:\n  type: table\n  strategy: append\n",
	)
	executor := newCompatDirectExecutor(root, "")
	attempts := failMainTasks(executor, 1, errors.New("connection reset by peer"))

	output, err := executor.RunPipeline(context.Background(), RunPipelineRequest{Target: "analytics"}, nil)

	require.Error(t, err)
	assert.EqualValues(t, 1, attempts.Load(), "append may already have inserted rows")
	assert.Contains(t, string(output), "Not retrying: SQL with append materialization may already have changed data.")
}

func TestDirectPipelineRunAssetRetriesOverridePipelineRetries(t *testing.T) {
	root := createRetryWorkspace(t,
		"id: pipeline-retry\nname: analytics\nretries: 5\n",
		"retries: 0\nmaterialization:\n  type: table\n",
	)
	executor := newCompatDirectExecutor(root, "")
	attempts := failMainTasks(executor, 1, errors.New("connection reset by peer"))

	_, err := executor.RunPipeline(context.Background(), RunPipelineRequest{Target: "analytics"}, nil)

	require.Error(t, err)
	assert.EqualValues(t, 1, attempts.Load(), "an explicit 0 on the asset disables retries")
}

func TestDirectPipelineRunReportsExhaustedRetries(t *testing.T) {
	root := createRetryWorkspace(t, "id: pipeline-retry\nname: analytics\nretries: 1\n", "materialization:\n  type: table\n")
	executor := newCompatDirectExecutor(root, "")
	executor.SetDirectRetryDelay(func(int) time.Duration { return 0 })
	attempts := failMainTasks(executor, 10, errors.New("connection reset by peer"))

	output, err := executor.RunPipeline(context.Background(), RunPipelineRequest{Target: "analytics"}, nil)

	require.Error(t, err)
	assert.EqualValues(t, 2, attempts.Load())
	assert.Contains(t, string(output), "Not retrying: all 1 retries were used.")
}

func TestDirectPipelineRunCancellationStopsTheRetryWait(t *testing.T) {
	root := createRetryWorkspace(t, "id: pipeline-retry\nname: analytics\nretries: 3\n", "materialization:\n  type: table\n")
	executor := newCompatDirectExecutor(root, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancel as soon as the executor decides to wait, then ask for an hour.
	executor.SetDirectRetryDelay(func(int) time.Duration {
		cancel()
		return time.Hour
	})
	attempts := failMainTasks(executor, 10, errors.New("connection reset by peer"))

	started := time.Now()
	var terminal []string
	_, err := executor.RunPipeline(ctx, RunPipelineRequest{
		Target: "analytics",
		AssetEvent: func(event ExecutionAssetEvent) error {
			terminal = append(terminal, event.Status)
			return nil
		},
	}, nil)

	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Less(t, time.Since(started), time.Minute, "the wait ends on cancellation")
	assert.EqualValues(t, 1, attempts.Load(), "no attempt starts after cancellation")
	assert.Equal(t, []string{"running", "cancelled"}, terminal)
}
