package formatters

import "github.com/rileyhilliard/rr/internal/output"

// runResults is what a formatter found out about one or more finished runs. A
// log can hold several, as `npm test --workspaces` leaves. A formatter keeps
// the earlier ones here and adds the current run to them, so a failure in one
// package isn't hidden when the next one passes.
type runResults struct {
	passed, failed, skipped, errors int
	failures                        []output.TestFailure
}

// resultsOf returns everything provider has read so far.
func resultsOf(provider output.TestSummaryProvider) runResults {
	var r runResults
	r.passed, r.failed, r.skipped, r.errors = provider.GetTestCounts()
	r.failures = provider.GetTestFailures()
	return r
}
