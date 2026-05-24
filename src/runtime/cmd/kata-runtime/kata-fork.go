// Copyright (c) 2026 Telnyx
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"
	"os/exec"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/urfave/cli"
)

var kataForkFlags = []cli.Flag{
	cli.StringFlag{Name: "from", Usage: "Parent sandbox ID"},
	cli.IntFlag{Name: "count", Usage: "Number of children to create", Value: 1},
	cli.IntFlag{Name: "ttl", Usage: "Auto-delete children after N seconds (0 disables)", Value: 0},
	cli.StringFlag{Name: "bundle, b", Usage: "Path to the OCI bundle"},
	cli.BoolFlag{Name: "share-network", Usage: "Forward to split"},
	cli.BoolFlag{Name: "criu", Usage: "Forward to split"},
}

var kataForkCommand = cli.Command{
	Name:      "fork",
	Usage:     "Batch-create COW child sandboxes from a parent",
	ArgsUsage: "<prefix>",
	Flags:     kataForkFlags,
	Action:    kataForkAction,
}

func kataForkAction(c *cli.Context) error {
	if c.NArg() != 1 {
		return fmt.Errorf("exactly one argument (prefix) required")
	}
	prefix := c.Args().Get(0)
	fromID := c.String("from")
	count := c.Int("count")
	ttl := c.Int("ttl")

	if fromID == "" {
		return fmt.Errorf("--from must specify parent sandbox ID")
	}
	if count <= 0 {
		return fmt.Errorf("--count must be >= 1")
	}

	argv0 := os.Args[0]
	if argv0 == "" {
		argv0 = "kata-runtime"
	}
	bundleFlag := c.String("bundle")

	var succeeded, failed int
	for i := 0; i < count; i++ {
		childName := fmt.Sprintf("%s%d", prefix, i)
		args := []string{"split", "--from", fromID, childName}
		if bundleFlag != "" {
			args = append(args, "--bundle", bundleFlag)
		}
		if c.Bool("share-network") {
			args = append(args, "--share-network")
		}
		if c.Bool("criu") {
			args = append(args, "--criu")
		}

		kataLog.WithField("child", childName).Debug("forking child sandbox")
		cmd := exec.Command(argv0, args...)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			kataLog.WithError(err).WithField("child", childName).Error("fork child failed")
			failed++
			continue
		}
		succeeded++
		if ttl > 0 {
			go spawnKataTTLWatcher(argv0, childName, ttl)
		}
	}

	fmt.Fprintf(defaultOutputFile, "forked %d/%d children from `%s` (prefix `%s`)\n", succeeded, count, fromID, prefix)
	if failed > 0 {
		return fmt.Errorf("%d children failed to fork", failed)
	}
	return nil
}

func spawnKataTTLWatcher(argv0, containerID string, ttl int) {
	kataLog.WithFields(logrus.Fields{"child": containerID, "ttl": ttl}).Debug("TTL watcher started")
	time.Sleep(time.Duration(ttl) * time.Second)
	cmd := exec.Command(argv0, "delete", "-f", containerID)
	if err := cmd.Run(); err != nil {
		kataLog.WithError(err).WithField("child", containerID).Warn("TTL delete failed")
	} else {
		kataLog.WithField("child", containerID).Debug("TTL delete completed")
	}
}
