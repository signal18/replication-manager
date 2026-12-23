// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package maxscale

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"

	rmcluster "github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
)

// The collector-API service template (ServiceTemplate) over the container types, file system
// types and modes, recorded from develop before the move out of the cluster package: the moved
// code must render the same bytes, so the golden file never changes.
func TestServiceTemplateGolden(t *testing.T) {
	got := map[string]string{}
	for _, micro := range []string{"docker", "package"} {
		for _, disk := range []string{"directory", "loopback", "zfs", "lvm"} {
			col := opensvc.Collector{ProvProxMicroSrv: micro, ProvFSType: disk, ProvFSPool: "pool1", ProvFSMode: "pod", ProvFSPath: "/srv", ProvNetIface: "eth0", ProvProxNetGateway: "10.0.0.1", ProvProxNetMask: "255.0.0.0", ProvProxDisk: "10g", ProvProxDockerMaxscaleImg: "mariadb/maxscale:2.4.10-1"}
			agent := opensvc.Host{Node_name: "node1"}
			for _, mode := range []string{"pinloki", "legacy"} {
				c := &rmcluster.Cluster{Name: "c1", Conf: &config.Config{MxsMode: mode, ProvCodeApp: "app1", MxsMaxinfoPort: 3309, MxsBinlogPort: 3310, ProvProxDiskType: disk}}
				p := &MaxscaleProxy{Proxy: rmcluster.Proxy{ClusterGroup: c, Type: config.ConstProxyMaxscale, Host: "mxs1", Port: "6603", User: "admin", Pass: "pw", WritePort: 3306, ReadPort: 3307, ReadWritePort: 3308}}
				s, err := p.ServiceTemplate(col, "db1 db2", agent)
				if err != nil {
					t.Fatal(err)
				}
				got[fmt.Sprintf("maxscale/%s/%s/%s", micro, disk, mode)] = s
			}
		}
	}
	b, err := os.ReadFile("testdata/service_template.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]string
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("%d cases, the golden file has %d", len(got), len(want))
	}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("%s:\n got  %q\n want %q", name, got[name], w)
		}
	}
}
