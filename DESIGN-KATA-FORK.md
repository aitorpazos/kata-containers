# Kata Container Split/Fork — Correct Implementation Design

**Status:** Design document only — code requires functional testing on bare metal or nested-virt hardware.

---

## Current Implementation: Wrong

Our current `kata-split.go` and `kata-fork.go` call `kata-runtime create` which boots a **brand new micro-VM from scratch**. This is not container split — it's just a slow create. The overlayfs is mounted on the **host**, invisible to the guest VM. No memory is shared.

---

## Correct Approach: Firecracker Snapshots

Firecracker has a mature, fast snapshot/restore API (sub-100ms). The v1.11+ API is:

```
PAUSE  →  SNAPSHOT_CREATE  →  RESUME
      ↓
   (copy snapshot files)
      ↓
FRESH FC PROCESS → LOAD_SNAPSHOT → CONFIGURE_VSOCK → RESUME
```

**Latency:** Full snapshot save ~5ms, load ~80-150ms → child ready in ~100ms.

### Key facts from Firecracker docs

| Fact | Implication |
|------|-------------|
| VM must be **paused** before snapshot | `PauseVm` action |
| Snapshot = VM state file + memory file | Two files on disk |
| Restore accepts **logger + metrics only** pre-load | No vsock/net config before `LoadSnapshot` |
| VSOCK **not** in snapshot | Must re-configure with new CID after restore |
| Only **one** running VM per snapshot origin | Each child needs its own FC binary + socket |
| `ResumeVm` starts the restored VM | CPU begins executing from frozen state |

**Reference:** `https://github.com/firecracker-microvm/firecracker/blob/main/docs/snapshotting/snapshot-support.md`

---

## Kata Architecture Changes Required

### 1. Extend `Hypervisor` interface

```go
// virtcontainers/hypervisor.go — add to interface
ForkVM(ctx context.Context, newID string, snapshotDir string) error
LoadVMState(ctx context.Context, snapshotDir string) error
```

Firecracker implements this; QEMU/CLH return `errors.New("not supported")`.

### 2. Firecracker driver (`virtcontainers/fc.go`)

Wire up stubs that currently return `nil`:

```go
// Current
func (fc *firecracker) PauseVM(ctx context.Context) error { return nil }  // STUB
func (fc *firecracker) SaveVM() error                    { return nil }  // STUB
func (fc *firecracker) ResumeVM(ctx context.Context) error { return nil } // STUB
```

Change to real API calls (see `fc_snapshot.go` below).

### 3. Sandbox-level `Split()` method

Add to `virtcontainers/sandbox.go`:

```go
// Split creates a COW child sandbox from a running parent.
// Only supported with Firecracker hypervisor.
func (s *Sandbox) Split(ctx context.Context, childID string) (*Sandbox, error) {
    if s.hypervisor.HypervisorType() != FirecrackerHypervisor {
        return nil, errors.New("split only supported with firecracker")
    }

    // 1. Pause parent VM
    if err := s.hypervisor.PauseVM(ctx); err != nil {
        return nil, fmt.Errorf("pause parent: %w", err)
    }

    // 2. Save snapshot
    if err := s.hypervisor.SaveVM(); err != nil {
        s.hypervisor.ResumeVM(ctx) // best-effort resume
        return nil, fmt.Errorf("save snapshot: %w", err)
    }

    // 3. Resume parent immediately (don't block)
    go s.hypervisor.ResumeVM(ctx)

    // 4. Build child config
    childConfig := s.config.clone()
    childConfig.ID = childID
    childConfig.VSockCID = allocateVSockCID() // NEW vsock CID

    // 5. Create child sandbox (no VM boot yet)
    childSandbox, err := createSandbox(ctx, childConfig, nil)
    if err != nil {
        return nil, err
    }

    // 6. Child hypervisor loads snapshot instead of CreateVM
    if forker, ok := childSandbox.hypervisor.(interface{ LoadVMState(ctx context.Context, dir string) error }); ok {
        // point to parent's snapshot copy
        snapshotDir := filepath.Join(s.id, "snapshots")
        if err := forker.LoadVMState(ctx, snapshotDir); err != nil {
            return nil, fmt.Errorf("load snapshot: %w", err)
        }
    }

    // 7. Re-configure vsock with new CID (not in snapshot)
    // This is done by Kata agent reconnection

    // 8. Start child VM (ResumeVm)
    if err := childSandbox.start(ctx); err != nil {
        return nil, fmt.Errorf("start child: %w", err)
    }

    // 9. Re-handshake with Kata agent — child has same kernel+initrd state
    //    The agent thinks it's the parent. Tell it to re-initialize:
    //    - new container ID
    //    - new exec IDs
    //    - new network namespace info via agent UpdateInterface

    return childSandbox, nil
}
```

### 4. Agent re-handshake

After snapshot restore, the guest kernel resumes with the **parent's** Kata agent state:
- Same grpc channel (but vsock CID changed)
- Same container list
- Same network config

Child must:
```
1. gRPC re-connect via new vsock CID
2. Call agent.UpdateInterface() with new MAC/IP
3. Call agent.DestroySandbox()  ← clears parent's container state
4. Call agent.CreateSandbox()   ← fresh child sandbox
5. Resume normal container create flow
```

This is the **critical** step. Without it, the child agent thinks it's still the parent.

### 5. Network handling

Firecracker sets up a TAP device on the host bridge. After snapshot restore:

- Child VM has **same network state** in guest (eth0 config from parent)
- But host TAP is a **new** interface

**Option A — Bridge mode (recommended):**
- Parent and child share a Linux bridge on host
- Each has its own TAP + unique MAC
- Guest MAC address is configured separately post-restore

**Option B — NAT / separate subnet:**
- Child gets new TAP on different bridge
- Routing handles traffic

Kata's FC driver already creates TAP + sets MAC via API. After snapshot restore, the guest has the old MAC. We need to either:
1. Not include MAC in snapshot (it's not — MAC is host-side config)
2. Re-configure guest MAC via `agent.UpdateInterface`
3. Or let the guest keep its original MAC and isolate at bridge level with ebtables

Best: **Reconfigure guest MAC after restore** so child appears as new DHCP client.

---

## Files to Modify

| File | Action | Lines |
|------|--------|-------|
| `virtcontainers/hypervisor.go` | Add `ForkVM`/`LoadVMState` to interface | ~2 |
| `virtcontainers/fc.go` | Wire real `PauseVM`/`SaveVM`/`ResumeVM` | ~15 |
| `virtcontainers/fc_snapshot.go` | **NEW** — snapshot orchestration | +250 |
| `virtcontainers/sandbox.go` | Add `Split()` method | +80 |
| `virtcontainers/kata_agent.go` | Add `ResetSandbox` re-init flow | +40 |
| `virtcontainers/clh.go` | Return "not supported" for new methods | ~3 |
| `virtcontainers/qemu.go` | Return "not supported" for new methods | ~3 |
| `pkg/katautils/config.go` | Add `enable_split` config flag | ~5 |
| `cmd/kata-runtime/kata-split.go` | Replace with `sandbox.Split()` call | rewrite |
| `cmd/kata-runtime/kata-fork.go` | Replace with loop of `sandbox.Split()` | rewrite |

---

## Proposed `fc_snapshot.go`

```go
//go:build linux
package virtcontainers

import (
    "context"
    "fmt"
    "os"
    "path/filepath"
    "time"

    "github.com/go-openapi/strfmt"
    fcClient "github.com/kata-containers/kata-containers/src/runtime/virtcontainers/pkg/firecracker/client"
    "github.com/kata-containers/kata-containers/src/runtime/virtcontainers/pkg/firecracker/client/models"
    "github.com/kata-containers/kata-containers/src/runtime/virtcontainers/pkg/firecracker/client/operations"
    "github.com/kata-containers/kata-containers/src/runtime/virtcontainers/types"
    "github.com/sirupsen/logrus"
    "golang.org/x/sys/unix"
)

func (fc *firecracker) realPauseVM(ctx context.Context) error {
    action := models.InstanceActionInfo{ActionType: stringPtr("PauseVm")}
    params := operations.NewPutVMInstanceActionParams().WithBody(&action)
    _, err := fc.client(ctx).Operations.PutVMInstanceAction(params)
    return err
}

func (fc *firecracker) realResumeVM(ctx context.Context) error {
    action := models.InstanceActionInfo{ActionType: stringPtr("ResumeVm")}
    params := operations.NewPutVMInstanceActionParams().WithBody(&action)
    _, err := fc.client(ctx).Operations.PutVMInstanceAction(params)
    return err
}

func (fc *firecracker) realSaveVM(ctx context.Context) error {
    snapDir := filepath.Join(fc.vmPath, "snapshots")
    os.MkdirAll(snapDir, 0750)

    snapPath := filepath.Join(snapDir, "vmstate.snap")
    memPath := filepath.Join(snapDir, "memory.snap")

    params := models.SnapshotCreateParams{
        SnapshotPath: &snapPath,
        MemFilePath:  &memPath,
        SnapshotType: "Full",
    }
    _, err := fc.client(ctx).Operations.CreateSnapshot(
        operations.NewCreateSnapshotParams().WithBody(&params),
    )
    if err != nil {
        return fmt.Errorf("CreateSnapshot: %w", err)
    }
    fc.Logger().WithFields(logrus.Fields{
        "vmstate": snapPath, "memory": memPath,
    }).Info("FC snapshot saved")
    return nil
}

// LoadVMState restores from snapshot into a fresh FC process.
// Must be called BEFORE CreateVM configures any resources.
func (fc *firecracker) LoadVMState(ctx context.Context, snapDir string) error {
    snapPath := filepath.Join(snapDir, "vmstate.snap")
    memPath := filepath.Join(snapDir, "memory.snap")
    for _, p := range []string{snapPath, memPath} {
        if _, err := os.Stat(p); err != nil {
            return fmt.Errorf("snapshot file missing %s: %w", p, err)
        }
    }

    // Firecracker requires logger/metrics before LoadSnapshot
    // Kata's CreateVM flow will set these up first, then call LoadVMState
    params := models.SnapshotLoadParams{
        SnapshotPath: &snapPath,
        MemFilePath:  &memPath,
    }
    _, err := fc.client(ctx).Operations.LoadSnapshot(
        operations.NewLoadSnapshotParams().WithBody(&params),
    )
    if err != nil {
        return fmt.Errorf("LoadSnapshot: %w", err)
    }
    fc.state = types.StateReady // VM loaded but not resumed
    fc.Logger().Info("FC snapshot loaded")
    return nil
}

// ForkVM creates a snapshot of this VM and copies files for a child.
func (fc *firecracker) ForkVM(ctx context.Context, childID string, childPath string) error {
    if err := fc.realPauseVM(ctx); err != nil {
        return err
    }
    defer fc.realResumeVM(ctx)

    if err := fc.realSaveVM(ctx); err != nil {
        return err
    }

    parentSnapDir := filepath.Join(fc.vmPath, "snapshots")
    childSnapDir := filepath.Join(childPath, childID, "snapshots")
    os.MkdirAll(childSnapDir, 0750)

    for _, f := range []string{"vmstate.snap", "memory.snap"} {
        src := filepath.Join(parentSnapDir, f)
        dst := filepath.Join(childSnapDir, f)
        if err := fastCopy(src, dst); err != nil {
            return fmt.Errorf("copy %s: %w", f, err)
        }
    }
    return nil
}

func fastCopy(src, dst string) error {
    in, err := os.Open(src)
    if err != nil { return err }
    defer in.Close()
    st, _ := in.Stat()
    out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, st.Mode())
    if err != nil { return err }
    defer out.Close()

    written := int64(0)
    for written < st.Size() {
        n, err := unix.Sendfile(int(out.Fd()), int(in.Fd()), nil, int(st.Size()-written))
        if err != nil {
            if err == unix.EAGAIN { continue }
            in.Seek(0, 0)
            _, err = out.ReadFrom(in)
            return err
        }
        written += int64(n)
    }
    return nil
}

func stringPtr(s string) *string { return &s }
```

---

## Testing Requirements

| Requirement | Detail |
|-------------|--------|
| **CPU** | Intel with VT-x + EPT (or AMD-V + RVI) |
| **Nested virt** | Required if running Kata inside a VM; bare metal preferred |
| **FC binary** | `firecracker` v1.11+ + `jailer` |
| **Guest image** | Kata initrd + kernel (~300MB) |
| **Kata config** | `configuration-fc.toml` with FC hypervisor |
| **Ephemeral storage** | Fast local NVMe / tmpfs for snapshot files (multi-GB writes) |

### Bench target

| Metric | Target | Notes |
|--------|--------|-------|
| Parent pause+save | ~5ms | Full snapshot |
| Snapshot copy (1GB mem) | ~100ms | `sendfile` from page cache |
| Child load+resume | ~100ms | Firecracker restore |
| **Total per child** | **~200ms** | vs. 3-5s for fresh FC boot |
| **Fork 10 batch** | **~1s** | Parallel copy + sequential load |

---

## Comparison: crun vs. Kata split

| | crun | Kata (FC snapshot) |
|--|------|-------------------|
| **Scope** | Host process | Micro-VM |
| **Isolates** | Namespace + cgroups | HW virtualized boundary |
| **Memory COW** | Kernel `clone(CLONE_VM)` + `CLONE_UNTRACED` | Guest page tables copied. Host KSM optional. |
| **Storage COW** | Host overlayfs | virtiofs + host overlayfs (guest-visible) |
| **Latency** | ~4ms | ~200ms |
| **Network** | Shared netns option | TAP + bridge (new MAC) |
| **Use case** | CI jobs, agent sandboxes | Untrusted workloads needing full VM boundary |

Kata split is **fundamentally different** from crun split — higher latency (~50×), full VM isolation, but NOT as fast as crun. For FastVM parity (70ms), you need a lighter VM solution or snapshot COW memory at the hypervisor level.

---

## Alternative: Dragonball + COW Memory

If 200ms is too slow, consider:
- **Dragonball** (Kata's Rust VMM built on rust-vmm/dbs-address-space)
- **Cloud-Hypervisor** with `memory-manager` in shared mode (virtio-mem)
- **DAMON** (kernel 5.x+ data access monitoring) for proactive memory dedupe

These could achieve <100ms fork with true host page sharing. But they require VMM modifications beyond Kata's current API.

---

## Recommendation

1. **Merge crun + Podman split first** (both working, 4ms)
2. **Close Kata PR** with this design doc linked
3. **Create tracking issue** `containers/kata-containers#XXXX` for proper FC snapshot split
4. **Contribute incrementally:**
   - Step 1: Wire FC `PauseVM`/`SaveVM`/`ResumeVM` (non-breaking)
   - Step 2: Add `ForkVM` to FC driver
   - Step 3: Add `Sandbox.Split()` + agent re-handshake
   - Step 4: Update CLI commands
5. **Benchmark** on bare-metal with nested-virt or dedicated test hardware
