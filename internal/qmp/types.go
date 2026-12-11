package qmp

import (
	"encoding/json"
	"fmt"
)

// Args is a sealed marker interface for QMP command arguments.
// Only types in this package can implement it (via the unexported method),
// preventing arbitrary values from being passed to Execute().
type Args interface {
	qmpArgs() // unexported method seals the interface to this package
}

// request represents a QMP command envelope.
type request struct {
	Execute   string `json:"execute"`
	Arguments Args   `json:"arguments,omitempty"`
}

// response represents a QMP command response or asynchronous event.
type response struct {
	Return json.RawMessage `json:"return,omitempty"`
	Error  *Error          `json:"error,omitempty"`
	Event  string          `json:"event,omitempty"`
}

// Error represents a QMP protocol-level error.
type Error struct {
	Class string `json:"class"`
	Desc  string `json:"desc"`
}

// Error returns the QMP error class and description.
func (e *Error) Error() string {
	return fmt.Sprintf("QMP error [%s]: %s", e.Class, e.Desc)
}

// BlockJobStatus represents the status of a block job (QMP JobStatus).
type BlockJobStatus string

const (
	BlockJobStatusUndefined BlockJobStatus = "undefined"
	BlockJobStatusCreated   BlockJobStatus = "created"
	BlockJobStatusRunning   BlockJobStatus = "running"
	BlockJobStatusPaused    BlockJobStatus = "paused"
	BlockJobStatusReady     BlockJobStatus = "ready"
	BlockJobStatusStandby   BlockJobStatus = "standby"
	BlockJobStatusWaiting   BlockJobStatus = "waiting"
	BlockJobStatusPending   BlockJobStatus = "pending"
	BlockJobStatusAborting  BlockJobStatus = "aborting"
	BlockJobStatusConcluded BlockJobStatus = "concluded"
	BlockJobStatusNull      BlockJobStatus = "null"
)

// IsTerminal reports whether the job reached a finished state: concluded and
// null are terminal, and a job in pending (finished work, finalization may
// still fail), aborting (will finish with an error), or undefined (erroneous
// default) can never become ready again, so they are terminal-failed too.
// Without those, the storage-sync poll loop would wait out its full timeout
// on a job that is already doomed.
func (s BlockJobStatus) IsTerminal() bool {
	switch s {
	case BlockJobStatusConcluded, BlockJobStatusNull,
		BlockJobStatusPending, BlockJobStatusAborting, BlockJobStatusUndefined:
		return true
	}
	return false
}

// BlockJobInfo represents a single entry returned by query-block-jobs.
// Device is the job identifier (the drive-mirror job-id when one was
// supplied, else the device name), matching QMP semantics.
type BlockJobInfo struct {
	Device string         `json:"device"`
	Len    int64          `json:"len"`
	Offset int64          `json:"offset"`
	Ready  bool           `json:"ready"`
	Status BlockJobStatus `json:"status"`
	Type   string         `json:"type"`
	Error  string         `json:"error,omitempty"`
}

// MigrateStatus represents the status of a migration.
type MigrateStatus string

const (
	MigrateStatusNone                MigrateStatus = "none"
	MigrateStatusSetup               MigrateStatus = "setup"
	MigrateStatusActive              MigrateStatus = "active"
	MigrateStatusPreSwitchover       MigrateStatus = "pre-switchover"
	MigrateStatusDeviceAndContention MigrateStatus = "device-and-contention"
	MigrateStatusPostSwitchover      MigrateStatus = "post-switchover"
	MigrateStatusPaused              MigrateStatus = "paused"
	MigrateStatusCancelling          MigrateStatus = "cancelling"
	MigrateStatusCompleted           MigrateStatus = "completed"
	MigrateStatusFailed              MigrateStatus = "failed"
	MigrateStatusCancelled           MigrateStatus = "cancelled"
)

// IsTerminal reports whether the migration reached a finished state:
// completed, failed, and cancelled never transition again. Every other
// status (the eight in-progress values, and any unknown/future spelling
// QEMU may add) is non-terminal, so pollers keep waiting on it.
func (s MigrateStatus) IsTerminal() bool {
	switch s {
	case MigrateStatusCompleted, MigrateStatusFailed, MigrateStatusCancelled:
		return true
	}
	return false
}

// MigrateInfo represents the response from query-migrate.
type MigrateInfo struct {
	Status    MigrateStatus `json:"status"`
	ErrorDesc string        `json:"error-desc,omitempty"`
	RAM       struct {
		Total       int64 `json:"total"`
		Transferred int64 `json:"transferred"`
		Remaining   int64 `json:"remaining"`
	} `json:"ram,omitempty"`
	Downtime  int64 `json:"downtime,omitempty"`
	SetupTime int64 `json:"setup-time,omitempty"`
	TotalTime int64 `json:"total-time,omitempty"`
}

// NBDServerStartArgs are the arguments to nbd-server-start.
type NBDServerStartArgs struct {
	Addr NBDServerAddr `json:"addr"`
}

// NBDServerAddr is the listen address for the NBD server.
type NBDServerAddr struct {
	Type string            `json:"type"`
	Data NBDServerAddrData `json:"data"`
}

// NBDServerAddrData carries the host and port for an inet NBD address.
type NBDServerAddrData struct {
	Host string `json:"host"`
	Port string `json:"port"`
}

// NBDServerAddArgs are the arguments to nbd-server-add.
type NBDServerAddArgs struct {
	Device   string `json:"device"`
	Writable bool   `json:"writable"`
}

// DriveMirrorSync is the drive-mirror sync mode.
type DriveMirrorSync string

const (
	DriveMirrorSyncFull DriveMirrorSync = "full"
	DriveMirrorSyncTop  DriveMirrorSync = "top"
	DriveMirrorSyncNone DriveMirrorSync = "none"
)

// DriveMirrorMode is the drive-mirror mode for the target backend.
type DriveMirrorMode string

const (
	DriveMirrorModeExisting      DriveMirrorMode = "existing"
	DriveMirrorModeAbsolutePaths DriveMirrorMode = "absolute-paths"
)

// DriveMirrorArgs are the arguments to drive-mirror.
type DriveMirrorArgs struct {
	Device string          `json:"device"`
	Target string          `json:"target"`
	Sync   DriveMirrorSync `json:"sync"`
	Mode   DriveMirrorMode `json:"mode"`
	JobID  string          `json:"job-id"`
}

// BlockJobCancelArgs are the arguments to block-job-cancel.
type BlockJobCancelArgs struct {
	Device string `json:"device"` // accepts either a device name or job-id
	Force  bool   `json:"force"`
}

// MigrateSetCapabilitiesArgs are the arguments to migrate-set-capabilities.
type MigrateSetCapabilitiesArgs struct {
	Capabilities []MigrationCapability `json:"capabilities"`
}

// MigrationCapability is one capability toggled by migrate-set-capabilities.
type MigrationCapability struct {
	Capability string `json:"capability"`
	State      bool   `json:"state"`
}

// MigrateSetParametersArgs are the arguments to migrate-set-parameters.
type MigrateSetParametersArgs struct {
	DowntimeLimit   int64 `json:"downtime-limit,omitempty"`
	MaxBandwidth    int64 `json:"max-bandwidth,omitempty"`
	MultifdChannels int64 `json:"multifd-channels,omitempty"`
}

// MigrateArgs are the arguments to migrate.
type MigrateArgs struct {
	URI string `json:"uri"`
}

// AnnounceSelfArgs are the arguments to announce-self.
type AnnounceSelfArgs struct {
	Initial int `json:"initial"` // Delay before first announcement (ms).
	Max     int `json:"max"`     // Maximum delay between announcements (ms).
	Rounds  int `json:"rounds"`  // Number of announcements to send.
	Step    int `json:"step"`    // Delay increase per round (ms).
}

// BlockdevAddArgs are the arguments to blockdev-add.
type BlockdevAddArgs struct {
	Driver   string           `json:"driver"`
	NodeName string           `json:"node-name"`
	File     BlockdevFileSpec `json:"file"`
}

// BlockdevFileSpec is the file backend a blockdev-add node is layered on.
type BlockdevFileSpec struct {
	Driver   string `json:"driver"`
	Filename string `json:"filename"`
}

// BlockdevInfo is one entry of query-blockdev. Only the fields hotplug's
// idempotency check needs are decoded: node-name identifies the block
// backend, and file is the backing image path it was created from.
type BlockdevInfo struct {
	NodeName string `json:"node-name"`
	File     string `json:"file,omitempty"`
}

// DeviceAddArgs are the arguments to device-add.
type DeviceAddArgs struct {
	Driver string `json:"driver"`
	Drive  string `json:"drive"`
	ID     string `json:"id"`
	Bus    string `json:"bus"`
	Addr   string `json:"addr"`
}

func (NBDServerStartArgs) qmpArgs()         {}
func (NBDServerAddArgs) qmpArgs()           {}
func (DriveMirrorArgs) qmpArgs()            {}
func (BlockJobCancelArgs) qmpArgs()         {}
func (MigrateSetCapabilitiesArgs) qmpArgs() {}
func (MigrateSetParametersArgs) qmpArgs()   {}
func (MigrateArgs) qmpArgs()                {}
func (AnnounceSelfArgs) qmpArgs()           {}
func (BlockdevAddArgs) qmpArgs()            {}
func (DeviceAddArgs) qmpArgs()              {}
