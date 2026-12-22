package types

import "time"

const (
	// SnapshotTimeout bounds one filesystem snapshot. Modal's Go SDK gives up
	// after 55 seconds unless told otherwise, which is not enough for a disk
	// with many gigabytes of model weights; giving up loses the setup that is
	// being saved, or leaves a sandbox running that was to be paused.
	SnapshotTimeout = 20 * time.Minute

	// PauseTimeout is the least time to allow for pausing a box, which for a
	// snapshot-backed box takes a snapshot and then terminates the sandbox.
	PauseTimeout = SnapshotTimeout + 5*time.Minute
)
