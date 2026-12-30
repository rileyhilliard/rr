//go:build rr_integration

package logins

// Only binaries built by the test harness skip limits on the shared SSH fixture.
func init() { Default = nil }
