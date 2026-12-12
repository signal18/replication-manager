// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package cluster

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/state"
)

const recoverTime = 8

// testSavedConf is the configuration a test starts from (SaveTestConf), written back when the
// test ends (RestoreConf). It is the cluster's own: regression tests run on several clusters at
// once, and one package-wide copy wrote the configuration of whichever cluster saved last over
// every other cluster that restored after it (its server list, its credentials, its plan).
type testSavedConf struct {
	conf        config.Config
	failoverCtr int
	failoverTs  int64
	saved       bool
}

type Test struct {
	Name   string `json:"name"`
	Result string `json:"result"`
	// SkipReason is the target the cluster missed, when Result is SKIP.
	SkipReason string        `json:"skip-reason,omitempty"`
	ConfigFile string        `json:"config-file"`
	ConfigInit config.Config `json:"config-init"`
	ConfigTest config.Config `json:"config-test"`
	// FromDbVersion is set by a rolling upgrade test: the database version it upgraded from.
	FromDbVersion string `json:"from-db-version,omitempty"`
}

type SysbenchRecord struct {
	Second          int32
	Threads         int32
	TPS             float64
	QPS             float64
	ReadQPS         float64
	WriteQPS        float64
	OtherQPS        float64
	Latency         float64
	LatencyLimit    float64
	ErrorPerSec     float64
	ReconnectPerSec float64
}

type SysBenchTpcResultPerMinute struct {
	Threads int32
	Tpc     int32
	Errors  int32
}

type SysbenchRecordViolation struct {
	RecordIndex int
	RecordText  string
	Description string
}

type SysbenchAnalyzer struct {
	ignoreInvalidLines bool
}

// 30s ] thds: 4 tps: 67.00 qps: 1892.93 (r/w/o: 874.97/883.97/134.00) lat (ms,95%): 137.35 err/s 0.00 reconn/s: 0.00
const (
	recordFormat = "[ %ds ] thds: %d tps: %f qps: %f (r/w/o: %f/%f/%f) lat (ms,%f%%): %f err/s %f reconn/s: %f"
)

func ParseRecord(str string) (SysbenchRecord, error) {
	record := SysbenchRecord{}

	// Normalize: sysbench v1 outputs "lat (ms, 95%)" with a space after comma
	// but the format expects "lat (ms,95%)" without space
	str = strings.Replace(str, "(ms, ", "(ms,", 1)

	_, err := fmt.Sscanf(
		str,
		recordFormat,
		&record.Second,
		&record.Threads,
		&record.TPS,
		&record.QPS,
		&record.ReadQPS,
		&record.WriteQPS,
		&record.OtherQPS,
		&record.LatencyLimit,
		&record.Latency,
		&record.ErrorPerSec,
		&record.ReconnectPerSec)
	if err != nil {
		return SysbenchRecord{}, err
	}
	return record, nil
}

func (a *SysbenchAnalyzer) ParseToEnd(reader io.Reader) ([]SysbenchRecord, []SysbenchRecordViolation) {
	var records []SysbenchRecord
	var violations []SysbenchRecordViolation

	scanner := bufio.NewScanner(reader)
	for {
		if !scanner.Scan() {
			break
		}
		str := scanner.Text()
		record, err := ParseRecord(str)
		if err == nil {
			records = append(records, record)
		} else {
			if !a.ignoreInvalidLines {
				violation := SysbenchRecordViolation{
					RecordIndex: -1,
					RecordText:  str,
					Description: fmt.Sprintf("Invalid line. Err: %v", err),
				}
				violations = append(violations, violation)
			}
		}
	}

	return records, violations
}

func (cluster *Cluster) NewSysbenchAnalyzer(ignoreInvalidLines bool) SysbenchAnalyzer {
	return SysbenchAnalyzer{
		ignoreInvalidLines: ignoreInvalidLines,
	}
}

func (cluster *Cluster) prepareTpccParams(prx DatabaseProxy, command string, override map[string]string) []string {
	tables := "--tables=" + strconv.Itoa(cluster.Conf.SysbenchTables)
	scale := "--scale=" + strconv.Itoa(cluster.Conf.SysbenchScale)
	time := "--time=" + strconv.Itoa(cluster.Conf.SysbenchTime)
	threads := "--threads=" + strconv.Itoa(cluster.Conf.SysbenchThreads)
	// no --table-size: tpcc.lua has no such option, sysbench 1.1 refuses an unknown one and
	// every TPC-C run failed (#2473); its size is --scale (warehouses)

	for k, v := range override {
		switch k {
		case "tables":
			tables = "--tables=" + v
		case "scale":
			scale = "--scale=" + v
		case "time":
			time = "--time=" + v
		case "threads":
			threads = "--threads=" + v
		}
	}

	test := "./" + cluster.Conf.SysbenchTest + ".lua"
	params := append([]string{test, scale, tables}, cluster.sysbenchConnectionArgs(prx)...)
	if cluster.Conf.SysbenchForcePK {
		params = append(params, "--force-pk=1")
	}
	if command == "prepare" || command == "run" {
		params = append(params, time, threads)
		if command == "run" {
			params = append(params, "--report-interval=1")
		}
	}

	return append(params, command)
}

func (cluster *Cluster) shouldUseSysbenchV1Syntax() (bool, error) {
	tool, ok := cluster.GetToolsVersion("sysbench")
	if !ok || tool == nil {
		return false, fmt.Errorf("sysbench version not available")
	}
	return !tool.Lower("1.0"), nil
}

func (cluster *Cluster) ensureSysbenchVersionAvailable() error {
	tool, ok := cluster.GetToolsVersion("sysbench")
	if ok && tool != nil {
		return nil
	}
	if err := cluster.RefreshSysbenchVersion(); err != nil {
		return err
	}
	tool, ok = cluster.GetToolsVersion("sysbench")
	if !ok || tool == nil {
		return fmt.Errorf("sysbench version not available after refresh")
	}
	return nil
}

// getFirstProxy is the entry point of the benchmark: the first proxy, as the application
// would connect, else the master itself (a cluster without proxy, pg-active-passive) carried
// by a bare Proxy value for its host and write port.
func (cluster *Cluster) getFirstProxy() (DatabaseProxy, error) {
	proxies := cluster.GetProxies()
	if len(proxies) > 0 && proxies[0] != nil {
		return proxies[0], nil
	}
	master := cluster.GetMaster()
	if master == nil {
		return nil, errors.New("No proxy and no master to benchmark")
	}
	port, _ := strconv.Atoi(master.Port)
	return &Proxy{Host: master.Host, WritePort: port}, nil
}

func (cluster *Cluster) PrepareBench() error {
	prx, err := cluster.getFirstProxy()
	if err != nil {
		return err
	}
	if cluster.benchmarkType == "sysbench" {
		if err := cluster.ensureBenchSchema(); err != nil {
			return err
		}
		test := "--test=oltp"
		threads := "--threads=" + strconv.Itoa(cluster.Conf.SysbenchThreads)
		tablesize := "--oltp-table-size=1000000"
		requests := "--max-requests=0"
		time := "--max-time=" + strconv.Itoa(cluster.Conf.SysbenchTime)
		mode := "--oltp-test-mode=complex"
		var cmdprep *exec.Cmd
		cmdprep = exec.Command(cluster.Conf.SysbenchBinaryPath, append(append([]string{test, tablesize}, cluster.sysbenchConnectionArgs(prx)...), time, mode, requests, threads, "prepare")...)

		if err := cluster.ensureSysbenchVersionAvailable(); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Sysbench version check failed: %s", err)
			return err
		}

		useV1Syntax, err := cluster.shouldUseSysbenchV1Syntax()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Sysbench syntax selection failed: %s", err)
			return err
		}

		if useV1Syntax {
			test = cluster.Conf.SysbenchTest
			time = "--time=" + strconv.Itoa(cluster.Conf.SysbenchTime)
			tablesize = "--table-size=1000000"
			cmdprep = exec.Command(cluster.Conf.SysbenchBinaryPath, append(append([]string{test, tablesize, cluster.sysbenchTablesArg()}, cluster.sysbenchConnectionArgs(prx)...), time, threads, "prepare")...)

			if cluster.Conf.SysbenchTest == "tpcc" {
				cmdprep = exec.Command(cluster.Conf.SysbenchBinaryPath, cluster.prepareTpccParams(prx, "prepare", nil)...)
				cmdprep.Dir = cluster.Conf.ShareDir + "/submodule/sysbench-tpcc"
			}
		}

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Command: %s", strings.ReplaceAll(cmdprep.String(), cluster.GetDbPass(), "XXXX"))

		out, err := cluster.sysbenchOutput("prepare", cmdprep)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "%s , %s", strings.ReplaceAll(string(out), cluster.GetDbPass(), "XXXX"), err)
			return err
		}

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "BENCH", "sysbench prepare: %s", strings.ReplaceAll(string(out), cluster.GetDbPass(), "XXXX"))
	}
	if cluster.benchmarkType == "table" {
		master := cluster.GetMaster()
		if master == nil {
			return errors.New("no master to run the table bench on")
		}
		result, err := dbhelper.WriteConcurrent2(master.DSN, 10)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "%s %s", err.Error(), result)
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "BENCH", "%s", result)
		}
	}
	return nil
}

// ResetBench prepares the benchmark from a clean table: the table of a previous run fails
// the prepare (1050); there is none on a first run, a cleanup error is only logged.
func (cluster *Cluster) ResetBench() error {
	if err := cluster.CleanupBench(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Benchmark cleanup: %s", err)
	}
	return cluster.PrepareBench()
}

// ensureBenchSchema creates replication_manager_schema on the master: sysbench writes into it
// (--mysql-db) and does not create it. On a MySQL cluster nothing else had, and every prepare
// failed with error 1049 (#2228); on a new cluster the cleanup that runs before the prepare
// failed the same way, so no benchmark ever started there (#2473).
func (cluster *Cluster) ensureBenchSchema() error {
	if master := cluster.GetMaster(); master != nil && master.Conn != nil {
		logs, err := dbhelper.CreateReplicationManagerSchema(master.Conn, master.DBVersion)
		cluster.LogSQL(logs, err, master.URL, "Benchmark", config.LvlErr, "Could not create the benchmark schema on %s: %s", master.URL, err)
		if err != nil {
			return fmt.Errorf("benchmark schema on %s: %w", master.URL, err)
		}
	}
	return nil
}

func (cluster *Cluster) CleanupBench() error {
	prx, err := cluster.getFirstProxy()
	if err != nil {
		return err
	}
	if cluster.benchmarkType == "sysbench" {
		if err := cluster.ensureBenchSchema(); err != nil {
			return err
		}
		if err := cluster.ensureSysbenchVersionAvailable(); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Sysbench version check failed: %s", err)
			return err
		}

		useV1Syntax, err := cluster.shouldUseSysbenchV1Syntax()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Sysbench syntax selection failed: %s", err)
			return err
		}

		args := []string{"--test=oltp"}
		if useV1Syntax {
			args = []string{cluster.Conf.SysbenchTest, cluster.sysbenchTablesArg()}
		}
		args = append(append(args, cluster.sysbenchConnectionArgs(prx)...), "cleanup")
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "BENCH", "%s", strings.ReplaceAll(cluster.Conf.SysbenchBinaryPath+" "+strings.Join(args, " "), cluster.GetDbPass(), "XXXXX"))
		var cmdcls *exec.Cmd
		cmdcls = exec.Command(cluster.Conf.SysbenchBinaryPath, args...)
		if cluster.Conf.SysbenchTest == "tpcc" {
			cmdcls = exec.Command(cluster.Conf.SysbenchBinaryPath, cluster.prepareTpccParams(prx, "cleanup", nil)...)
			cmdcls.Dir = cluster.Conf.ShareDir + "/submodule/sysbench-tpcc"
		}

		out, err := cluster.sysbenchOutput("cleanup", cmdcls)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "%s , %s", strings.ReplaceAll(string(out), cluster.GetDbPass(), "XXXX"), err)
			return err
		}

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "BENCH", "sysbench cleanup %s", strings.ReplaceAll(string(out), cluster.GetDbPass(), "XXXX"))
	}
	if cluster.benchmarkType == "table" {

		err := dbhelper.BenchCleanup(cluster.GetMaster().Conn)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "%s", err.Error())
		}
	}
	return nil
}

func (cluster *Cluster) ChecksumBench() bool {
	if cluster.benchmarkType != "table" && cluster.benchmarkType != "sysbench" {
		return true
	}
	if !cluster.CheckTableConsistency(cluster.BenchTable()) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Inconsitant slave")
		return false
	}
	return true
}

func (cluster *Cluster) RunSysBench(myTest string, myThreads string, mySize string, myTime string, myMode string, scaleGroup ...time.Time) (float64, float64, int, error) {
	startedAt := time.Now()
	prx, err := cluster.getFirstProxy()
	if err != nil {
		return 0, 0, 0, err
	}

	test := "--test=" + myTest
	threads := "--num-threads=" + myThreads
	tablesize := "--oltp-table-size=" + mySize
	requests := "--max-requests=0"
	time := "--max-time=" + myTime
	mode := "--oltp-test-mode=" + myMode

	var cmdrun *exec.Cmd
	cmdrun = exec.Command(cluster.Conf.SysbenchBinaryPath, append(append([]string{test, tablesize}, cluster.sysbenchConnectionArgs(prx)...), time, mode, requests, threads, "--report-interval=1", "run")...)

	if err := cluster.ensureSysbenchVersionAvailable(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Sysbench version check failed: %s", err)
		return 0, 0, 0, err
	}

	useV1Syntax, err := cluster.shouldUseSysbenchV1Syntax()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Sysbench syntax selection failed: %s", err)
		return 0, 0, 0, err
	}

	if useV1Syntax {
		test = cluster.Conf.SysbenchTest
		tablesize = "--table-size=" + mySize
		threads = "--threads=" + myThreads
		time = "--time=" + myTime
		cmdrun = exec.Command(cluster.Conf.SysbenchBinaryPath, append(append([]string{test, tablesize, cluster.sysbenchTablesArg()}, cluster.sysbenchConnectionArgs(prx)...), time, threads, "--report-interval=1", "run")...)
		if cluster.Conf.SysbenchTest == "tpcc" {
			override := map[string]string{"time": myTime, "threads": myThreads}
			cmdrun = exec.Command(cluster.Conf.SysbenchBinaryPath, cluster.prepareTpccParams(prx, "run", override)...)
			cmdrun.Dir = cluster.Conf.ShareDir + "/submodule/sysbench-tpcc"
		}
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Command: %s", strings.ReplaceAll(cmdrun.String(), cluster.GetDbPass(), "XXXX"))

	out, err := cluster.sysbenchOutput("run", cmdrun)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "%s , %s", strings.ReplaceAll(string(out), cluster.GetDbPass(), "XXXX"), err)
		return 0, 0, 0, err
	}
	analyzer := cluster.NewSysbenchAnalyzer(false)
	records, viols := analyzer.ParseToEnd(bytes.NewReader(out))
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "BENCH", "Analyse Parse %+v %+v", records, viols)

	cluster.ExtractSybenchTPCM(records)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "BENCH", "%s", strings.ReplaceAll(string(out), cluster.GetDbPass(), "XXXX"))

	// Log run to history — use actual test name (v1 overrides myTest with SysbenchTest)
	loggedTest := myTest
	if useV1Syntax {
		loggedTest = cluster.Conf.SysbenchTest
	}
	iThreads, _ := strconv.Atoi(myThreads)
	iTableSize, _ := strconv.Atoi(mySize)
	iDuration, _ := strconv.Atoi(myTime)

	// Compute averages for return value
	var avgTPS, avgLatency float64
	var totalErrors int
	if len(records) > 0 {
		var sumTPS, sumLat float64
		for _, r := range records {
			sumTPS += r.TPS
			sumLat += r.Latency
			totalErrors += int(r.ErrorPerSec)
		}
		avgTPS = sumTPS / float64(len(records))
		avgLatency = sumLat / float64(len(records))
	} else if string(out) != "" {
		if summary := ParseSysbenchSummary(string(out)); summary != nil {
			avgTPS = summary.TPS
			avgLatency = summary.AvgLatency
			totalErrors = int(summary.Errors)
		}
	}

	cluster.LogSysbenchRun(loggedTest, myMode, iThreads, iTableSize, iDuration, startedAt, records, string(out), scaleGroup...)

	return avgTPS, avgLatency, totalErrors, nil
}

func (cluster *Cluster) ExtractSybenchTPCM(records []SysbenchRecord) error {
	var tcpm SysBenchTpcResultPerMinute
	for _, record := range records {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "TPCM loop on parse result : %d", int32(record.TPS))
		tcpm.Tpc = tcpm.Tpc + int32(record.TPS)
		tcpm.Threads = record.Threads
		tcpm.Errors = tcpm.Errors + int32(record.ErrorPerSec)
	}
	cluster.SysBenchTpcMResults = append(cluster.SysBenchTpcMResults, tcpm)
	return nil
}

func (cluster *Cluster) WriteSybenchTPCM() error {
	// If the file doesn't exist, create it, or append to the file
	f, err := os.OpenFile(cluster.WorkingDir+"/tpcm.log", os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}

	output := cluster.Name + " " + cluster.Conf.ProvServicePlan
	header := "Plan"
	for _, record := range cluster.SysBenchTpcMResults {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "sybecnh loop on save result : %d", int32(record.Tpc))
		header = header + fmt.Sprintf(",%d", record.Threads)
		output = output + fmt.Sprintf(",%d", record.Tpc)

	}
	if _, err := f.Write([]byte(header + "\n" + output + "\n")); err != nil {
		f.Close() // ignore error; Write error takes precedence
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return nil
}

// RunBench runs the configured bench. Tests start it in a goroutine of their own: a panic there
// is beyond any recover of the test runner and stopped replication-manager (dev3 2026-12-10, a
// failover test on a Galera cluster, no master), so it is recovered here and returned.
func (cluster *Cluster) RunBench() (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("bench stopped by a panic: %v", r)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "%s", err)
		}
	}()
	if cluster.benchmarkType == "sysbench" {
		_, _, _, err := cluster.RunSysBench("oltp", strconv.Itoa(cluster.Conf.SysbenchThreads), "1000000", strconv.Itoa(cluster.Conf.SysbenchTime), "complex")
		return err
	}
	if cluster.benchmarkType == "table" {
		result, err := dbhelper.WriteConcurrent2(cluster.GetMaster().DSN, 10)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "%s %s", err.Error(), result)
		}
	}
	return nil

}

func (cluster *Cluster) RunSysbench() (err error) {
	return cluster.RunSysbenchSteps(true, true)
}

// RunSysbenchSteps runs the benchmark's steps: prepare (its tables dropped then loaded again) and
// run (the test on the tables there). A prepare only loads a large data set once (a TPC-C of
// hundreds of warehouses takes hours); a run only measures writes on it later without loading it
// again, so whatever depends on the loaded tables (a CDC index of a child) is kept.
func (cluster *Cluster) RunSysbenchSteps(prepare, run bool) (err error) {
	cluster.sysbenchRun.begin()
	defer func() { cluster.sysbenchRun.end(); cluster.setBenchmarkFailure(err) }()
	if prepare {
		if err := cluster.CleanupBench(); err != nil {
			return err
		}
		if err := cluster.PrepareBench(); err != nil {
			return err
		}
	}
	if run {
		return cluster.RunBench()
	}
	return nil
}

// SysbenchSteps reads the steps of a benchmark request: "" or "all" prepare and run, "prepare" the
// prepare only, "run" the run only on the tables there.
func SysbenchSteps(steps string) (prepare, run bool, err error) {
	switch steps {
	case "", "all":
		return true, true, nil
	case "prepare":
		return true, false, nil
	case "run":
		return false, true, nil
	}
	return false, false, fmt.Errorf("unknown sysbench steps %q: all, prepare or run", steps)
}

// RunSysbenchScaleThreads runs the configured test doubling threads from 1 up to 2×cores.
// Each thread count is logged as a normal entry with IsScale=true and a shared ScaleGroup timestamp.
func (cluster *Cluster) RunSysbenchScaleThreads() (err error) {
	cluster.sysbenchRun.begin()
	defer func() { cluster.sysbenchRun.end(); cluster.setBenchmarkFailure(err) }()
	scaleGroupTime := time.Now()

	prepareStart := time.Now()
	if err := cluster.CleanupBench(); err != nil {
		return err
	}
	if err := cluster.PrepareBench(); err != nil {
		return err
	}
	cluster.LogSysbenchStep("prepare", prepareStart, scaleGroupTime)

	cores, _ := strconv.ParseFloat(cluster.Conf.ProvCores, 64)
	if cores < 1 {
		cores = 2
	}
	maxThreads := int(cores * 2)
	if maxThreads < 1 {
		maxThreads = 2
	}

	origThreads := cluster.Conf.SysbenchThreads
	defer func() { cluster.Conf.SysbenchThreads = origThreads }()

	threads := 1
	var runErr error // a failed thread count leaves the benchmark failed (WARN0270)
	for threads <= maxThreads {
		cluster.Conf.SysbenchThreads = threads
		_, _, _, threadErr := cluster.RunSysBench("oltp", strconv.Itoa(threads), "1000000", strconv.Itoa(cluster.Conf.SysbenchTime), "complex", scaleGroupTime)
		if errors.Is(threadErr, errSysbenchStopped) {
			return threadErr // the tables stay: Cleanup drops them
		}
		if threadErr != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Scale run at %d threads failed: %s", threads, threadErr)
			runErr = fmt.Errorf("%d threads: %w", threads, threadErr)
		}
		threads = threads * 2
	}

	cleanupStart := time.Now()
	if err := cluster.CleanupBench(); err != nil {
		return err
	}
	cluster.LogSysbenchStep("cleanup", cleanupStart, scaleGroupTime)

	return runErr
}

func (cluster *Cluster) RunSysbenchTPCPerMinuteIncreaseThreads() (err error) {
	cluster.sysbenchRun.begin()
	defer func() { cluster.sysbenchRun.end(); cluster.setBenchmarkFailure(err) }()
	if err := cluster.CleanupBench(); err != nil {
		return err
	}
	if err := cluster.PrepareBench(); err != nil {
		return err
	}
	threads := 1
	var runErr error // a failed thread count leaves the benchmark failed (WARN0270)
	for threads <= 256 {
		_, _, _, threadErr := cluster.RunSysBench("tpcc", strconv.Itoa(threads), "1000000", "60", "complex")
		if errors.Is(threadErr, errSysbenchStopped) {
			return threadErr
		}
		if threadErr != nil {
			runErr = fmt.Errorf("%d threads: %w", threads, threadErr)
		}
		threads = threads * 2
	}
	cluster.WriteSybenchTPCM()
	return runErr
}

func (cluster *Cluster) CheckSlavesRunning() bool {
	time.Sleep(2 * time.Second)
	for _, s := range cluster.slaves {
		ss, errss := s.GetSlaveStatus(s.ReplicationSourceName)
		if errss != nil {
			return false
		}
		if ss.SlaveIORunning.String != "Yes" || ss.SlaveSQLRunning.String != "Yes" {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "TEST", "Slave  %s issue on replication  SQL Thread %s IO Thread %s ", s.URL, ss.SlaveSQLRunning.String, ss.SlaveIORunning.String)

			return false
		}
		if ss.MasterServerID != cluster.master.ServerID {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "TEST", "Replication is pointing to wrong master %d", cluster.master.ServerID)
			return false
		}
	}
	return true
}

// WaitSlavesRunning polls CheckSlavesRunning, the monitor's view of the replicas (their
// threads and Master_Server_Id against the master it sees), until every replica replicates from
// the master, timeout at most: the monitor sees a new topology a tick or two after a switchover
// ends, so a check right after it reads the old one (F5: wait for the observed state, never a
// blind sleep). False, logged, at the timeout.
func (cluster *Cluster) WaitSlavesRunning(timeout time.Duration) bool {
	for deadline := time.Now().Add(timeout); !cluster.CheckSlavesRunning(); {
		if time.Now().After(deadline) {
			master := ""
			if m := cluster.GetMaster(); m != nil {
				master = m.URL
			}
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Replicas do not replicate from the master %s %s after the switchover", master, timeout)
			return false
		}
		time.Sleep(500 * time.Millisecond)
	}
	return true
}

// BenchTable is the table the cluster's benchmark writes, the one the regtests check for
// consistency: sysbench writes replication_manager_schema.sbtest1 (--mysql-db, one table),
// the table benchmark replication_manager_schema.bench. The regtests checked test.sbtest,
// which nothing writes: since CheckTableConsistency fails on a table it cannot checksum,
// every one of them failed (#2228).
// Any other type is sysbench's: the two types SetBenchMethod is given today.
func (cluster *Cluster) BenchTable() string {
	if cluster.benchmarkType == "table" {
		return "replication_manager_schema.bench"
	}
	return "replication_manager_schema.sbtest1"
}

// consistencyReplicas is the servers replicating, other than the master, read from the
// cluster's servers: not cluster.slaves, which a topology pass rebuilds from empty. A
// replica that failed stays in it and fails the check by design: the test asserts every
// replica holds the master's data.
func (cluster *Cluster) consistencyReplicas() []*ServerMonitor {
	var replicas []*ServerMonitor
	for _, s := range cluster.GetServers() {
		if s != nil && s != cluster.master && s.IsSlave && s.Conn != nil {
			replicas = append(replicas, s)
		}
	}
	return replicas
}

func (cluster *Cluster) CheckTableConsistency(table string) bool {
	if cluster.master == nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "No master to check table %s against", table)
		return false
	}
	// The replicas first apply all the master wrote: a checksum taken while they catch up
	// differs (MariaDB 11.8, 693504 of 1000000 rows applied after the 1000000-row prepare, #2228).
	// Only the replicas taking part, as the restore gate: a stopped, broken or delayed one is
	// not waited for (its checksum is compared all the same).
	// The replicas are listed once from the servers, and that list is both waited for and
	// compared: cluster.slaves is rebuilt from empty at every topology pass, an old master
	// just rejoined was missing from it at the wait and back at the checksum, compared
	// while it still caught up (MariaDB 11.8, #2228).
	replicas := cluster.consistencyReplicas()
	if target, err := cluster.master.ReadReplicationTarget(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could not read the position of %s to wait for the replicas: %s", cluster.master.URL, err)
	} else {
		for _, s := range replicas {
			reached, err := cluster.waitReplicaReachTarget(s.URL, target, replicaTakesPart)
			switch {
			case err != nil:
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Replica %s did not reach %s before the consistency check: %s", s.URL, target, err)
			case !reached:
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Replica %s not waited for before the consistency check: its replication is stopped, broken or delayed", s.URL)
			}
		}
	}
	checksum, err := dbhelper.ChecksumTable(cluster.master.Conn, table)

	// A table that cannot be checksummed is not consistent: a missing table answers
	// CHECKSUM TABLE with NULL on every server, and two failures compared equal, so a
	// check on a table nobody writes passed (test.sbtest, while sysbench writes
	// replication_manager_schema.sbtest1).
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Failed to take master checksum table %s: %s", table, err)
		return false
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Checksum master table %s =  %s %s", table, checksum, cluster.master.URL)
	}
	var count int
	err = cluster.master.Conn.QueryRowx("select count(*) from " + table).Scan(&count)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could count record in bench table: %v", err)
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Number of rows master table %s = %d %s", table, count, cluster.master.URL)
	}
	var max int
	if cluster.benchmarkType == "table" {

		err = cluster.master.Conn.QueryRowx("select max(val) from " + table).Scan(&max)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could get max val in bench table: %v", err)
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Max Value in bench table %s = %d %s", table, max, cluster.master.URL)
		}
	}
	ctslave := 0
	for _, s := range replicas {
		ctslave++

		checksumslave, err := dbhelper.ChecksumTable(s.Conn, table)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Failed to take slave checksum table %s on %s: %s", table, s.URL, err)
			return false
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Checksum slave table %s = %s on %s ", table, checksumslave, s.URL)
		}
		err = s.Conn.QueryRowx("select count(*) from " + table).Scan(&count)
		if err != nil {
			log.Println("ERROR: Could not check long running writes", err)
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Number of rows slave table %s =  %d %s", table, count, s.URL)
		}
		var maxslave int
		if cluster.benchmarkType == "table" {
			err = s.Conn.QueryRowx("select max(val) from " + table).Scan(&maxslave)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Could get max val in bench table: %v", err)
			} else {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Max Value in bench table %s = %d %s", table, maxslave, s.URL)
			}
		}
		if checksumslave != checksum && cluster.benchmarkType == "sysbench" {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Checksum on slave is different from master")
			return false
		}
		if maxslave != max && cluster.benchmarkType == "table" {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Max table value on slave is different from master")
			return false
		}
	}
	if ctslave == 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "No slaves while checking consistancy")
		return false
	}
	return true
}
func (cluster *Cluster) FailoverAndWait() {
	wg := new(sync.WaitGroup)
	wg.Add(1)
	go cluster.WaitFailover(wg)
	cluster.StopDatabaseService(cluster.GetMaster())
	wg.Wait()
}

func (cluster *Cluster) FailoverNow() {
	wg := new(sync.WaitGroup)
	wg.Add(1)
	go cluster.WaitFailover(wg)
	cluster.SetMasterStateFailed()
	cluster.SetInteractive(false)
	cluster.GetMaster().FailCount = cluster.GetMaxFail()
	wg.Wait()
}

func (cluster *Cluster) StartDatabaseWaitRejoin(server *ServerMonitor) error {
	wg2 := new(sync.WaitGroup)
	wg2.Add(1)
	go cluster.WaitRejoin(wg2)

	// Default action from cluster configuration
	// If ProvDbStartFetchConfig is set to true, we want the server to fetch configuration on rolling restart
	// If ProvDbStartFetchConfig is set to false, we want the server to NOT fetch configuration on rolling restart
	if cluster.Conf.ProvDbStartFetchConfig && server.HasNoConfigFetchCookie() {
		server.DelNoConfigFetchCookie()
	} else if !cluster.Conf.ProvDbStartFetchConfig && !server.HasNoConfigFetchCookie() {
		server.SetNoConfigFetchCookie()
	}

	err := cluster.StartDatabaseService(server)
	wg2.Wait()
	return err
}

// RollingRestart no longer calls K8SRestartDatabaseServiceWaitRejoin: on Kubernetes it runs the
// stop, wait Failed, refresh, StartDatabaseWaitRejoin sequence it runs on OpenSVC (cluster_roll.go).
//
// K8SRestartDatabaseServiceWaitRejoin mirrors StartDatabaseWaitRejoin's
// synchronization contract (spawn WaitRejoin, prime the need-config-fetch
// cookie, wait for rejoin completion) but drives the restart via
// K8SRestartDatabaseService -- lighter than the generic
// StopDatabaseService -> WaitDatabaseFailed -> StartDatabaseService dance
// (no explicit scale-to-0 step), though not zero-downtime: the database
// Deployment uses the Recreate strategy, under which the controller waits until
// the old pod has terminated (its container stopped) before it creates the new
// one; the old pod's API object may still exist for a moment (issue #2389).
// ReadWriteOnce is NOT what keeps the two apart: it limits attachment per node,
// not per pod, and the pod is pinned to one node. The strategy covers template
// rollouts; the repman-controlled scale-up waits for every pod that references
// the data PVC to be gone (k8sWaitPVCConsumersGone).
// WaitRejoin's completion signal (rejoinCond) fires from repman's monitoring
// loop observing PrevState==stateFailed (srv.go, srv_rejoin.go) --
// orchestrator-agnostic, so it fires correctly here too. WaitDatabaseStart
// alone (raw connectivity) isn't equivalent -- it doesn't confirm the server
// actually rejoined the replication topology.
func (cluster *Cluster) K8SRestartDatabaseServiceWaitRejoin(server *ServerMonitor) error {
	wg2 := new(sync.WaitGroup)
	wg2.Add(1)
	go cluster.WaitRejoin(wg2)

	if cluster.Conf.ProvDbStartFetchConfig && server.HasNoConfigFetchCookie() {
		server.DelNoConfigFetchCookie()
	} else if !cluster.Conf.ProvDbStartFetchConfig && !server.HasNoConfigFetchCookie() {
		server.SetNoConfigFetchCookie()
	}

	err := cluster.K8SRestartDatabaseService(server)
	if err == nil {
		// Positive confirmation the pod was genuinely replaced -- see
		// k8sWaitRolloutCompleteWithClient (prov_k8s_db.go) for why this is
		// needed in addition to (not instead of) the WaitRejoin wait below.
		err = cluster.K8SWaitRolloutComplete(server)
	}
	wg2.Wait()
	return err
}

func (cluster *Cluster) DelayAllSlaves() error {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "BENCH", "Stopping slaves, injecting data & long transaction")
	for _, s := range cluster.slaves {
		_, err := s.ReplicationLink().StopApplyEvents(LinkByTest)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Stopping slave on %s %s", s.URL, err)
		}
	}
	result, err := dbhelper.WriteConcurrent2(cluster.master.DSN, 1000)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "%s %s", err.Error(), result)
	}
	err = dbhelper.InjectLongTrx(cluster.master.Conn, 12)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "InjectLongTrx %s", err.Error())
	}
	result, err = dbhelper.WriteConcurrent2(cluster.master.DSN, 1000)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "%s %s", err.Error(), result)
	}
	for _, s := range cluster.slaves {
		_, err := s.ReplicationLink().Start(LinkByTest)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Staring slave on %s %s", s.URL, err)
		}
	}
	time.Sleep(5 * time.Second)
	return nil
}

func (cluster *Cluster) InitBenchTable() error {

	result, err := dbhelper.WriteConcurrent2(cluster.GetMaster().DSN, 10)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Insert some events %s %s", err.Error(), result)
		return err
	}
	return nil
}

// SaveTestConf snapshots the settings and failover counters a test may change;
// RestoreConf puts them back.
func (cluster *Cluster) SaveTestConf() {
	conf := *cluster.Conf
	// the flag maps are the configuration too: a test that sets a dynamic flag must not change
	// the copy it is restored from
	conf.DynamicFlagMap = maps.Clone(cluster.Conf.DynamicFlagMap)
	conf.ImmuableFlagMap = maps.Clone(cluster.Conf.ImmuableFlagMap)
	conf.DefaultFlagMap = maps.Clone(cluster.Conf.DefaultFlagMap)
	cluster.testSaved = testSavedConf{conf: conf, failoverCtr: cluster.FailoverCtr, failoverTs: cluster.FailoverTs, saved: true}
}

func (cluster *Cluster) InitTestCluster(conf string, test *Test) bool {
	test.ConfigInit = *cluster.Conf
	cluster.SaveTestConf()
	cluster.CleanAll = true
	if !cluster.IsProvision {
		err := cluster.Bootstrap()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Abording test, bootstrap failed, %s", err)
			cluster.Unprovision()
			return false
		}
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Starting Test %s", test.Name)
	return true
}

func (cluster *Cluster) CloseTestCluster(conf string, test *Test) bool {
	test.ConfigTest = *cluster.Conf
	if cluster.testStopCluster {
		cluster.Unprovision()
		cluster.WaitClusterStop()
	}
	cluster.RestoreConf()

	return true
}

func (cluster *Cluster) SwitchoverWaitTest() {
	wg := new(sync.WaitGroup)
	wg.Add(1)
	go cluster.WaitSwitchover(wg)
	cluster.switchoverChan <- true
	wg.Wait()
}

func (cluster *Cluster) RestoreConf() {
	if !cluster.testSaved.saved {
		// nothing saved by this cluster: never write a zero configuration over it
		return
	}
	*cluster.Conf = cluster.testSaved.conf
	// the restored configuration gets its own flag maps: the saved copy stays intact for a
	// later restore
	cluster.Conf.DynamicFlagMap = maps.Clone(cluster.testSaved.conf.DynamicFlagMap)
	cluster.Conf.ImmuableFlagMap = maps.Clone(cluster.testSaved.conf.ImmuableFlagMap)
	cluster.Conf.DefaultFlagMap = maps.Clone(cluster.testSaved.conf.DefaultFlagMap)
	cluster.FailoverTs = cluster.testSaved.failoverTs
	cluster.FailoverCtr = cluster.testSaved.failoverCtr
	// The config saver may have written the test's settings to the cluster TOML:
	// write the restored ones over them.
	cluster.Save()
}

// DisableSemisync switches semi-sync off on every server (both sides), EnableSemisync on (the
// regression tests). A server without a connection (stopped, failed, never reached) is an error
// naming it, never a dereference of its nil connection: the API that runs a test answered with a
// recovered panic when a previous test had left a server stopped.
func (cluster *Cluster) DisableSemisync() error { return cluster.setSemisync(false) }

func (cluster *Cluster) EnableSemisync() error { return cluster.setSemisync(true) }

func (cluster *Cluster) setSemisync(on bool) error {
	for _, s := range cluster.Servers {
		if s == nil {
			continue
		}
		if s.Conn == nil || s.DBVersion == nil {
			return fmt.Errorf("server %s has no connection (state %s): semi-sync not set", s.URL, s.GetState())
		}
		if _, err := dbhelper.SetSemiSyncMasterEnabled(s.Conn, s.DBVersion, on); err != nil {
			return fmt.Errorf("server %s: %w", s.URL, err)
		}
		if _, err := dbhelper.SetSemiSyncSlaveEnabled(s.Conn, s.DBVersion, on); err != nil {
			return fmt.Errorf("server %s: %w", s.URL, err)
		}
	}
	return nil
}
func (cluster *Cluster) StopSlaves() error {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "BENCH", "Stopping replication")
	for _, s := range cluster.slaves {
		_, err := s.ReplicationLink().Stop(LinkByTest)
		if err != nil {
			return err
		}
	}
	return nil
}

func (cluster *Cluster) StartSlaves() error {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "BENCH", "Sarting replication")
	for _, s := range cluster.slaves {
		_, err := s.ReplicationLink().Start(LinkByTest)
		if err != nil {
			return err
		}
	}
	return nil
}

// ForgetTopology drops the master, the virtual master and the replicas the monitoring knows, as a
// restart of the monitoring would: the next topology discovery finds them again (regtests). It
// waits for the monitoring tick in progress (reloadMu): a failover or a switchover run by the tick
// (CheckFailed, the switchover channel) reads cluster.master from its election to its end, and a
// forget landing in it left the promotion without a master (nil dereference in MasterFailover,
// testFailoverSemisyncAutoRejoinSafeMSMXXXRMXMS on dev3, #2508). Under the cluster lock, as the
// discovery writes the same fields. A failover or switchover run outside the tick (API, MCP), or
// any other change holding the failover state, refuses it.
func (cluster *Cluster) ForgetTopology() error {
	cluster.reloadMu.Lock()
	defer cluster.reloadMu.Unlock()
	cluster.Lock()
	defer cluster.Unlock()
	if cluster.StateMachine.IsInFailover() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Forget topology refused: a failover, a switchover or a topology change is in progress")
		return errors.New("forget topology refused: a failover, a switchover or a topology change is in progress")
	}
	cluster.master = nil
	cluster.vmaster = nil
	cluster.slaves = nil
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Topology forgotten: the next discovery finds the master and the replicas again")
	return nil
}

// ForgetSavedMaster makes the next reload (ReloadConfig, a regression test's fresh start) start with
// no saved master, as a cluster that never had one (#2508): the replicas' proof alone arms its master,
// the case of the first-arming tests. Memory only: clusterstate.json is written by the config-sync
// gate alone (T25), and from what is in memory.
func (cluster *Cluster) ForgetSavedMaster() {
	cluster.savedMaster.forgetNextReload()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Saved master forgotten: the next reload starts with none")
}

// ForgetSavedMasterAsUpgrade makes the next reload decide as the first start after an upgrade from a
// release that saved no master (#2508): the server answering alone, not a replica, is armed. Memory
// only, as ForgetSavedMaster.
func (cluster *Cluster) ForgetSavedMasterAsUpgrade() {
	cluster.savedMaster.upgradeNextReload()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Saved master forgotten: the next reload decides as the first start after an upgrade")
}

// FreezeSavedMaster keeps the saved master as it is until the next reload (regtests, #2508): a master
// changed meanwhile is not saved, as when it changed while replication-manager was stopped.
func (cluster *Cluster) FreezeSavedMaster() {
	cluster.savedMaster.freeze()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Saved master frozen until the next reload")
}

// sysbenchTablesArg: the tables of the oltp tests (sysbench 1.0 syntax and later), from
// sysbench-tables; it was passed to tpcc only, the oltp tests always ran one table (#2239).
func (cluster *Cluster) sysbenchTablesArg() string {
	tables := cluster.Conf.SysbenchTables
	if tables < 1 {
		tables = 1
	}
	return "--tables=" + strconv.Itoa(tables)
}

// sysbenchConnectionArgs: the driver and connection options of sysbench for the cluster's
// database flavor, through the proxy's write port. PostgreSQL has databases, not schemas
// to create on the fly: the benchmark tables go to the monitored database.
func (cluster *Cluster) sysbenchConnectionArgs(prx DatabaseProxy) []string {
	// the cluster's flavor, not the master pointer: a benchmark may be launched while the
	// master is being rediscovered (right after a rolling restart the cleanup ran with the
	// mysql driver against PostgreSQL, 2026-10-06)
	if pg := cluster.postgresServer(); pg != nil {
		return []string{"--db-driver=pgsql", "--pgsql-db=" + pg.PostgressDB, "--pgsql-user=" + cluster.GetDbUser(), "--pgsql-password=" + cluster.GetDbPass(), "--pgsql-host=" + prx.GetHost(), "--pgsql-port=" + strconv.Itoa(prx.GetWritePort())}
	}
	args := []string{"--db-driver=mysql", "--mysql-db=replication_manager_schema", "--mysql-user=" + cluster.GetDbUser(), "--mysql-password=" + cluster.GetDbPass(), "--mysql-host=" + prx.GetHost(), "--mysql-port=" + strconv.Itoa(prx.GetWritePort())}
	tlsArgs, _ := cluster.sysbenchTLS()
	return append(args, tlsArgs...)
}

// sysbenchSkipVerifyEnv: libmariadb (3.4 verifies the server by default) does not check the
// server's certificate.
const sysbenchSkipVerifyEnv = "MARIADB_TLS_DISABLE_PEER_VERIFICATION=1"

// sysbenchSystemCA: the CA bundle of the images (Debian ca-certificates).
const sysbenchSystemCA = "/etc/ssl/certs/ca-certificates.crt"

// sysbenchTLS: the TLS options and environment of sysbench's mysql driver, from the
// master's connection (the benchmark goes through the proxy to it, #2235). sysbench 1.1
// (libmariadb) connects without TLS unless told: --mysql-ssl=on, with the CA and the client
// certificate when the client TLS decision (GetSSLClientParam) verifies the server, else
// without verifying it (MARIADB_TLS_DISABLE_PEER_VERIFICATION, the monitor's skip-verify)
// when that decision asks for TLS, the monitor connects over TLS, or the master requires
// it. sysbench 1.0 always sends a client certificate read from fixed file names in its
// working directory, which a server trusting no client certificate refuses: it keeps
// connecting without TLS.
func (cluster *Cluster) sysbenchTLS() (args []string, env []string) {
	master := cluster.GetMaster()
	tool, ok := cluster.GetToolsVersion("sysbench")
	if master == nil || master.IsPostgreSQLHost() || !ok || tool == nil || tool.Lower("1.1") {
		return nil, nil
	}
	mode, ca, cert, key := sslClientMode(master.GetSSLClientParam("client"))
	switch mode {
	case "DISABLED":
		return nil, nil
	case "VERIFY_CA", "VERIFY_IDENTITY":
		return sysbenchVerifyArgs(mode, ca, cert, key), nil
	}
	if mode != "" || cluster.HaveDBTLSCert || master.ForceTLSSkipVerify || master.Variables.Get("REQUIRE_SECURE_TRANSPORT") == "ON" {
		return []string{"--mysql-ssl=on"}, []string{sysbenchSkipVerifyEnv}
	}
	return nil, nil
}

// sysbenchVerifyArgs: the options of a verifying TLS mode, always with a CA so that the
// command never reads as skip-verify (sysbenchTLSEnv): without a CA file, the system CAs.
func sysbenchVerifyArgs(mode, ca, cert, key string) []string {
	if ca == "" {
		ca = sysbenchSystemCA
	}
	args := []string{"--mysql-ssl=on", "--mysql-ssl-ca=" + ca}
	if mode == "VERIFY_IDENTITY" && cert != "" && key != "" {
		args = append(args, "--mysql-ssl-cert="+cert, "--mysql-ssl-key="+key)
	}
	return args
}

// sysbenchOutput runs a sysbench command with its TLS environment: TLS without a CA in its
// own arguments is TLS without verification (sysbenchTLS), read from the command and not
// decided again, so that arguments and environment never disagree after a master change.
// A failure is returned with sysbench's FATAL lines, the cause (a refused connection),
// rather than its exit status, the password masked.
func (cluster *Cluster) sysbenchOutput(step string, cmd *exec.Cmd) ([]byte, error) {
	if env := sysbenchTLSEnv(cmd.Args); len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cluster.sysbenchRun.exec(cmd)
	out := buf.Bytes()
	if errors.Is(err, errSysbenchStopped) {
		return out, fmt.Errorf("sysbench %s: %w", step, err)
	}
	if err == nil {
		return out, nil
	}
	var fatal []string
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "FATAL:") {
			fatal = append(fatal, strings.TrimSpace(line))
		}
	}
	cause := err.Error()
	if len(fatal) > 0 {
		cause = strings.Join(fatal, " ")
	}
	if pass := cluster.GetDbPass(); pass != "" { // an empty password would put XXXX between every character
		cause = strings.ReplaceAll(cause, pass, "XXXX")
	}
	return out, fmt.Errorf("sysbench %s: %s", step, cause)
}

// sysbenchTLSEnv: the environment of a sysbench command line, MARIADB_TLS_DISABLE_PEER_VERIFICATION
// when it asks for TLS without a CA.
func sysbenchTLSEnv(args []string) []string {
	var tls, ca bool
	for _, a := range args {
		tls = tls || a == "--mysql-ssl=on"
		ca = ca || strings.HasPrefix(a, "--mysql-ssl-ca=")
	}
	if tls && !ca {
		return []string{sysbenchSkipVerifyEnv}
	}
	return nil
}

// setBenchmarkFailure records the outcome of a benchmark launched by the API: a failure is
// WARN0270 on the cluster until a benchmark runs through (checkBenchmarkState).
func (cluster *Cluster) setBenchmarkFailure(err error) {
	if errors.Is(err, errSysbenchStopped) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Benchmark stopped by an operator: %s", err)
		err = nil // a stop is not a failure
	}
	if err == nil {
		cluster.benchmarkFailure.Store("")
		return
	}
	cluster.benchmarkFailure.Store(time.Now().Format(time.RFC3339) + ": " + err.Error())
}

// checkBenchmarkState, every tick: WARN0270 while the last benchmark failed.
func (cluster *Cluster) checkBenchmarkState() {
	if failure, _ := cluster.benchmarkFailure.Load().(string); failure != "" {
		cluster.SetState("WARN0270", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0270"], failure), ErrFrom: "BENCH"})
	}
}

// postgresServer returns a PostgreSQL server of the cluster (the master when known), nil
// when the cluster is not PostgreSQL.
func (cluster *Cluster) postgresServer() *ServerMonitor {
	if m := cluster.GetMaster(); m != nil && m.IsPostgreSQLHost() {
		return m
	}
	for _, s := range cluster.Servers {
		if s != nil && s.IsPostgreSQLHost() {
			return s
		}
	}
	return nil
}
