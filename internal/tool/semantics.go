package tool

// These are host-maintained declarations, not inferred from third-party annotations.
func BuiltinSemantics(name string) string {
	switch name {
	case "read_file", "list", "find", "grep", "current_time", "poll_command":
		return "no_effect"
	case "write_file", "edit_file", "mkdir":
		return "non_idempotent"
	case "stop_command":
		return "idempotent" // repeating stop for the same job cannot create another job
	default:
		return "unknown"
	}
}
