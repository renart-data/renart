package service

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bruin-data/bruin/pkg/config"
	bruinexecutor "github.com/bruin-data/bruin/pkg/executor"
	"github.com/bruin-data/bruin/pkg/jinja"
	"github.com/bruin-data/bruin/pkg/pipeline"
	"github.com/bruin-data/bruin/pkg/scheduler"
)

const (
	// directRetryBaseDelay is the first wait when no `rerun_cooldown` is set. It
	// doubles for every further retry up to directRetryMaxDelay.
	directRetryBaseDelay = 5 * time.Second
	directRetryMaxDelay  = time.Minute
	// directRetryMaxRetries bounds a mistyped `retries` value. Retries run inside
	// one running step, so an unbounded number would hold its concurrency slot.
	directRetryMaxRetries = 10
)

// directRetryClass says how much a failed main task tells us about the state
// of the destination, and therefore whether running it again is safe.
type directRetryClass int

const (
	// directRetryNever: a failed attempt may have changed data that a second
	// attempt would change again (append, free-form SQL, hooks, user code).
	directRetryNever directRetryClass = iota
	// directRetryBeforeWrite: the operator reports the moment it starts
	// writing, so a failure before that point is safe to retry.
	directRetryBeforeWrite
	// directRetryAlways: re-running converges on the same destination state
	// (replace, truncate+insert, delete+insert, merge, time_interval, views) or
	// only reads (sensors).
	directRetryAlways
)

// directRetryPolicy is the effective retry setting of one asset.
type directRetryPolicy struct {
	retries int
	// fixedDelay is set when `rerun_cooldown` configures the wait; zero means
	// "retry at once".
	fixedDelay *time.Duration
}

// resolveDirectRetryPolicy applies Bruin's documented precedence: an explicit
// asset value (which already carries `default.retries`) wins over the pipeline
// value, and an explicit 0 disables retries. Unset means no retries, which is
// what Renart's settings page shows.
func resolveDirectRetryPolicy(pl *pipeline.Pipeline, asset *pipeline.Asset) directRetryPolicy {
	var retries, delaySeconds *int
	if asset != nil {
		retries, delaySeconds = asset.Retries, asset.RetriesDelay
	}
	if pl != nil {
		if retries == nil {
			retries = pl.Retries
		}
		if delaySeconds == nil {
			delaySeconds = pl.RetriesDelay
		}
	}
	policy := directRetryPolicy{}
	if retries != nil && *retries > 0 {
		policy.retries = min(*retries, directRetryMaxRetries)
	}
	if delaySeconds != nil && *delaySeconds >= 0 {
		delay := time.Duration(*delaySeconds) * time.Second
		policy.fixedDelay = &delay
	}
	return policy
}

func (p directRetryPolicy) delay(retryNumber int) time.Duration {
	if p.fixedDelay != nil {
		return *p.fixedDelay
	}
	delay := directRetryBaseDelay
	for step := 1; step < retryNumber && delay < directRetryMaxDelay; step++ {
		delay *= 2
	}
	delay = min(delay, directRetryMaxDelay)
	// +/-20% jitter keeps parallel units that failed together from retrying in
	// lockstep against the same source.
	jitter := 0.8 + 0.4*rand.Float64()
	return time.Duration(float64(delay) * jitter)
}

// classifyDirectRetry decides how a failed main task of this asset may be
// retried. Anything not positively known to be idempotent is "never".
func classifyDirectRetry(asset *pipeline.Asset) (directRetryClass, string) {
	if asset == nil {
		return directRetryNever, "the asset is unknown"
	}
	if len(asset.Hooks.Pre) > 0 || len(asset.Hooks.Post) > 0 {
		return directRetryNever, "the asset has pre/post hooks that may already have run"
	}
	mode := normalizedMaterializationMode(asset)
	switch {
	case isSensorAssetType(asset.Type):
		return directRetryAlways, ""
	case isAPIAsset(asset), isLoadAsset(asset):
		if directRetryIdempotentMode(mode) {
			return directRetryAlways, ""
		}
		if isAPIAsset(asset) && mode == materializationModeAppend {
			// The API fetch runs before the load and reports the write start, so
			// a failed request is retried while a failed load is not.
			return directRetryBeforeWrite, ""
		}
		return directRetryNever, fmt.Sprintf("%s loads cannot be repeated safely after a failure", mode)
	case strings.HasSuffix(strings.ToLower(strings.TrimSpace(string(asset.Type))), ".seed"):
		return directRetryAlways, ""
	case asset.Type == pipeline.AssetTypePython:
		if asset.Materialization.Type == pipeline.MaterializationTypeTable {
			return directRetryBeforeWrite, ""
		}
		return directRetryNever, "Python code can have side effects that Renart cannot see"
	case asset.Type == pipeline.AssetTypeIngestr:
		return directRetryNever, "ingestr loads cannot be repeated safely after a failure"
	case isQueryAssetType(asset.Type):
		if directRetryIdempotentMode(mode) {
			return directRetryAlways, ""
		}
		return directRetryNever, fmt.Sprintf("SQL with %s materialization may already have changed data", mode)
	default:
		return directRetryNever, "this asset type cannot be repeated safely after a failure"
	}
}

func directRetryIdempotentMode(mode string) bool {
	switch mode {
	case materializationModeView,
		materializationModeReplace,
		materializationModeTruncate,
		materializationModeDeleteInsert,
		materializationModeMerge,
		materializationModeTimeInterval:
		return true
	default:
		return false
	}
}

// nonRetryableError marks a failure that a new attempt cannot fix: policy and
// access denials, missing connections, and a sensor that has already waited
// for its full timeout. The wrapped message is unchanged.
type nonRetryableError struct {
	err    error
	reason string
}

func (e *nonRetryableError) Error() string { return e.err.Error() }
func (e *nonRetryableError) Unwrap() error { return e.err }

func markNonRetryable(err error, reason string) error {
	if err == nil {
		return nil
	}
	return &nonRetryableError{err: err, reason: reason}
}

func nonRetryableReason(err error) (string, bool) {
	var marked *nonRetryableError
	if errors.As(err, &marked) {
		return marked.reason, true
	}
	return "", false
}

// retryDecision explains why the next attempt does or does not happen.
type retryDecision struct {
	retry  bool
	reason string
}

func decideDirectRetry(
	ctx context.Context,
	policy directRetryPolicy,
	class directRetryClass,
	neverReason string,
	completedAttempts int,
	writeStarted bool,
	err error,
) retryDecision {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return retryDecision{}
	}
	if completedAttempts-1 >= policy.retries {
		if policy.retries == 0 {
			return retryDecision{}
		}
		return retryDecision{reason: fmt.Sprintf("all %d retries were used", policy.retries)}
	}
	if reason, marked := nonRetryableReason(err); marked {
		return retryDecision{reason: reason}
	}
	switch class {
	case directRetryAlways:
		return retryDecision{retry: true}
	case directRetryBeforeWrite:
		if writeStarted {
			return retryDecision{reason: "the write to the destination had already started"}
		}
		return retryDecision{retry: true}
	default:
		return retryDecision{reason: neverReason}
	}
}

// runDirectTaskWithRetry runs one physical task and repeats it according to the
// asset's retry policy. Retries stay inside the caller's single running step,
// so the target-write claim, the run unit and the concurrency budget slot are
// shared by every attempt, and cancellation of ctx ends the wait at once. It
// returns the number of attempts made.
func (e *HybridBruinExecutor) runDirectTaskWithRetry(
	runCtx context.Context,
	pl *pipeline.Pipeline,
	instance scheduler.TaskInstance,
	renderer *jinja.Renderer,
	manager config.ConnectionAndDetailsGetter,
	seq *bruinexecutor.Sequential,
	fullRefreshSeq *bruinexecutor.Sequential,
	printer *streamCaptureWriter,
) (int, error) {
	asset := instance.GetAsset()
	policy := directRetryPolicy{}
	if instance.GetType() == scheduler.TaskInstanceTypeMain {
		policy = resolveDirectRetryPolicy(pl, asset)
	}
	class, neverReason := classifyDirectRetry(asset)
	logWriter := newDirectAssetLogWriter(printer, pl, asset)

	attempts := 0
	for {
		attempts++
		attemptCtx, writeStarted := trackTargetWriteStart(runCtx)
		err := e.runDirectTask(attemptCtx, pl, instance, renderer, manager, seq, fullRefreshSeq, printer)
		if err == nil {
			if attempts > 1 {
				writeDirectRetryLine(logWriter, "Succeeded on attempt %d.", attempts)
			}
			return attempts, nil
		}
		decision := decideDirectRetry(runCtx, policy, class, neverReason, attempts, writeStarted(), err)
		if !decision.retry {
			if decision.reason != "" {
				writeDirectRetryLine(logWriter, "Attempt %d failed: %s. Not retrying: %s.", attempts, summarizeRetryError(err), decision.reason)
			}
			return attempts, err
		}
		delay := policy.delay(attempts)
		if e.directRetryDelay != nil {
			delay = e.directRetryDelay(attempts)
		}
		writeDirectRetryLine(
			logWriter,
			"Attempt %d of %d failed: %s. Retrying in %s.",
			attempts, policy.retries+1, summarizeRetryError(err), delay.Round(time.Millisecond),
		)
		if waitErr := waitForDirectRetry(runCtx, delay); waitErr != nil {
			return attempts, fmt.Errorf("%w; retry cancelled: %w", err, waitErr)
		}
	}
}

func waitForDirectRetry(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func writeDirectRetryLine(writer *directAssetLogWriter, format string, args ...any) {
	_, _ = fmt.Fprintf(writer, format+"\n", args...)
	_ = writer.Flush()
}

// summarizeRetryError keeps a multi-line operator error to one log line.
func summarizeRetryError(err error) string {
	message := strings.TrimSpace(err.Error())
	if line, _, found := strings.Cut(message, "\n"); found {
		message = strings.TrimSpace(line)
	}
	const limit = 300
	if len(message) > limit {
		// Cut on a rune boundary so a multi-byte character is never split.
		cut := limit
		for cut > 0 && !utf8.RuneStart(message[cut]) {
			cut--
		}
		message = message[:cut] + "…"
	}
	return message
}
