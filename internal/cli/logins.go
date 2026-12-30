package cli

// A notice without a host means rr couldn't keep a login history at all.
func loginNotice(alias, message string) {
	status := "waiting"
	if alias == "" {
		status = "warn"
	}
	emitWarning(PhaseEvent{
		Type: "phase", Phase: "connect", Status: status, Host: alias,
		Details: map[string]any{"message": message},
	}, message)
}
