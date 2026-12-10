// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package server

import (
	"fmt"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/selfexec"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

var (
	memprofile string
	cpuprofile string
	// Version is the semantic version number, e.g. 1.0.1
	Version string
	// installProfile gives this process the defaults of the flavour it replaces (one build,
	// #2444): resolved from the environment or the program name before any flag is
	// registered. The four With* below are derived from it; a -X on them is not honoured.
	installProfile = resolveProcessInstallProfile()
	// WithProvisioning: the provisioning keys get their defaults (else their zero value).
	WithProvisioning = onOff(installProfile.Provisioning())
	// WithOpenSVC: the OpenSVC keys get their defaults and prov-orchestrator defaults to opensvc.
	WithOpenSVC = onOff(installProfile.OpenSVC())
	// WithTarball: default directories under /usr/local/replication-manager.
	WithTarball = tarballOnOff(installProfile)
	// WithEmbed: default directories under the user's home, share read from the embedded copy.
	WithEmbed = embedOnOff(installProfile)
	// WithArbitration is set at run time by the arbitrator program.
	WithArbitration string = "OFF"
	// FullVersion is the semantic version number + git commit hash
	FullVersion string
	// ReleaseLine is the release line this source belongs to (4.0 on release/4.0.1, its
	// develop successor): the back office delivers the plugin set of this line, whatever the
	// version string says (a build before the line's first tag describes itself as the previous
	// line's v3.1.52-N). Set here per branch; make overrides it from PLUGIN_RELEASE_LINE.
	ReleaseLine string = "4.0"
	// Build is the build date of replication-manager
	Build  string
	GoOS   string = "linux"
	GoArch string = "amd64"
	conf   config.Config
)

var rootCmd = &cobra.Command{
	Use:   "replication-manager",
	Short: "Replication Manager tool for MariaDB and MySQL",
	// Copyright 2017-2021 SIGNAL18 CLOUD SAS
	Long: `replication-manager allows users to monitor interactively MariaDB 10.x and MySQL GTID replication health
and trigger slave to master promotion (aka switchover), or elect a new master in case of failure (aka failover).`,
	Run: func(cmd *cobra.Command, args []string) {
		cmd.Usage()
	},
}

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print the replication manager version number",
	Long:  `All software has versions. This is ours`,
	Run: func(cmd *cobra.Command, args []string) {
		fmt.Println("Replication Manager " + Version + " for MariaDB 10.x and MySQL 5.7 Series")
		fmt.Println("Full Version: ", FullVersion)
		fmt.Println("Build Time: ", Build)
		fmt.Printf("Install profile: %s (%s), layout: %s (%s)\n", installProfile.Profile, installProfile.ProfileSource, installProfile.Layout, installProfile.LayoutSource)
	},
}

func init() {

	conf.GoArch = GoArch
	conf.GoOS = GoOS
	conf.Version = Version
	conf.FullVersion = FullVersion
	conf.WithTarball = WithTarball
	conf.WithEmbed = WithEmbed
	conf.InstallProfile = installProfile.Profile
	conf.InstallLayout = installProfile.Layout
	// A re-executed child (backups folder mount server, /etc writer) runs from
	// /proc/self/exe, not the flavour symlink: hand it this process's profile.
	selfexec.ProfileEnv = []string{EnvInstallProfile + "=" + installProfile.Profile, EnvInstallLayout + "=" + installProfile.Layout}
	rootCmd.PersistentFlags().StringVar(&conf.ConfigFile, "config", "", "Configuration file (default is config.toml)")
	rootCmd.PersistentFlags().StringVar(&cfgGroup, "cluster", "", "Configuration group (default is none)")
	rootCmd.Flags().StringVar(&conf.KeyPath, "keypath", "/etc/replication-manager/.replication-manager.key", "Encryption key file path")
	rootCmd.PersistentFlags().BoolVar(&conf.Verbose, "verbose", false, "Print detailed execution info")
	rootCmd.PersistentFlags().StringVar(&memprofile, "memprofile", "", "Write a memory profile to this file readable by pprof")
	rootCmd.PersistentFlags().StringVar(&cpuprofile, "cpuprofile", "", "Write a cpu profile to this file readable by pprof")

	//configMergeCmd.PersistentFlags().StringVar(&cfgGroup, "cluster", "", "Cluster name (default is none)")
	//configMergeCmd.PersistentFlags().StringVar(&conf.ConfigFile, "config", "", "Configuration file (default is config.toml)")
	//rootCmd.PersistentFlags().StringVar(&conf.WorkingDir, "monitoring-datadir", "", "Configuration file (default is config.toml)")

	rootCmd.AddCommand(versionCmd)
	//rootCmd.AddCommand(configMergeCmd)

}

func Execute() error {
	if err := rootCmd.Execute(); err != nil {
		return err
	}
	return nil
}

func initLogFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&conf.LogFile, "log-file", "", "Write output messages to log file")
	cmd.Flags().BoolVar(&conf.LogSyslog, "log-syslog", false, "Enable logging to syslog")
	cmd.Flags().IntVar(&conf.LogRotateMaxSize, "log-rotate-max-size", 5, "Log rotate max size")
	cmd.Flags().IntVar(&conf.LogRotateMaxBackup, "log-rotate-max-backup", 7, "Log rotate max backup")
	cmd.Flags().IntVar(&conf.LogRotateMaxAge, "log-rotate-max-age", 7, "Log rotate max age")
	cmd.Flags().BoolVar(&conf.LogHistoryEnable, "log-history-enable", true, "Enable the on-disk log history API (browsing rotated log files beyond the in-memory ring buffer)")
	cmd.Flags().IntVar(&conf.LogHistoryMaxScanBytes, "log-history-max-scan-bytes", 52428800, "Max bytes read across all log files per history request (bounded scan, never 0/unbounded)")
	cmd.Flags().IntVar(&conf.LogHistoryMaxLines, "log-history-max-lines", 5000, "Max log lines returned per history request, regardless of the client-requested limit")
	cmd.Flags().IntVar(&conf.LogHistoryMaxFiles, "log-history-max-files", 20, "Max rotated log files opened per history request")
	cmd.Flags().BoolVar(&conf.DBLogRotate, "db-log-rotate", false, "Rotate fetched DB logs (log_error.log, log_slow_query.log, log_sql_error.log, log_audit.log). Disabled by default for compatibility with external logrotate")
	cmd.Flags().BoolVar(&conf.DBLogOnBackupStorage, "db-log-on-backup-storage", false, "Store fetched DB logs under backup-backed storage instead of the legacy per-server cluster working dir. Disabled by default for compatibility")
	cmd.Flags().IntVar(&conf.DBLogRotateMaxSize, "db-log-rotate-max-size", 100, "Fetched DB log rotate max size in MB")
	cmd.Flags().IntVar(&conf.DBLogRotateMaxBackup, "db-log-rotate-max-backup", 10, "Fetched DB log rotate max backup count")
	cmd.Flags().IntVar(&conf.DBLogRotateMaxAge, "db-log-rotate-max-age", 7, "Fetched DB log rotate max age in days")
	cmd.Flags().IntVar(&conf.LogLevel, "log-level", 3, "Log verbosity level. Default 3 (INFO)")
	cmd.Flags().IntVar(&conf.LogFileLevel, "log-level-file", 3, "Log verbosity level. Default 3 (INFO)")
	cmd.Flags().BoolVar(&conf.LogConfigLoad, "log-config-load", true, "Log config decryption")
	cmd.Flags().IntVar(&conf.LogConfigLoadLevel, "log-level-config-load", 2, "Log Config Load Level. Default 2 (WARNING)")
	cmd.Flags().BoolVar(&conf.LogSecrets, "log-secrets", false, "Decrypt values of secrets and log them")

	viper.BindPFlags(cmd.Flags())
	// if conf.Verbose == true && conf.LogLevel == 0 {
	// 	conf.LogLevel = 1
	// }
	// if conf.Verbose == false && conf.LogLevel > 0 {
	// 	conf.Verbose = true
	// }
	log.SetFormatter(&log.TextFormatter{FullTimestamp: true})

}
