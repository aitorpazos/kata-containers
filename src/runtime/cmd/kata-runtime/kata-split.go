// Copyright (c) 2026 Telnyx
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/kata-containers/kata-containers/src/runtime/pkg/katautils"
	"github.com/kata-containers/kata-containers/src/runtime/virtcontainers/persist"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/urfave/cli"
	"golang.org/x/sys/unix"
)

const (
	splitAnnotationPrefix = "io.kata-containers.split."
	splitAnnotationFrom   = splitAnnotationPrefix + "from"
)

type splitStatus struct {
	FromID        string `json:"split-from"`
	COWRootfs     bool   `json:"cow-rootfs"`
	OverlayPath   string `json:"overlay-path,omitempty"`
	SharedNetwork bool   `json:"share-network,omitempty"`
	CreatedAt     string `json:"created"`
}

var kataSplitFlags = []cli.Flag{
	cli.StringFlag{Name: "from", Usage: "Parent sandbox ID"},
	cli.StringFlag{Name: "bundle, b", Usage: "Path to the OCI bundle (defaults to working directory)"},
	cli.BoolFlag{Name: "share-network", Usage: "Share parent network config"},
	cli.BoolFlag{Name: "criu", Usage: "Use hypervisor VM snapshot if supported (experimental)"},
}

var kataSplitCommand = cli.Command{
	Name:      "split",
	Usage:     "Create a COW child sandbox from a parent",
	ArgsUsage: "<container-id>",
	Flags:     kataSplitFlags,
	Action:    kataSplitAction,
}

func kataSplitAction(c *cli.Context) error {
	if c.NArg() != 1 {
		return fmt.Errorf("exactly one argument (container-id) required")
	}
	childID := c.Args().Get(0)
	if err := katautils.VerifyContainerID(childID); err != nil {
		return err
	}
	fromID := c.String("from")
	if fromID == "" {
		return fmt.Errorf("--from must specify parent sandbox ID")
	}

	bundlePath := c.String("bundle")
	if bundlePath == "" {
		bundlePath, _ = os.Getwd()
	}
	configPath := filepath.Join(bundlePath, "config.json")
	if _, err := os.Stat(configPath); err != nil {
		return fmt.Errorf("bundle path %q does not contain config.json", bundlePath)
	}

	store, err := persist.GetDriver()
	if err != nil {
		return fmt.Errorf("failed to get persist driver: %w", err)
	}
	parentState, parentContainers, err := store.FromDisk(fromID)
	if err != nil {
		return fmt.Errorf("failed to find parent sandbox %q: %w", fromID, err)
	}
	if len(parentContainers) == 0 {
		return fmt.Errorf("parent sandbox %q has no containers", fromID)
	}
	parentContainer := parentContainers[parentState.SandboxContainer]
	parentRootfs := filepath.Join(parentContainer.BundlePath, "rootfs")

	childOverlay, err := mountChildOverlay(parentRootfs, childID, bundlePath)
	if err != nil {
		return fmt.Errorf("overlayfs mount failed: %w", err)
	}

	spec, err := parseSpec(bundlePath)
	if err != nil {
		return fmt.Errorf("failed to parse OCI spec: %w", err)
	}
	spec.Root.Path = childOverlay
	if spec.Annotations == nil {
		spec.Annotations = map[string]string{}
	}
	spec.Annotations[splitAnnotationFrom] = fromID

	if err := writeSpec(spec, configPath); err != nil {
		return fmt.Errorf("failed to write child spec: %w", err)
	}

	createArgs := []string{"create", "-b", bundlePath, childID}
	cmd := exec.Command(os.Args[0], createArgs...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		_ = cleanupOverlay(childOverlay)
		return fmt.Errorf("kata-runtime create failed: %w", err)
	}

	status := splitStatus{
		FromID:        fromID,
		COWRootfs:     true,
		OverlayPath:   childOverlay,
		SharedNetwork: c.Bool("share-network"),
		CreatedAt:     time.Now().UTC().Format(time.RFC3339),
	}
	if err := writeSplitStatus(childID, status); err != nil {
		kataLog.WithError(err).Warn("failed to write split status")
	}

	fmt.Fprintf(defaultOutputFile, "Created child sandbox %s from parent %s\n", childID, fromID)
	fmt.Fprintf(defaultOutputFile, "  overlay rootfs: %s\n", childOverlay)
	return nil
}

func mountChildOverlay(parentRootfs, childID, bundlePath string) (string, error) {
	overlayDir := filepath.Join(bundlePath, ".split-overlay-"+childID)
	upperDir := filepath.Join(overlayDir, "upper")
	workDir := filepath.Join(overlayDir, "work")
	mergedDir := filepath.Join(overlayDir, "merged")
	for _, d := range []string{upperDir, workDir, mergedDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			return "", err
		}
	}
	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", parentRootfs, upperDir, workDir)
	if err := unix.Mount("overlay", mergedDir, "overlay", 0, opts); err != nil {
		_ = os.RemoveAll(overlayDir)
		return "", fmt.Errorf("mount overlay failed: %w", err)
	}
	return mergedDir, nil
}

func cleanupOverlay(mergedDir string) error {
	_ = unix.Unmount(mergedDir, 0)
	return os.RemoveAll(filepath.Dir(mergedDir))
}

func parseSpec(bundlePath string) (*specs.Spec, error) {
	configPath := filepath.Join(bundlePath, "config.json")
	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil, err
	}
	var spec specs.Spec
	if err := json.Unmarshal(data, &spec); err != nil {
		return nil, err
	}
	return &spec, nil
}

func writeSpec(spec *specs.Spec, path string) error {
	data, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0640)
}

func writeSplitStatus(sandboxID string, status splitStatus) error {
	store, err := persist.GetDriver()
	if err != nil {
		return err
	}
	p := filepath.Join(store.RunStoragePath(), sandboxID, "split-status.json")
	if err := os.MkdirAll(filepath.Dir(p), 0750); err != nil {
		return err
	}
	data, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, data, 0644)
}
