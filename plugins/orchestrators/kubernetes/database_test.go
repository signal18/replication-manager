// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package kubernetes

import (
	"testing"

	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// the layout a PVC carries (moved from the cluster package: no cluster needed)
func TestK8SPVCLayoutOf(t *testing.T) {
	mk := func(a map[string]string) *apiv1.PersistentVolumeClaim {
		return &apiv1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "x", Annotations: a}}
	}
	if l, err := PVCLayoutOf(mk(nil)); err != nil || l != LayoutLegacy {
		t.Errorf("no annotation: %v, %v; want legacy", l, err)
	}
	if l, err := PVCLayoutOf(mk(map[string]string{"other": "v"})); err != nil || l != LayoutLegacy {
		t.Errorf("unrelated annotation: %v, %v; want legacy", l, err)
	}
	if l, err := PVCLayoutOf(mk(map[string]string{PVCLayoutAnnotation: "service-dirs-v1"})); err != nil || l != LayoutServiceDirs {
		t.Errorf("service-dirs-v1: %v, %v; want service-dirs", l, err)
	}
	if _, err := PVCLayoutOf(mk(map[string]string{PVCLayoutAnnotation: "service-dirs-v2"})); err == nil {
		t.Error("an unknown layout value must be refused, not rendered as a known one")
	}
}
