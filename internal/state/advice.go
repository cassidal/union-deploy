package state

// NextAction is a fixed, secret-free hint, never a command to execute automatically.
func NextAction(code string) string {
	switch code {
	case "":
		return ""
	case "no_remote_backup", "backup_stale":
		return "Check the backup schedule and deliveries; run backup run if needed."
	case "clock_skew":
		return "Check host clock synchronization; freshness is unknown until clocks agree."
	case "staging_full", "staging_capacity", "capacity_exceeded", "insufficient_space", "staging_limit", "staging_bytes_limit", "staging_copies_limit", "staging_space_unavailable", "staging_insufficient_space":
		return "Check staging limits and free space; restore delivery before removing any undelivered copy."
	case "waiting_driver", "driver_unavailable":
		return "Enable the required runtime and check agent capabilities."
	case "blocked", "legacy_recovery_required", "recovery_failed":
		return "Inspect operation get and actual runtime state; keep the maintenance lock until recovery is resolved."
	case "docker_unavailable":
		return "Check Docker service and socket access on this VPS."
	case "missing_data", "data_missing", "data_missing_or_unsafe", "data_not_ready", "vault_database_missing", "data_directory_replaced":
		return "Locate the original data or restore a verified backup; do not initialize an empty vault."
	case "remote_repository_unavailable", "repository_unavailable", "repository_tls_invalid", "repository_auth_invalid":
		return "Check destination reachability, pinned TLS certificate, credentials and repository free space."
	case "foreign_container", "container_name_conflict", "duplicate_container", "repository_foreign_container":
		return "Inspect Docker ownership labels and conflicting containers; do not delete an unowned container."
	case "secret_unavailable", "backup_secret_unavailable":
		return "Check referenced private secret files on the agent; never paste their values into diagnostics."
	case "health_not_ready":
		return "Check container health and the latest operation; service readiness is not confirmed."
	case "status_incomplete", "status_page_limit", "invalid_status_cursor", "invalid_status_response":
		return "Retry targeted status and check agent/CLI compatibility; this inventory view is incomplete."
	case "no_backup_policy":
		return "Configure independent BackupDestinations and a backup schedule."
	case "restore_not_verified":
		return "Run restore verify for a selected backup; validate login and attachments before activation."
	case "agent_not_installed":
		return "Install the agent on this VPS."
	case "agent_unavailable", "unavailable":
		return "Check VPS connectivity, SSH credentials and host key, then the union-agent service."
	case "generation_pending":
		return "Inspect the apply operation and its error before submitting another generation."
	case "retry_exhausted":
		return "Fix destination connectivity, TLS, credentials or capacity, then explicitly retry backup deliver."
	default:
		return "Inspect operation get and agent doctor; correct the reported cause before retrying."
	}
}

// Issue carries a stable code and a fixed operator hint; no raw diagnostics.
type Issue struct {
	Scope      string `json:"scope"`
	Code       string `json:"code"`
	NextAction string `json:"nextAction"`
}

func NewIssue(scope, code string) Issue {
	return Issue{Scope: scope, Code: code, NextAction: NextAction(code)}
}
