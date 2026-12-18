//go:build !clients
// +build !clients

// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"context"
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

func init() {
	pullDataCloneCmd.Flags().String("url", "", "the data repository")
	pullDataCloneCmd.Flags().String("commit", "", "the commit the -pull repository links")
	pullDataCloneCmd.Flags().String("dir", "", "the new directory of the data")
	rootCmd.AddCommand(pullDataCloneCmd)
}

// pullDataCloneCmd clones a plugin data repository for the replication-manager that started it
// (server_pull_data.go), in this process: go-git's memory and CPU stay out of the monitor's, and the
// parent kills it at its timeout. Never run by hand.
var pullDataCloneCmd = &cobra.Command{
	Use:    pullDataCloneCommand,
	Short:  "Clone a plugin data repository for its replication-manager (internal)",
	Hidden: true,
	Run: func(cmd *cobra.Command, args []string) {
		url, _ := cmd.Flags().GetString("url")
		commit, _ := cmd.Flags().GetString("commit")
		dir, _ := cmd.Flags().GetString("dir")
		if url == "" || dir == "" {
			fmt.Fprintln(os.Stderr, errPullDataCommand)
			os.Exit(2)
		}
		ctx, cancel := context.WithTimeout(context.Background(), pullDataTimeout)
		defer cancel()
		if err := cloneDataShallow(ctx, url, commit, dir); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	},
}
