package cli

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	"uniondeploy/internal/api"
	"uniondeploy/internal/inventory"
	"uniondeploy/internal/spec"
	"uniondeploy/internal/state"
	"uniondeploy/internal/store"
)

// Even an authenticated remote agent must not inject terminal control sequences.
func safe(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf) {
			return '?'
		}
		return r
	}, s)
}
func value(s string) string {
	if s == "" {
		return "unknown"
	}
	return safe(s)
}
func instant(t time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	return t.UTC().Format(time.RFC3339)
}
func byteSize(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%dB", n)
	}
	const unit = 1024
	div, exp := int64(unit), 0
	for n/div >= unit && exp < 5 {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
func age(seconds *int64) string {
	if seconds == nil {
		return "unknown"
	}
	return (time.Duration(*seconds) * time.Second).String()
}
func observation(at, now time.Time) string {
	if at.IsZero() {
		return "unknown"
	}
	if at.After(now.Add(5 * time.Second)) {
		return instant(at) + " (clock skew)"
	}
	if now.Sub(at) > time.Minute {
		return instant(at) + " (stale)"
	}
	return instant(at)
}
func hint(b *bytes.Buffer, code string) {
	if code != "" {
		fmt.Fprintf(b, "    %s: %s\n", safe(code), state.NextAction(code))
	}
}
func operationText(b *bytes.Buffer, prefix string, o store.OperationSummary) {
	fmt.Fprintf(b, "  %s%s %s/%s %s gen=%d %s step=%s phase=%s", prefix, safe(o.ID), safe(string(o.Resource.Kind)), safe(o.Resource.ID), safe(o.Type), o.Generation, safe(string(o.Status)), value(o.Step), value(o.Execution.Phase))
	if o.Execution.NextAttemptAt != nil {
		fmt.Fprintf(b, " retry=%s", instant(*o.Execution.NextAttemptAt))
	}
	fmt.Fprintln(b)
	code := o.ErrorCode
	if code == "" {
		code = o.Execution.ErrorCode
	}
	if code != "" {
		fmt.Fprintf(b, "    error=%s\n", safe(code))
	}
	if o.NextAction != "" {
		fmt.Fprintf(b, "    Next: %s\n", safe(o.NextAction))
	}
}
func restoreText(b *bytes.Buffer, label string, v *store.RestoreCheck) {
	if v == nil {
		return
	}
	fmt.Fprintf(b, "    %s: %s phase=%s op=%s gen=%d at=%s scope=%s", label, safe(string(v.Status)), safe(v.Phase), safe(v.OperationID), v.Generation, instant(v.UpdatedAt), safe(v.VerificationScope))
	if v.DestinationID != "" {
		fmt.Fprintf(b, " destination=%s@%d snapshot=%s", safe(v.DestinationID), v.DestinationGeneration, safe(v.SnapshotID))
	} else {
		fmt.Fprintf(b, " backup=%s", safe(v.BackupOperationID))
	}
	fmt.Fprintln(b)
	hint(b, v.ErrorCode)
}
func resourceText(b *bytes.Buffer, v store.Summary, now time.Time) {
	fmt.Fprintf(b, "  %s/%s generation accepted=%d applied=%d", safe(string(v.Ref.Kind)), safe(v.Ref.ID), v.Generation, v.AppliedGeneration)
	if v.Runtime != nil {
		fmt.Fprintf(b, " container=%s health=%s runtimeGeneration=%d observed=%s", value(v.Runtime.State), value(v.Runtime.Health), v.Runtime.Generation, observation(v.Runtime.ObservedAt, now))
	} else if v.Ref.Kind != spec.KindBackupDestination {
		fmt.Fprint(b, " container=unknown health=unknown")
	}
	fmt.Fprintln(b)
	if v.Generation != v.AppliedGeneration {
		hint(b, "generation_pending")
	}
	if v.Runtime != nil {
		hint(b, v.Runtime.ErrorCode)
		if v.Runtime.Health == "unhealthy" && v.Maintenance == nil {
			hint(b, "health_not_ready")
		}
	}
	if v.Maintenance != nil {
		fmt.Fprintf(b, "    Maintenance: %s operation=%s\n", safe(v.Maintenance.Reason), safe(v.Maintenance.OperationID))
	}
	if v.LatestOperation != nil {
		operationText(b, "Last operation: ", *v.LatestOperation)
	}
	if v.Ref.Kind == spec.KindNepod {
		fmt.Fprintf(b, "    Backups: %s\n", value(v.ProtectionState))
		if v.ProtectionState == "unconfigured" {
			hint(b, "no_backup_policy")
		}
		if v.Schedule != nil {
			fmt.Fprintf(b, "    Schedule: enabled=%t every=%s", v.Schedule.Enabled, safe(v.Schedule.Every))
			if v.Schedule.NextRunAt != nil {
				fmt.Fprintf(b, " next=%s", instant(*v.Schedule.NextRunAt))
			}
			fmt.Fprintln(b)
			hint(b, v.Schedule.ErrorCode)
		}
		for _, p := range v.Protection {
			fmt.Fprintf(b, "    -> %s dataAge=%s fresh=%t", safe(p.DestinationID), age(p.AgeSeconds), p.Fresh)
			if p.CapturedAt != nil {
				fmt.Fprintf(b, " captured=%s", instant(*p.CapturedAt))
			}
			if p.DeliveredAt != nil {
				fmt.Fprintf(b, " delivered=%s", instant(*p.DeliveredAt))
			}
			fmt.Fprintln(b)
			hint(b, p.ErrorCode)
			if p.Delivery != nil {
				d := p.Delivery
				fmt.Fprintf(b, "       Delivery: %s attempts=%d op=%s", safe(d.State), d.Attempts, safe(d.OperationID))
				if d.NextAttemptAt != nil {
					fmt.Fprintf(b, " next=%s", instant(*d.NextAttemptAt))
				}
				fmt.Fprintln(b)
				hint(b, d.ErrorCode)
				if d.NextAction != "" {
					fmt.Fprintf(b, "       Next: %s\n", safe(d.NextAction))
				}
			}
		}
		if v.LastRestoreCheck == nil {
			hint(b, "restore_not_verified")
		} else {
			restoreText(b, "Last restore check", v.LastRestoreCheck)
		}
		if v.LastVerifiedRestore != nil && (v.LastRestoreCheck == nil || v.LastVerifiedRestore.OperationID != v.LastRestoreCheck.OperationID) {
			restoreText(b, "Previous verified restore", v.LastVerifiedRestore)
		}
	}
	if s := v.Storage; s != nil {
		fmt.Fprintf(b, "    Repository: used=%s quota=%s remaining=%s diskFree=%s maintenance=%s observed=%s\n", byteSize(s.UsedBytes), byteSize(s.QuotaBytes), byteSize(s.QuotaRemainingBytes), byteSize(s.FreeBytes), value(s.Maintenance), observation(s.ObservedAt, now))
		hint(b, s.ErrorCode)
	}
}
func statusText(b *bytes.Buffer, v api.StatusResult) {
	fmt.Fprintf(b, "Agent %s observed=%s runtime=%t executor=%t scheduler=%t\n", value(v.AgentVersion), instant(v.ObservedAt), v.RuntimeEnabled, v.ExecutorEnabled, v.SchedulerEnabled)
	if h := v.Host; h != nil {
		fmt.Fprintf(b, "Host: %s/%s CPUs=%d", safe(h.OS), safe(h.Architecture), h.CPUs)
		if h.MemoryTotalBytes != nil {
			fmt.Fprintf(b, " RAM=%s", byteSize(*h.MemoryTotalBytes))
		}
		if h.MemoryAvailableBytes != nil {
			fmt.Fprintf(b, " RAMAvailable=%s", byteSize(*h.MemoryAvailableBytes))
		}
		if h.StateFreeBytes != nil {
			fmt.Fprintf(b, " stateDiskFree=%s", byteSize(*h.StateFreeBytes))
		}
		fmt.Fprintf(b, " observed=%s\n", observation(h.ObservedAt, v.ObservedAt))
		for _, e := range h.Errors {
			hint(b, e)
		}
	}
	fmt.Fprintf(b, "Queue: queued=%d running=%d blocked=%d waitingDriver=%d resources=%d\n", v.Stats.Queued, v.Stats.Running, v.Stats.Blocked, v.Stats.WaitingDriver, v.Stats.Resources)
	if s := v.Staging; s != nil {
		fmt.Fprintf(b, "Staging: %s/%s copies=%d/%d diskFree=%s observed=%s\n", byteSize(s.Bytes), byteSize(s.MaxBytes), s.Copies, s.MaxCopies, byteSize(s.FreeBytes), observation(s.ObservedAt, v.ObservedAt))
		hint(b, s.ErrorCode)
	} else {
		fmt.Fprintln(b, "Staging: unknown")
	}
	if v.Resource != nil {
		resourceText(b, *v.Resource, v.ObservedAt)
	} else {
		for _, r := range v.Resources {
			resourceText(b, r, v.ObservedAt)
		}
		if len(v.Resources) == 0 {
			fmt.Fprintln(b, "Resources: none")
		}
	}
	if len(v.Operations) > 0 {
		fmt.Fprintln(b, "Active operations:")
		for _, o := range v.Operations {
			operationText(b, "", o)
		}
	}
	if v.OperationsMore {
		fmt.Fprintln(b, "Active operations truncated at 50; use status --kind KIND --id ID to narrow the list.")
	}
	if v.NextCursor != "" {
		fmt.Fprintf(b, "More resources: status with the same endpoint and --cursor %s\n", safe(v.NextCursor))
	}
}
func renderStatus(w io.Writer, v api.StatusResult) error {
	var b bytes.Buffer
	statusText(&b, v)
	_, err := io.Copy(w, &b)
	return err
}
func renderFleet(w io.Writer, v fleetStatus) error {
	var b bytes.Buffer
	if len(v.Hosts) == 0 {
		fmt.Fprintln(&b, "No VPS in inventory; use hosts add.")
	}
	for i, h := range v.Hosts {
		if i > 0 {
			fmt.Fprintln(&b)
		}
		fmt.Fprintf(&b, "VPS %s (%s) reachable=%t complete=%t received=%s\n", safe(h.Name), safe(h.Address), h.Reachable, h.Complete, instant(h.ReceivedAt))
		if h.ErrorCode != "" {
			fmt.Fprintf(&b, "  %s: %s\n", safe(h.ErrorCode), safe(h.NextAction))
		}
		if h.Status != nil {
			statusText(&b, *h.Status)
		}
	}
	_, err := io.Copy(w, &b)
	return err
}
func renderInventory(w io.Writer, v inventory.Inventory) error {
	var b bytes.Buffer
	fmt.Fprintln(&b, "NAME\tADDRESS\tSSH USER/PORT")
	for _, h := range v.Hosts {
		fmt.Fprintf(&b, "%s\t%s\t%s/%d\n", safe(h.Name), safe(h.Address), safe(h.User), h.Port)
	}
	fmt.Fprintln(&b, "Inventory only; use status --all --format text for live observations.")
	_, err := io.Copy(w, &b)
	return err
}
