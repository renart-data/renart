package cmd

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"renart/internal/web/execution"
	webscheduler "renart/internal/web/scheduler"
)

// validateResumeCompletedResults proves that the results a resumed run keeps
// are still what the units that produced them wrote. Exact re-execution already
// proves the source and configuration are unchanged; this covers the data:
// another run may have written a kept asset's destination since, and the
// remaining units would then read different data than the kept units describe.
// It fails closed when a destination cannot be confirmed.
func (s *webServer) validateResumeCompletedResults(
	ctx context.Context,
	req webscheduler.RunResumeValidationRequest,
) error {
	if s == nil || s.matlogStore == nil {
		return fmt.Errorf("the completed results cannot be verified by this server")
	}
	identities := make([]string, 0, len(req.Completed))
	for _, completed := range req.Completed {
		identities = append(identities, completed.TargetIdentity)
	}
	writers, err := s.matlogStore.LatestWriters(ctx, identities)
	if err != nil {
		return fmt.Errorf("the completed results could not be verified: %w", err)
	}
	var changed, unconfirmed []string
	for _, completed := range req.Completed {
		writer, found := writers[completed.TargetIdentity]
		switch {
		case !found:
			unconfirmed = append(unconfirmed, completed.AssetName)
		case writer.Ambiguous ||
			writer.CompletionID != execution.ExecutionUnitCompletionID(completed.SourceRunID, completed.Position):
			changed = append(changed, completed.AssetName)
		}
	}
	sort.Strings(changed)
	sort.Strings(unconfirmed)
	switch {
	case len(changed) > 0:
		verb := "was"
		if len(changed) > 1 {
			verb = "were"
		}
		return fmt.Errorf(
			"%s %s written by another run since it completed, so the remaining units could read different data",
			strings.Join(changed, ", "), verb,
		)
	case len(unconfirmed) > 0:
		return fmt.Errorf(
			"the completed result of %s cannot be confirmed because its destination has an unfinished or missing write record",
			strings.Join(unconfirmed, ", "),
		)
	}
	return nil
}
