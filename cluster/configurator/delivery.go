// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"errors"
	"fmt"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
)

// The delivery of a service (SERVICE_DESCRIPTION.md section 8): the configuration content is the
// configurator's archive, the same on every backend; what brings it onto the machine is a delivery
// artefact the configurator serves, attached to the product, and chosen by one selection
// (SelectDelivery) from the repository, the orchestrator's delivery kind, the host's OS family and
// the product version. The orchestrator runs what it gets: over SSH on-premise and on a VM
// (RunHostBootstrap), image and init container on OpenSVC and Kubernetes, the software release on
// SlapOS.

// Product is the product a delivery artefact belongs to: the name its monitor plugin or its proxy
// type gives it (mariadb, haproxy, redis).
type Product string

const (
	// ProductMariaDB is the database server's: every database server takes the mariadb host
	// bootstrap today, MySQL's included.
	ProductMariaDB  Product = "mariadb"
	ProductMySQL    Product = "mysql"
	ProductProxySQL Product = Product(config.ConstProxySqlproxy)
	ProductHaproxy  Product = Product(config.ConstProxyHaproxy)
)

// OsFamily is the family of the host's OS, the one of the image catalogue's distribution
// (config.DistributionOsFamily): debian (apt) or redhat (yum, the rpm database tag).
type OsFamily string

const (
	OsFamilyDebian OsFamily = "debian"
	OsFamilyRedhat OsFamily = "redhat"
)

// ErrNotDelivered: the configurator has no artefact of the product for the delivery asked (an
// application product has no host bootstrap; an image or a software release is not a host
// artefact).
var ErrNotDelivered = errors.New("not delivered on this backend")

// DeliveryRequest is the four inputs of the selection, for one product.
type DeliveryRequest struct {
	Product Product
	// Kind is the orchestrator's delivery kind (OrchestratorTraits.Delivery): DeliveryNone (the
	// product already on the host, on-premise), DeliveryPackages (OS packages from a repository, a
	// VM), DeliveryTarball (a binary package), DeliveryImage, DeliverySoftwareRelease. Empty: the
	// orchestrator does not say, a host one.
	Kind orchestrators.DeliveryKind
	// OsFamily is the host's OS family; empty when the orchestrator does not tell it.
	OsFamily OsFamily
	// Repository is the product's repository for that OS family (the image catalogue's
	// distribution), nil when there is none.
	Repository *config.DistributionOsFamily
	// Version is the product version the configurator chose, empty when not known.
	Version string
}

// hostArtefacts are the products with a host bootstrap under static/configurator/onpremise, per
// directory: repository/<os family>/<product>, package/linux/<product> (the binary package, OS
// independent). One bootstrap per product and directory, whatever the repository and the version.
var hostArtefacts = map[string][]Product{
	"repository/debian": {ProductMariaDB, ProductMySQL, ProductProxySQL, ProductHaproxy},
	"repository/redhat": {ProductMariaDB, ProductProxySQL, ProductHaproxy},
	"package/linux":     {ProductMariaDB, ProductProxySQL, ProductHaproxy},
}

// SelectDelivery is the delivery artefact of r: for a host delivery, the directory of the
// product's bootstrap under static/configurator/onpremise (its bootstrap, start and upgrade
// scripts), the binary package's for DeliveryTarball, else the repository one of the OS family
// (debian when not told). It returns ErrNotDelivered for a product without that artefact and for a
// delivery that is not a host one: the image and the software release are the orchestrator's
// description's (prov_describe.go), not a host artefact.
func SelectDelivery(r DeliveryRequest) (string, error) {
	var dir string
	switch r.Kind {
	case orchestrators.DeliveryTarball:
		dir = "package/linux"
	case "", orchestrators.DeliveryNone, orchestrators.DeliveryPackages:
		os := r.OsFamily
		if os == "" {
			os = OsFamilyDebian
		}
		dir = "repository/" + string(os)
	default:
		return "", fmt.Errorf("%w: %s by %s has no host bootstrap", ErrNotDelivered, r.Product, r.Kind)
	}
	for _, p := range hostArtefacts[dir] {
		if p == r.Product {
			return dir + "/" + string(p), nil
		}
	}
	return "", fmt.Errorf("%w: no host bootstrap of %s under %s", ErrNotDelivered, r.Product, dir)
}

// HostDelivery is the request of product for a host delivery of kind (the orchestrator's): the
// database tags fill what the orchestrator does not tell, as before the selection: the rpm tag
// gives the redhat family, the package tag the binary package over a repository one.
func (configurator *Configurator) HostDelivery(product Product, kind orchestrators.DeliveryKind) DeliveryRequest {
	r := DeliveryRequest{Product: product, Kind: kind, OsFamily: OsFamilyDebian}
	if configurator.HaveTag(TypeDB, "rpm") {
		r.OsFamily = OsFamilyRedhat
	}
	if configurator.HaveTag(TypeDB, "package") &&
		(r.Kind == "" || r.Kind == orchestrators.DeliveryNone || r.Kind == orchestrators.DeliveryPackages) {
		r.Kind = orchestrators.DeliveryTarball
	}
	if product == ProductMariaDB || product == ProductMySQL {
		r.Repository = configurator.GetActiveDBOsFamily()
	}
	return r
}

// dbScriptURL is the URL of a database server's host script (start, upgrade) under the
// configurator's on-premise tree. These two have always taken the rpm tag over the package one
// (the bootstrap the reverse, HostDelivery): kept as it is.
func (configurator *Configurator) dbScriptURL(script string) string {
	r := configurator.HostDelivery(ProductMariaDB, "")
	if r.OsFamily == OsFamilyRedhat {
		r.Kind = orchestrators.DeliveryPackages
	}
	dir, err := SelectDelivery(r)
	if err != nil {
		// cannot happen: the mariadb bootstrap exists in every directory
		dir = "repository/debian/" + string(ProductMariaDB)
	}
	return configurator.ClusterConfig.HttpRoot + "/static/configurator/onpremise/" + dir + "/" + script
}
