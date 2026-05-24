// Copyright (c) 2026 Telnyx
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package virtcontainers

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-openapi/strfmt"
	"github.com/kata-containers/kata-containers/src/runtime/virtcontainers/pkg/firecracker/client/models"
	"github.com/kata-containers/kata-containers/src/runtime/virtcontainers/pkg/firecracker/client/operations"
	"github.com/sirupsen/logrus"
)

// fcSnapshotPath returns the filesystem path for a Firecracker snapshot
func (fc *firecracker) fcSnapshotPath(name string) string {
	return filepath.Join(fc.vmPath, "snapshots", name)
}

// realPauseVM pauses the Firecracker VM via the API.
// This is required before creating a snapshot.
func (fc *firecracker) realPauseVM(ctx context.Context) error {
	span, _ := katatrace.Trace(ctx, fc.Logger(), "realPauseVM", fcTracingTags, map[string]string{"sandbox_id": fc.id})
	defer span.End()

	if fc.fcConfig == nil || fc.fcConfig.VmmConfig == nil {
		return fmt.Errorf("firecracker VM not configured")
	}

	// Firecracker API: PUT /actions with action=PauseVm
	action := models.InstanceActionInfo{
		ActionType: stringPointer("PauseVm"),
	}
	params := operations.NewPutVMInstanceActionParams().
		WithBody(&action)

	_, err := fc.client().Operations.PutVMInstanceAction(params)
	if err != nil {
		return fmt.Errorf("firecracker PauseVm failed: %w", err)
	}

	fc.Logger().Info("Firecracker VM paused for snapshot")
	return nil
}

// realResumeVM resumes a paused Firecracker VM via the API.
func (fc *firecracker) realResumeVM(ctx context.Context) error {
	span, _ := katatrace.Trace(ctx, fc.Logger(), "realResumeVM", fcTracingTags, map[string]string{"sandbox_id": fc.id})
	defer span.End()

	action := models.InstanceActionInfo{
		ActionType: stringPointer("ResumeVm"),
	}
	params := operations.NewPutVMInstanceActionParams().
		WithBody(&action)

	_, err := fc.client().Operations.PutVMInstanceAction(params)
	if err != nil {
		return fmt.Errorf("firecracker ResumeVm failed: %w", err)
	}

	fc.Logger().Info("Firecracker VM resumed")
	return nil
}

// realSaveVM creates a Firecracker snapshot of the running VM.
// The VM MUST be paused before calling this.
func (fc *firecracker) realSaveVM(ctx context.Context) error {
	span, _ := katatrace.Trace(ctx, fc.Logger(), "realSaveVM", fcTracingTags, map[string]string{"sandbox_id": fc.id})
	defer span.End()

	snapshotDir := fc.fcSnapshotPath("")
	if err := os.MkdirAll(filepath.Dir(snapshotDir), 0750); err != nil {
		return fmt.Errorf("failed to create snapshot dir: %w", err)
	}

	snapPath := fc.fcSnapshotPath("vmstate.snap")
	memPath := fc.fcSnapshotPath("memory.snap")

	params := models.SnapshotCreateParams{
		SnapshotPath: &snapPath,
		MemFilePath:  &memPath,
		SnapshotType: "Full", // "Full" or "Diff"
	}

	createParams := operations.NewCreateSnapshotParams().
		WithBody(&params)

	_, err := fc.client().Operations.CreateSnapshot(createParams)
	if err != nil {
		return fmt.Errorf("firecracker CreateSnapshot failed: %w", err)
	}

	fc.Logger().WithFields(logrus.Fields{
		"snapshot": snapPath,
		"memory":   memPath,
	}).Info("Firecracker snapshot created")

	return nil
}

// realLoadVM loads a Firecracker snapshot into a fresh VM.
// This must be called BEFORE any other VM resource is configured.
func (fc *firecracker) realLoadVM(ctx context.Context) error {
	span, _ := katatrace.Trace(ctx, fc.Logger(), "realLoadVM", fcTracingTags, map[string]string{"sandbox_id": fc.id})
	defer span.End()

	snapPath := fc.fcSnapshotPath("vmstate.snap")
	memPath := fc.fcSnapshotPath("memory.snap")

	// Verify snapshot files exist
	for _, p := range []string{snapPath, memPath} {
		if _, err := os.Stat(p); err != nil {
			return fmt.Errorf("snapshot file missing %s: %w", p, err)
		}
	}

	params := models.SnapshotLoadParams{
		SnapshotPath: &snapPath,
		MemFilePath:  &memPath,
		// EnableDiffSnapshots: false, // set true if using Diff snapshots
	}

	loadParams := operations.NewLoadSnapshotParams().
		WithBody(&params)

	_, err := fc.client().Operations.LoadSnapshot(loadParams)
	if err != nil {
		return fmt.Errorf("firecracker LoadSnapshot failed: %w", err)
	}

	fc.Logger().WithFields(logrus.Fields{
		"snapshot": snapPath,
		"memory":   memPath,
	}).Info("Firecracker snapshot loaded into fresh VM")

	return nil
}

// ForkVM creates a new Firecracker microVM from a snapshot of this VM.
// It is the Kata hypervisor-level equivalent of container split.
func (fc *firecracker) ForkVM(ctx context.Context, newID string, sandboxPath string) error {
	span, _ := katatrace.Trace(ctx, fc.Logger(), "ForkVM", fcTracingTags, map[string]string{
		"parent_id": fc.id,
		"child_id":  newID,
		"sandbox":   sandboxPath,
	})
	defer span.End()

	// 1. Ensure parent is running
	if fc.state != types.Running {
		return fmt.Errorf("parent VM %s is not running (state=%s)", fc.id, fc.state)
	}

	// 2. Pause parent
	if err := fc.realPauseVM(ctx); err != nil {
		return fmt.Errorf("pause parent VM: %w", err)
	}
	defer fc.realResumeVM(ctx) // resume even if fork fails

	// 3. Create full snapshot
	if err := fc.realSaveVM(ctx); err != nil {
		return fmt.Errorf("save parent snapshot: %w", err)
	}

	// 4. Copy snapshot files to child path
	childSnapshotDir := filepath.Join(sandboxPath, newID, "snapshots")
	if err := os.MkdirAll(childSnapshotDir, 0750); err != nil {
		return fmt.Errorf("create child snapshot dir: %w", err)
	}

	parentSnap := fc.fcSnapshotPath("vmstate.snap")
	parentMem := fc.fcSnapshotPath("memory.snap")
	childSnap := filepath.Join(childSnapshotDir, "vmstate.snap")
	childMem := filepath.Join(childSnapshotDir, "memory.snap")

	if err := copyFile(parentSnap, childSnap); err != nil {
		return fmt.Errorf("copy snapshot: %w", err)
	}
	if err := copyFile(parentMem, childMem); err != nil {
		return fmt.Errorf("copy memory snapshot: %w", err)
	}

	// 5. Child will load this snapshot on its own StartVM flow (via LoadVMState)
	return nil
}

// LoadVMState is called by the child FC instance to restore from snapshot.
// It must be invoked before CreateVM configures any resources.
func (fc *firecracker) LoadVMState(ctx context.Context, snapshotDir string) error {
	fc.vmPath = snapshotDir // point to child's snapshot dir
	return fc.realLoadVM(ctx)
}

// --- helpers ---

func stringPointer(s string) *string {
	return &s
}

// copyFile copies a file using Linux sendfile for efficiency with large snapshots.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	st, err := in.Stat()
	if err != nil {
		return err
	}

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, st.Mode())
	if err != nil {
		return err
	}
	defer out.Close()

	// Use sendfile if available (zero-copy for page cache)
	srcFD := int(in.Fd())
	dstFD := int(out.Fd())

	// Try Linux sendfile
	var written int64
	for written < st.Size() {
		n, err := unix.Sendfile(dstFD, srcFD, nil, int(st.Size()-written))
		if err != nil {
			if err == unix.EAGAIN || err == unix.EINTR {
				continue
			}
			// Fallback to regular copy
			in.Seek(0, 0)
			_, err = out.ReadFrom(in)
			return err
		}
		written += int64(n)
	}

	return nil
}
