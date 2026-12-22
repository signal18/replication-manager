// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/signal18/replication-manager/share"
)

// The distribution of a product is the part of its image catalogue entry (repos.json, DockerRepo)
// that says how to install it outside a container: its package repositories per OS family and its
// deploy methods. It is optional: an entry without it is an image only. The shape is the one of
// the former plugins/data/db_distributions.json, which a back office still pushes to the binaries
// that read it (doc/implementation/config/IMAGE_CATALOG_DISTRIBUTION.md).

// DistributionOsFamily is the package repository of a product for one OS family.
// Selected by tag: "rpm" -> yum, default (empty filter) -> apt/debian.
type DistributionOsFamily struct {
	Filter      string   `json:"filter"`
	RepoType    string   `json:"repo_type"` // apt, yum
	RepoBaseURL string   `json:"repo_base_url"`
	RepoKeyURL  string   `json:"repo_key_url"`
	Codenames   []string `json:"codenames,omitempty"`   // Debian/Ubuntu codenames
	OsVersions  []string `json:"os_versions,omitempty"` // RHEL versions (8, 9)
	URLPattern  string   `json:"url_pattern"`           // template: {repo_base_url}/{major_minor}/{os_id}
}

// DistributionDeployMethod is one way to install a product.
// Selected by tag: "docker" -> container image, "package" -> tarball, default -> OS repository.
type DistributionDeployMethod struct {
	Filter         string `json:"filter"`
	Type           string `json:"type"`                       // docker, tarball, repository
	Image          string `json:"image,omitempty"`            // Docker image name (docker only)
	TarballBaseURL string `json:"tarball_base_url,omitempty"` // download URL base (tarball only)
	Comment        string `json:"comment,omitempty"`
}

// Distribution has two orthogonal axes: the OS family (where to get the packages) and the deploy
// method (how to install).
type Distribution struct {
	OsFamilies    []DistributionOsFamily     `json:"os_families"`
	DeployMethods []DistributionDeployMethod `json:"deploy_methods"`
}

// legacyDistributionFile is the distribution file a back office pushed before the catalogue held
// the distributions; it describes MariaDB only.
const legacyDistributionFile = "db_distributions.json"

// ErrNoDistribution: no source has a distribution for the product.
var ErrNoDistribution = errors.New("no distribution in the image catalogue")

// LoadDistribution returns the distribution of a product (its repos.json entry name), from the
// first source that has one:
//  1. the catalogue the back office pushed, pluginDataDir/repos.json;
//  2. for MariaDB, pluginDataDir/db_distributions.json, the file a back office pushes for the
//     binaries that came before (an older back office, a pull repo not updated yet);
//  3. the catalogue embedded in the binary (share/repo/repos.json).
//
// source names the one used ("repos.json", "db_distributions.json", "embedded"). A source that
// is absent or has no distribution for the product is passed over; one that is present but does
// not parse is passed over too and listed in skipped, for the caller to log. Step 2 stays for
// good (doc/implementation/config/IMAGE_CATALOG_DISTRIBUTION.md).
func LoadDistribution(pluginDataDir, product string) (d *Distribution, source string, skipped []error, err error) {
	if pluginDataDir != "" {
		f := filepath.Join(pluginDataDir, "repos.json")
		if data, rerr := os.ReadFile(f); rerr == nil && len(data) > 0 {
			d, perr := catalogDistribution(data, product)
			if perr != nil {
				skipped = append(skipped, fmt.Errorf("%s: %w", f, perr))
			} else if d != nil {
				return d, "repos.json", skipped, nil
			}
		}
		if product == "mariadb" {
			f := filepath.Join(pluginDataDir, legacyDistributionFile)
			if data, rerr := os.ReadFile(f); rerr == nil && len(data) > 0 {
				var d Distribution
				if perr := json.Unmarshal(data, &d); perr != nil {
					skipped = append(skipped, fmt.Errorf("%s: %w", f, perr))
				} else {
					return &d, legacyDistributionFile, skipped, nil
				}
			}
		}
	}
	data, err := share.EmbededDbModuleFS.ReadFile("repo/repos.json")
	if err != nil {
		return nil, "", skipped, err
	}
	d, err = catalogDistribution(data, product)
	if err != nil {
		return nil, "", skipped, err
	}
	if d == nil {
		return nil, "", skipped, fmt.Errorf("%w for %s", ErrNoDistribution, product)
	}
	return d, "embedded", skipped, nil
}

// catalogDistribution is the distribution of a product in a repos.json, nil when the product
// has none. Only the names and the blocks are decoded, never the tags.
func catalogDistribution(data []byte, product string) (*Distribution, error) {
	var repos struct {
		Repos []struct {
			Name         string        `json:"name"`
			Distribution *Distribution `json:"distribution"`
		} `json:"repos"`
	}
	if err := json.Unmarshal(data, &repos); err != nil {
		return nil, err
	}
	for i := range repos.Repos {
		if repos.Repos[i].Name == product && repos.Repos[i].Distribution != nil {
			return repos.Repos[i].Distribution, nil
		}
	}
	return nil, nil
}

// GetOsFamily returns the OS family matching the active tags.
// "rpm" tag -> yum family, default (empty filter) -> apt/debian.
func (d *Distribution) GetOsFamily(haveTag func(string) bool) *DistributionOsFamily {
	if d == nil {
		return nil
	}
	var defaultFamily *DistributionOsFamily
	for i := range d.OsFamilies {
		fam := &d.OsFamilies[i]
		if fam.Filter == "" {
			defaultFamily = fam
			continue
		}
		if haveTag(fam.Filter) {
			return fam
		}
	}
	return defaultFamily
}

// GetDeployMethod returns the deploy method matching the active tags.
// "docker" -> docker, "package" -> tarball, default (empty filter) -> repository.
func (d *Distribution) GetDeployMethod(haveTag func(string) bool) *DistributionDeployMethod {
	if d == nil {
		return nil
	}
	var defaultMethod *DistributionDeployMethod
	for i := range d.DeployMethods {
		m := &d.DeployMethods[i]
		if m.Filter == "" {
			defaultMethod = m
			continue
		}
		if haveTag(m.Filter) {
			return m
		}
	}
	return defaultMethod
}

// GetDeployMethodByType returns a deploy method by its type name (docker, tarball, repository).
func (d *Distribution) GetDeployMethodByType(typeName string) *DistributionDeployMethod {
	if d == nil {
		return nil
	}
	for i := range d.DeployMethods {
		if d.DeployMethods[i].Type == typeName {
			return &d.DeployMethods[i]
		}
	}
	return nil
}

// ResolveRepoURL builds the full repository URL for a given version.
// majorMinor is e.g. "11.8", osID is e.g. "debian", osVersion is e.g. "bookworm" or "9".
func (f *DistributionOsFamily) ResolveRepoURL(majorMinor, osID, osVersion string) string {
	if f.URLPattern != "" {
		url := f.URLPattern
		url = strings.ReplaceAll(url, "{repo_base_url}", f.RepoBaseURL)
		url = strings.ReplaceAll(url, "{major_minor}", majorMinor)
		url = strings.ReplaceAll(url, "{os_id}", osID)
		url = strings.ReplaceAll(url, "{os_version}", osVersion)
		return url
	}
	return f.RepoBaseURL + "/" + majorMinor
}
