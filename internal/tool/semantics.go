package tool

// These are host-maintained declarations, not inferred from third-party annotations.
func BuiltinSemantics(name string) string {
	switch name {
	case "read_file", "list", "find", "grep", "current_time", "poll_command",
		"task_memory_read", "task_history_read", "history_search", "history_read", "session_files":
		return "no_effect"
	case "write_file", "edit_file", "mkdir":
		return "non_idempotent"
	case "stop_command", "task_memory_update":
		return "idempotent" // repeating stop for the same job cannot create another job
	default:
		return "unknown"
	}
}
