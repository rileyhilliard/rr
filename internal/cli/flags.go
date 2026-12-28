package cli

import (
	"fmt"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
)

// ValidateLocalAndTag checks that --local and --tag are not used together.
// These flags are mutually exclusive: --local forces local execution while
// --tag selects remote hosts by tag.
func ValidateLocalAndTag(local bool, tag string) error {
	if local && tag != "" {
		return errors.New(errors.ErrConfig,
			"--local and --tag cannot be used together",
			"Use --local to run locally, or --tag to select remote hosts, but not both.")
	}
	return nil
}

// ParseProbeTimeout parses a probe timeout string into a duration.
// Returns zero duration if the flag is empty.
func ParseProbeTimeout(flag string) (time.Duration, error) {
	if flag == "" {
		return 0, nil
	}

	duration, err := time.ParseDuration(flag)
	if err != nil {
		return 0, errors.WrapWithCode(err, errors.ErrConfig,
			fmt.Sprintf("'%s' doesn't look like a valid timeout", flag),
			"Try something like 5s, 2m, or 500ms.")
	}
	return duration, nil
}
