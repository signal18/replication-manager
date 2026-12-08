// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Claims and conflicts (CONFIGURATOR_TYPES.md section 4): a consumer ensures its tag; an exclusive tag
// held by another consumer is refused, never swapped; a consumer replaces its own; a tag in force
// nobody claimed is the user's; a drop is refused while another consumer claims the tag.
func TestTypeTagClaims(t *testing.T) {
	var c Configurator
	if changed, err := c.EnsureTag(TypeManticore, "columnar", "index:sales"); err != nil || !changed || !c.HaveTag(TypeManticore, "columnar") {
		t.Fatalf("ensure: %v %v", changed, err)
	}
	if changed, err := c.EnsureTag(TypeManticore, "columnar", "index:orders"); err != nil || changed {
		t.Fatalf("a second claim of the same tag changes nothing: %v %v", changed, err)
	}
	_, err := c.EnsureTag(TypeManticore, "rowwise", "index:events")
	var conflict *TagConflict
	if !errors.As(err, &conflict) || conflict.Holding != "columnar" || !strings.Contains(conflict.Holders, "index:sales") || c.HaveTag(TypeManticore, "rowwise") {
		t.Fatalf("an exclusive tag held by others is refused: %v %v", err, c.Tags(TypeManticore))
	}
	if err := c.CanDropTag(TypeManticore, "columnar", ClaimUser); err == nil || !strings.Contains(err.Error(), "index:orders") {
		t.Fatalf("a drop of a claimed tag is refused naming its consumers: %v", err)
	}
	c.ReleaseTag(TypeManticore, "columnar", "index:orders")
	if _, err := c.EnsureTag(TypeManticore, "rowwise", "index:sales"); err != nil || !c.HaveTag(TypeManticore, "rowwise") || c.HaveTag(TypeManticore, "columnar") {
		t.Fatalf("a consumer replaces its own exclusive tag: %v %v", err, c.Tags(TypeManticore))
	}
	// a tag from the configuration, unclaimed, is the user's
	var u Configurator
	u.SetTags(TypeManticore, []string{"columnar"})
	if _, err := u.EnsureTag(TypeManticore, "rowwise", "index:x"); !errors.As(err, &conflict) || conflict.Holders != ClaimUser {
		t.Fatalf("the user's tag holds: %v", err)
	}
	if err := u.CanDropTag(TypeManticore, "columnar", ClaimUser); err != nil {
		t.Fatalf("the user drops their own: %v", err)
	}
}

// The accept flow of an app type (CONFIGURATOR_TYPES.md 2c): a new pull copy is pending for its
// type only (WARN0168 names it), the accept of that type takes it and leaves the others; in approval
// mode the accepted copy on disk wins over a newer moduleset until it is accepted.
func TestTypeComplianceAccept(t *testing.T) {
	data, work := t.TempDir(), t.TempDir()
	c := Configurator{PluginDataDir: data, WorkingDir: work}
	for _, typ := range []string{TypePHP, TypeClickHouse} {
		if _, err := c.EnsureModule(typ); err != nil {
			t.Fatal(err)
		}
	}
	if c.CheckComplianceUpdate(data) {
		t.Fatalf("nothing pending at start: %s", c.ComplianceCRCSummary(true))
	}
	b, _ := json.Marshal(c.Module(TypePHP).Compliance)
	newer := strings.Replace(string(b), "pm.max_requests = 500", "pm.max_requests = 600", 1)
	if err := os.WriteFile(filepath.Join(data, moduleFile(TypePHP)), []byte(newer), 0644); err != nil {
		t.Fatal(err)
	}
	if !c.CheckComplianceUpdate(data) || c.Module(TypePHP).PendingCRC == 0 || c.Module(TypeClickHouse).PendingCRC != 0 {
		t.Fatalf("php pending only: %s", c.ComplianceCRCSummary(true))
	}
	if !strings.Contains(c.ComplianceCRCSummary(true), "php") || strings.Contains(c.ComplianceCRCSummary(true), "clickhouse") {
		t.Fatalf("summary %q", c.ComplianceCRCSummary(true))
	}
	if err := c.AcceptComplianceUpdate(data, TypeClickHouse); err != nil || c.Module(TypePHP).PendingCRC == 0 {
		t.Fatalf("the accept of another type leaves php pending: %v", err)
	}
	if err := c.AcceptComplianceUpdate(data, TypePHP); err != nil || c.HasPendingComplianceUpdate() || c.Module(TypePHP).Source != "pull" {
		t.Fatalf("php accepted: %v %s", err, c.ComplianceCRCSummary(true))
	}
	if _, err := os.Stat(filepath.Join(work, acceptedFile(TypePHP))); err != nil {
		t.Fatalf("the accepted copy is kept: %v", err)
	}
	if err := c.AcceptComplianceUpdate(data, TypeKafka); err == nil {
		t.Fatal("a type the cluster does not have is refused")
	}
	// approval mode, a new configurator: the accepted copy wins, the pull copy is pending
	os.WriteFile(filepath.Join(data, moduleFile(TypePHP)), []byte(strings.Replace(newer, "pm.max_requests = 600", "pm.max_requests = 700", 1)), 0644)
	again := Configurator{PluginDataDir: data, WorkingDir: work}
	m, err := again.EnsureModule(TypePHP)
	if err != nil || m.Source != "accepted" {
		t.Fatalf("the accepted copy wins in approval mode: %v %v", m.Source, err)
	}
	if !again.CheckComplianceUpdate(data) {
		t.Fatal("the newer pull copy waits for its accept")
	}
}
