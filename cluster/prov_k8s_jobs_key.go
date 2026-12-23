// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"fmt"

	"k8s.io/client-go/kubernetes"

	"github.com/signal18/replication-manager/config/credstore"
)

// k8sPublishJobsKey writes the jobs key into the cluster's Secret before a Deployment maps it, so that no Pod is ever
// created with a volume item the Secret does not hold. Through the Secret's store writer: an unchanged value is not
// written again and a changed one keeps the superseded value in JOBS_API_KEY_OLD. The key is derived, so it is not
// reported to the credential stores. Nothing without a persistent key. The value is never logged (F10).
func (cluster *Cluster) k8sPublishJobsKey(client kubernetes.Interface) error {
	key := cluster.GetJobsKey()
	if key == "" {
		return nil
	}
	if _, err := cluster.k8sStore().writeWith(context.TODO(), client, []credstore.StoreItem{{
		Entry: orchestratorStoreEntry, Key: k8sSecretKeyJobsKey, Version: cluster.selfVersion(key),
	}}, cluster.storeTimeout()); err != nil {
		return fmt.Errorf("publish the jobs key: %w", err)
	}
	return nil
}
