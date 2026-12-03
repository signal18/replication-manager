// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package gtid

import "testing"

func TestGtid(t *testing.T) {
	gtid := "0-1-100,1-2-101"
	list := NewList(gtid)
	domains := list.GetDomainIDs()
	if domains[0] != 0 || domains[1] != 1 {
		t.Error("Domains should be {0,1}")
	}
	servers := list.GetServerIDs()
	if servers[0] != 1 || servers[1] != 2 {
		t.Error("Servers should be {1,2}")
	}
	seqnos := list.GetSeqNos()
	if seqnos[0] != 100 || seqnos[1] != 101 {
		t.Error("Sequences should be {100,101}")
	}
}

func TestEmptyGtid(t *testing.T) {
	gtid := ""
	list := NewList(gtid)
	if len(*list) != 0 {
		t.Error("Expected empty Gtid List slice")
	}
}

func TestEqualGtid(t *testing.T) {
	gtid1 := "16045609-16045609-29,11026797-11026797-147"
	gtid2 := "11026797-11026797-147"
	list1 := NewList(gtid1)
	list2 := NewList(gtid2)
	re := list1.Equal(list2)
	t.Log("Comparison returned ", re)
}

func TestTransactionsBehind(t *testing.T) {
	for _, c := range []struct {
		read, applied string
		want          int64
	}{
		{"0-17963328-1004338", "0-17963328-1000477", 3861},
		{"0-1-10,1-2-50", "0-1-4,1-3-45", 11},
		{"0-1-10", "0-1-10", 0},
		{"0-1-10", "0-1-12", 0},
		{"0-1-10", "", 0},
		{"master.00000001000000920000009F:1690680", "0-1-1", 0},
	} {
		if got := TransactionsBehind(c.read, c.applied); got != c.want {
			t.Errorf("TransactionsBehind(%q, %q) = %d, want %d", c.read, c.applied, got, c.want)
		}
	}
}
