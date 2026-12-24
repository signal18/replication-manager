// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package localhost is the localhost orchestrator backend: the services are processes on the
// monitor's own host. A database server is a mysqld started from the configured binaries on the
// configuration the configurator rendered; a proxy runs its own process (the proxy's capability).
// It imports no cluster package: Orchestrator implements the Service (orchestrator.go), and the
// cluster's seam (cluster/orchestrator_seam_localhost.go) gives it its settings, the server's files
// and the handles of the services (doc/implementation/cluster/SERVICE_DESCRIPTION.md section 8).
package localhost

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
)

// Settings are the keys the backend reads, copied at each call.
type Settings struct {
	// BinaryBasedir and ClientBasedir are the server's and the client's binaries
	// (prov-db-binary-basedir, prov-db-client-basedir).
	BinaryBasedir string
	ClientBasedir string
	// GoOS and GoArch name the monitor's host in its node.
	GoOS   string
	GoArch string
}

// Backend is the localhost orchestrator of one cluster.
type Backend struct {
	Settings Settings
	// Log is the orchestrator module's logger.
	Log func(level string, format string, args ...interface{})
}

// Database is what the backend needs of a database server besides its description: its working
// directory (its rendered configuration under init/, its data under var/), its socket, its
// identity and the login the first start creates. The password is written to the server only,
// never logged (F10).
type Database struct {
	Datadir string
	Socket  string
	ID      string
	User    string
	Pass    string
	DSN     string
	// ResetBinaryLogs is the statement that resets the binary logs of the engine's version
	// (RESET MASTER, or RESET BINARY LOGS AND GTIDS from MySQL 8.4).
	ResetBinaryLogs string
}

// Handle is what the backend may do to the database server besides running its process: render
// its configuration, stop it, keep its process, tell the cluster it is gone.
type Handle interface {
	// RenderConfig renders the server's configuration under its working directory.
	RenderConfig()
	// Stop stops the server's managed replication link, then shuts it down with SQL.
	Stop() error
	// SetProcess keeps the process a start launched.
	SetProcess(p *os.Process)
	// Unprovisioned: the server's data is removed.
	Unprovisioned()
}

// Nodes is the monitor's host itself.
func (b *Backend) Nodes() ([]orchestrators.Agent, error) {
	var info runtime.MemStats
	runtime.ReadMemStats(&info)

	name, err := os.Hostname()
	if err != nil {
		name = "127.0.0.1"
	}
	var agent orchestrators.Agent
	agent.Id = "1"
	agent.OsName = b.Settings.GoOS
	agent.OsKernel = b.Settings.GoArch
	agent.CpuCores = int64(runtime.NumCPU())
	agent.CpuFreq = 0
	agent.MemBytes = int64(info.Sys)
	agent.HostName = name
	return []orchestrators.Agent{agent}, nil
}

// FreePort is a free port on the monitor's host.
func (b *Backend) FreePort() (string, error) {
	addr, err := net.ResolveTCPAddr("tcp", "localhost:0")
	if err != nil {
		return "", err
	}
	listener, err := net.ListenTCP("tcp", addr)
	if err != nil {
		return "", err
	}
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	defer listener.Close()
	return port, nil
}

// Unprovision stops the server and removes its working directory.
func (b *Backend) Unprovision(d orchestrators.ServiceDescription, db Database, h Handle) error {
	h.Stop()
	cmd := exec.Command("rm", "-rf", db.Datadir)
	out := &bytes.Buffer{}
	cmd.Stdout = out
	err := cmd.Run()
	if err != nil {
		b.Log(config.LvlErr, "%s", err)
		return err
	}
	b.Log(config.LvlInfo, "Remove datadir done: %s", out.Bytes())
	h.Unprovisioned()
	return nil
}

// version is the lowercase answer of mysqld --version, "" when it cannot run.
func (b *Backend) version() string {
	out := &bytes.Buffer{}
	versionCmd := exec.Command(b.Settings.BinaryBasedir+"/mysqld", "--version")
	versionCmd.Stdout = out

	err := versionCmd.Run()
	if err != nil {
		b.Log(config.LvlInfo, "mysqld version err: %s", out.Bytes())
		b.Log(config.LvlErr, "%s", err)
		return ""
	}
	return strings.ToLower(out.String())
}

// noProcess is the line of a server without an identifier, as before.
func (b *Backend) noProcess(db Database) {
	if db.ID == "" {
		_, err := os.Stat(db.ID)
		if err != nil {
			b.Log("TEST", "Found no os process continue with start ")
		}
	}
}

// Provision makes a fresh datadir from the rendered one, initialises the system tables with the
// engine's own tool, and starts the server a first time to create its login.
func (b *Backend) Provision(d orchestrators.ServiceDescription, db Database, h Handle) error {
	out := &bytes.Buffer{}
	path := db.Datadir + "/var"
	if _, err := os.Stat(path); os.IsNotExist(err) {
		nofile, _ := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0600)
		nofile.Close()
	}
	h.RenderConfig()
	cmd := exec.Command("cp", "-rp", db.Datadir+"/init/data/.", path)
	cmd.Stdout = out
	err := cmd.Run()
	if err != nil {
		b.Log(config.LvlErr, "cp -rp %s %s failed %s ", db.Datadir+"/init/data/.system", path, err)
		b.Log(config.LvlInfo, "init fresh datadir err: %s", out.Bytes())
		return err
	}
	b.Log(config.LvlInfo, "copy datadir done: %s", out.Bytes())

	var sysCmd *exec.Cmd
	err = errors.New("No database version found")
	version := b.version()
	if version == "" {
		return err
	}
	bin := b.Settings.BinaryBasedir
	if strings.Contains(version, "mariadb") {
		sysCmd = exec.Command(b.Settings.ClientBasedir+"/mysql_install_db", "--defaults-file="+db.Datadir+"/init/etc/mysql/my.cnf", "--datadir="+db.Datadir+"/var", "--basedir="+bin+"/../", "--force")
	} else {
		sysCmd = exec.Command(bin+"/mysqld", "--defaults-file="+db.Datadir+"/init/etc/mysql/my.cnf", "--datadir="+db.Datadir+"/var", "--basedir="+bin+"/../", "--initialize", "--initialize-insecure")
	}
	b.Log(config.LvlInfo, "%s", sysCmd.String())
	sysCmd.Stdout = out
	err = sysCmd.Run()
	if err != nil {
		b.Log(config.LvlInfo, "init fresh datadir err: %s", out.Bytes())
		b.Log(config.LvlErr, "%s", err)
		return err
	}

	b.Log(config.LvlInfo, "init fresh datadir done: %s", out.Bytes())
	b.noProcess(db)
	return b.startFirstTime(d, db)
}

// startFirstTime starts the fresh server and creates its login: the database user on every host
// it connects from, with the grant option (the common provisioning creates the replication user
// with it), the anonymous accounts removed, the binary logs reset. The statements are logged with
// the password masked (F10).
func (b *Backend) startFirstTime(d orchestrators.ServiceDescription, db Database) error {
	b.noProcess(db)
	path := db.Datadir + "/var"
	usr, err := user.Current()
	if err != nil {
		b.Log(config.LvlErr, "%s", err)
		return err
	}
	user := usr.Username
	version := b.version()
	if version == "" {
		return errors.New("mysqld --version not found ")
	}
	time.Sleep(time.Millisecond * 2000)
	if strings.Contains(version, "mariadb") {
		user = "root"
	}
	port := d.Database.Port
	mariadbdCmd := exec.Command(b.Settings.BinaryBasedir+"/mysqld", "--defaults-file="+db.Datadir+"/init/etc/mysql/my.cnf", "--port="+port, "--server-id="+port, "--datadir="+path, "--socket="+db.Socket, "--user="+user, "--bind-address=0.0.0.0", "--pid_file="+path+"/"+db.ID+".pid")

	b.Log(config.LvlInfo, "%s %s", mariadbdCmd.Path, mariadbdCmd.Args)

	var out bytes.Buffer
	mariadbdCmd.Stdout = &out

	go func() {
		err = mariadbdCmd.Run()
		if err != nil {
			b.Log(config.LvlErr, "%s ", err)
		}
		fmt.Printf("Command finished with error: %v", err)
	}()
	exitloop := 0
	time.Sleep(time.Millisecond * 4000)
	for exitloop < 30 {
		haveerror := false
		time.Sleep(time.Millisecond * 2000)
		b.Log(config.LvlInfo, "Waiting database first start .. %s", out.String())

		if err != nil {
			b.Log(config.LvlErr, "Can't get replication-manager process user: %s", err)
		}
		dsn := user + ":@unix(" + db.Socket + ")/?timeout=15s"
		conn, err2 := sqlx.Open("mysql", dsn)
		if err2 == nil {
			// one connection: the session settings below (sql_log_bin=0) apply to every statement
			conn.SetMaxOpenConns(1)
		}
		b.Log(config.LvlDbg, "DNS start prov localhost first time : %s\n", dsn)
		if err2 == nil {
			defer conn.Close()
			_, err := conn.Exec("set sql_log_bin=0")
			if err != nil {
				haveerror = true
				b.Log(config.LvlErr, " %s %s ", "set sql_log_bin=0", err)
			}

			_, err = conn.Exec("delete from mysql.user where password='' and user!='mariadb.sys'")
			if err != nil {
				// don't trigger error for mysql 5.7 and mariadb 10.4 that does not have password column
				b.Log(config.LvlWarn, " %s %s ", "delete from mysql.user where password=''", err)
			}
			for _, host := range []string{"localhost", "%", "127.0.0.1"} {
				grant := "grant all on *.* to '" + db.User + "'@'" + host + "' identified by "
				_, err = conn.Exec(grant + "'" + db.Pass + "' WITH GRANT OPTION")
				logged := grant + "'*****' WITH GRANT OPTION"
				if err != nil {
					haveerror = true
					b.Log(config.LvlErr, " %s %s ", logged, err)
				} else {
					b.Log(config.LvlInfo, "%s", logged)
				}
			}
			_, err = conn.Exec("flush privileges")
			if err != nil {
				haveerror = true
				b.Log(config.LvlErr, " %s %s ", "flush privileges", err)
			}
			_, err = conn.Exec(db.ResetBinaryLogs)
			if err != nil {
				haveerror = true
				b.Log(config.LvlErr, " %s %s ", "reset master", err)
			}

			if !haveerror {
				exitloop = 100
			}

		} else {
			b.Log(config.LvlErr, "Database connection to init user  %s ", err2)
		}
		exitloop++

	}
	if exitloop == 101 {
		b.Log(config.LvlInfo, "Database started.")
	} else {
		b.Log(config.LvlInfo, "Database timeout.")
		return errors.New("Failed to start")
	}
	return nil
}

// Start renders the server's configuration and starts its process, then waits for it.
func (b *Backend) Start(d orchestrators.ServiceDescription, db Database, h Handle) error {
	h.RenderConfig()
	b.noProcess(db)
	path := db.Datadir + "/var"
	usr, err := user.Current()
	if err != nil {
		b.Log(config.LvlErr, "%s", err)
		return err
	}
	time.Sleep(time.Millisecond * 2000)
	port := d.Database.Port
	mariadbdCmd := exec.Command(b.Settings.BinaryBasedir+"/mysqld", "--defaults-file="+db.Datadir+"/init/etc/mysql/my.cnf", "--port="+port, "--server-id="+port, "--datadir="+path, "--socket="+db.Socket, "--user="+usr.Username, "--bind-address=0.0.0.0", "--pid_file="+path+"/"+db.ID+".pid")
	b.Log(config.LvlInfo, "%s %s", mariadbdCmd.Path, mariadbdCmd.Args)

	var out bytes.Buffer
	mariadbdCmd.Stdout = &out

	go func() {
		err = mariadbdCmd.Run()
		if err != nil {
			b.Log(config.LvlErr, "%s ", err)
		}
		fmt.Printf("Command finished with error: %v", err)
	}()

	exitloop := 0
	time.Sleep(time.Millisecond * 4000)
	for exitloop < 30 {
		time.Sleep(time.Millisecond * 2000)
		b.Log(config.LvlInfo, "Waiting database startup %d: %s", exitloop, out.String())
		conn, err2 := sqlx.Open("mysql", db.DSN)
		if err2 == nil {
			defer conn.Close()
			exitloop = 100
		} else {
			b.Log(config.LvlErr, "Database connection to init user  %s ", err2)
		}
		exitloop++
	}
	if exitloop == 101 {
		b.Log(config.LvlInfo, "Database started.")
	} else {
		b.Log(config.LvlInfo, "Database timeout.")
		return errors.New("Failed to start")
	}
	h.SetProcess(mariadbdCmd.Process)
	return nil
}
