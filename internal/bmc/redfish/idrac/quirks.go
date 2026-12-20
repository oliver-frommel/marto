package idrac

// Package idrac isolates Dell PowerEdge (iDRAC9 / iDRAC10) Redfish OEM quirks
// so the generic Redfish driver stays clean and vendor overrides are unit-testable
// against recorded iDRAC JSON fixtures.
//
// Planned Phase 2 & Phase 4 Dell iDRAC behaviors:
//  1. Lifecycle Controller Jobs (/redfish/v1/Managers/iDRAC.Embedded.1/Jobs):
//     - Clear stale Scheduled/New pending jobs before submitting BIOS/RAID/Firmware jobs.
//     - Schedule OnReset config jobs and poll JobState until Completed/Failed.
//  2. Virtual Media (/redfish/v1/Managers/iDRAC.Embedded.1/VirtualMedia/CD & RemovableDisk):
//     - Enforce Inserted=true, WriteProtected=true on InsertMedia.
//     - Handle iDRAC boot-once Cd / UefiTarget nuances across iDRAC9 and iDRAC10.
//  3. BIOS Registry (/redfish/v1/Systems/System.Embedded.1/Bios & BiosRegistry):
//     - Merge registry metadata (AttributeType, ReadOnly, AllowableValues, Bounds)
//       for Metal3 HostFirmwareSettings / FirmwareSchema.
//  4. Firmware Updates (UpdateService/Actions/UpdateService.SimpleUpdate):
//     - Stage Dell Update Packages (.EXE DUPs) over sarcastic's HTTPS media server
//       and track LC Job + reboot completion.
//  5. PERC Hardware RAID:
//     - Handle OperationApplyTime (OnReset vs Immediate) and controller job queues.

const (
	DefaultSystemID  = "System.Embedded.1"
	DefaultManagerID = "iDRAC.Embedded.1"
	CDSlotID         = "CD"
	RemovableSlotID  = "RemovableDisk"
)

// JobState mirrors Dell Lifecycle Controller job lifecycle values.
type JobState string

const (
	JobNew                 JobState = "New"
	JobScheduled           JobState = "Scheduled"
	JobRunning             JobState = "Running"
	JobCompleted           JobState = "Completed"
	JobCompletedWithErrors JobState = "CompletedWithErrors"
	JobFailed              JobState = "Failed"
)

// IsTerminal reports whether a Dell LC Job has finished executing.
func (s JobState) IsTerminal() bool {
	switch s {
	case JobCompleted, JobCompletedWithErrors, JobFailed:
		return true
	default:
		return false
	}
}
