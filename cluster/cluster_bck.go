// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017 Signal 18 Cloud SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/shirou/gopsutil/disk"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/s3helper"
	"github.com/signal18/replication-manager/utils/splitdump"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/version"
)

var splitDumpTimestampRegex = regexp.MustCompile(`^\d+$`)

// resticSftpRepoRegex matches the restic sftp backend repository syntax,
// sftp:[user@]host:path, e.g. sftp:backup@10.0.0.1:/srv/restic-repo
var resticSftpRepoRegex = regexp.MustCompile(`^sftp:[^:@\s]+(@[^:@\s]+)?:.+$`)

// ValidateResticSftpRepository checks that repoPath matches the
// sftp:[user@]host:/path syntax expected by restic's sftp backend, so a
// malformed value is rejected with a clear error instead of an opaque
// restic failure.
func ValidateResticSftpRepository(repoPath string) error {
	repoPath = strings.TrimSpace(repoPath)
	if !resticSftpRepoRegex.MatchString(repoPath) {
		return config.NewValidationError("backup-restic-local-repository", repoPath, "expected sftp:[user@]host:/path")
	}
	return nil
}

// parseLegacyS3ResticRepo decomposes a legacy restic S3 repository URL of the form
//
//	s3:[scheme://host/]bucket[/prefix...]
//
// into its endpoint, bucket, and raw prefix components. The scheme (http/https) is
// preserved in the returned endpoint. A bare hostname (containing a dot or colon) is
// also returned as the endpoint. bucket-only and bucket/prefix forms produce an empty
// endpoint. The returned prefix is the raw stored value without any cluster suffix;
// callers that need append-cluster behaviour must pass it through buildResticS3RepoSpec.
func parseLegacyS3ResticRepo(rawURL string) (endpoint, bucket, prefix string, err error) {
	if !config.IsS3ResticRepository(rawURL) {
		return "", "", "", fmt.Errorf("not an S3 repository URL: %q", rawURL)
	}
	rest := strings.TrimSpace(strings.TrimPrefix(rawURL, "s3:"))
	if rest == "" {
		return "", "", "", fmt.Errorf("S3 repository URL is empty after s3: prefix")
	}

	// Explicit scheme (https:// or http://).
	if strings.HasPrefix(rest, "https://") || strings.HasPrefix(rest, "http://") {
		schemeSep := strings.Index(rest, "://")
		afterScheme := rest[schemeSep+3:] // "host/bucket[/prefix]"
		slashIdx := strings.Index(afterScheme, "/")
		if slashIdx < 0 {
			return "", "", "", fmt.Errorf("S3 repository URL %q has a scheme and host but no bucket", rawURL)
		}
		endpoint = rest[:schemeSep+3+slashIdx] // "scheme://host"
		rest = afterScheme[slashIdx+1:]        // "bucket[/prefix]"
	} else {
		// No scheme: first path segment is either a bare hostname (contains "." or ":")
		// or the bucket name. This mirrors how restic itself distinguishes the two forms:
		// "s3:s3.amazonaws.com/bucket" vs "s3:bucket/prefix".
		slashIdx := strings.Index(rest, "/")
		if slashIdx >= 0 {
			first := rest[:slashIdx]
			if strings.ContainsAny(first, ".:") {
				endpoint = first
				rest = rest[slashIdx+1:] // "bucket[/prefix]"
			}
			// else: no separating character → rest stays "bucket[/prefix]"
		}
		// no slash → rest is just "bucket"
	}

	// rest is now "bucket[/prefix...]"
	slashIdx := strings.Index(rest, "/")
	if slashIdx < 0 {
		bucket = rest
	} else {
		bucket = rest[:slashIdx]
		prefix = rest[slashIdx+1:]
	}
	bucket = strings.TrimSpace(bucket)
	if bucket == "" {
		return "", "", "", fmt.Errorf("could not extract bucket from S3 repository URL %q", rawURL)
	}
	return endpoint, bucket, prefix, nil
}

func buildResticS3RepoSpec(endpoint, bucket, prefix, clusterName string, appendCluster bool) (string, string) {
	bucket = strings.TrimSpace(bucket)
	prefix = strings.Trim(prefix, "/")
	if appendCluster && shouldAppendClusterNameS3(bucket, prefix, clusterName) {
		if prefix == "" {
			prefix = clusterName
		} else {
			prefix = prefix + "/" + clusterName
		}
	}

	repoPath := ""
	if endpoint != "" {
		endpoint = strings.TrimRight(endpoint, "/")
		repoPath = "s3:" + endpoint + "/" + bucket
	} else {
		repoPath = "s3:" + bucket
	}
	if prefix != "" {
		repoPath += "/" + prefix
	}

	return repoPath, prefix
}

// resticS3Resolution is the output of resolveResticS3: the concrete S3
// configuration that will be used for a given selector mode.
type resticS3Resolution struct {
	Mode         string // ConstResticS3ModeNew or ConstResticS3ModeLegacy (never "auto")
	RepoPath     string // effective s3:... repository path
	Endpoint     string
	Bucket       string
	Prefix       string // effective prefix after append-cluster logic
	AccessKeyID  string
	AccessSecret string
	Region       string
}

// resolveResticS3 applies the backup-restic-s3-mode selector and returns a
// fully-resolved S3 configuration.  auto is promoted to new or legacy based on
// which fields are actually populated.  The returned Mode is always new or
// legacy (never auto).
//
// The cluster parameter may be nil; when non-nil it is only used for the
// resolveResticRepoPolicy call (append-cluster logging).
func resolveResticS3(conf *config.Config, clusterName string, cluster *Cluster) (resticS3Resolution, error) {
	_, appendCluster := resolveResticRepoPolicy(conf, conf.BackupResticLocalRepository, cluster)

	mode := conf.BackupResticS3Mode
	if mode == "" {
		mode = config.ConstResticS3ModeAuto
	}

	if mode == config.ConstResticS3ModeAuto {
		// If a probe-resolved mode was determined at startup, use it directly
		// instead of falling back to presence-based heuristics.
		if cluster != nil && cluster.resolvedS3Mode != "" {
			mode = cluster.resolvedS3Mode
		} else if strings.TrimSpace(conf.BackupResticAwsBucket) != "" {
			mode = config.ConstResticS3ModeNew
		} else if config.IsS3ResticRepository(strings.TrimSpace(conf.BackupResticRepository)) {
			mode = config.ConstResticS3ModeLegacy
		} else {
			return resticS3Resolution{}, fmt.Errorf(
				"S3 configuration error: neither backup-restic-aws-bucket nor a valid backup-restic-repository S3 URL is configured")
		}
	}

	switch mode {
	case config.ConstResticS3ModeNew:
		bucket := strings.TrimSpace(conf.BackupResticAwsBucket)
		if bucket == "" {
			return resticS3Resolution{}, fmt.Errorf(
				"backup-restic-s3-mode=new requires backup-restic-aws-bucket to be set")
		}
		endpoint := strings.TrimSpace(conf.BackupResticAwsEndpoint)
		repoPath, effectivePrefix := buildResticS3RepoSpec(
			endpoint, bucket, conf.BackupResticAwsPrefix, clusterName, appendCluster)
		return resticS3Resolution{
			Mode:         config.ConstResticS3ModeNew,
			RepoPath:     repoPath,
			Endpoint:     endpoint,
			Bucket:       bucket,
			Prefix:       effectivePrefix,
			AccessKeyID:  conf.BackupResticAwsAccessKeyId,
			AccessSecret: conf.GetDecryptedValue("backup-restic-aws-access-secret"),
			Region:       strings.TrimSpace(conf.BackupResticAwsRegion),
		}, nil

	case config.ConstResticS3ModeLegacy:
		legacyURL := strings.TrimSpace(conf.BackupResticRepository)
		if !config.IsS3ResticRepository(legacyURL) {
			return resticS3Resolution{}, fmt.Errorf(
				"backup-restic-s3-mode=legacy requires backup-restic-repository to be a valid S3 URL")
		}
		parsedEndpoint, parsedBucket, parsedPrefix, parseErr := parseLegacyS3ResticRepo(legacyURL)
		if parseErr != nil {
			return resticS3Resolution{}, fmt.Errorf("backup-restic-s3-mode=legacy: %w", parseErr)
		}
		repoPath, effectivePrefix := buildResticS3RepoSpec(
			parsedEndpoint, parsedBucket, parsedPrefix, clusterName, appendCluster)
		return resticS3Resolution{
			Mode:         config.ConstResticS3ModeLegacy,
			RepoPath:     repoPath,
			Endpoint:     parsedEndpoint,
			Bucket:       parsedBucket,
			Prefix:       effectivePrefix,
			AccessKeyID:  conf.BackupResticAwsAccessKeyId,
			AccessSecret: conf.GetDecryptedValue("backup-restic-aws-access-secret"),
			Region:       strings.TrimSpace(conf.BackupResticAwsRegion),
		}, nil

	default:
		return resticS3Resolution{}, fmt.Errorf("unknown backup-restic-s3-mode: %q", mode)
	}
}

func shouldAppendClusterNameS3(bucket, prefix, clusterName string) bool {
	if clusterName == "" {
		return false
	}
	if strings.TrimSpace(bucket) == clusterName {
		return false
	}
	prefix = strings.Trim(prefix, "/")
	if prefix != "" && path.Base(prefix) == clusterName {
		return false
	}
	return true
}

func shouldAppendClusterNameLocal(localRepoPath, clusterName string) bool {
	if clusterName == "" {
		return false
	}
	localRepoPath = strings.TrimSpace(localRepoPath)
	if localRepoPath == "" {
		return true
	}
	return filepath.Base(filepath.Clean(localRepoPath)) != clusterName
}

func (cluster *Cluster) ResticS3EffectivePrefixForInit() (string, bool) {
	if !cluster.Conf.BackupResticAws {
		return "", false
	}
	res, err := resolveResticS3(cluster.Conf, cluster.Name, cluster)
	if err != nil || res.Mode != config.ConstResticS3ModeNew {
		// For legacy mode the prefix is embedded in the URL; skip the init hint.
		return "", false
	}
	_, appendCluster := resolveResticRepoPolicy(cluster.Conf, cluster.Conf.BackupResticLocalRepository, cluster)
	if !appendCluster {
		return "", false
	}
	currentPrefix := strings.Trim(cluster.Conf.BackupResticAwsPrefix, "/")
	if !shouldAppendClusterNameS3(res.Bucket, currentPrefix, cluster.Name) {
		return "", false
	}
	if res.Prefix == "" || res.Prefix == currentPrefix {
		return "", false
	}
	return res.Prefix, true
}

// ResticEnsureBucketResult is the response returned by ResticEnsureS3Bucket.
type ResticEnsureBucketResult struct {
	Bucket   string `json:"bucket"`
	Endpoint string `json:"endpoint,omitempty"`
	Created  bool   `json:"created"`
	Message  string `json:"message"`
}

// ResticEnsureS3Bucket creates the bucket for the cluster's saved Restic S3
// configuration if it does not already exist, and is a no-op success when it
// already exists and is accessible.
//
// The effective S3 target is resolved from the cluster/config layer via
// resolveResticS3, not from ResticManager runtime state, so this works even
// when S3 is not the currently active repository type (e.g. local or sftp is
// active) and even when backup-restic itself is not yet enabled — allowing
// the bucket to be pre-provisioned before turning Restic on.
//
// The cluster argument to resolveResticS3 is deliberately nil: passing the
// live cluster would let auto mode resolve through cluster.resolvedS3Mode,
// the mode cached from the startup S3 probe. That cache is runtime state, not
// config, and it actively works against this endpoint's own purpose — it
// prefers "new" but falls back to "legacy" precisely when the new bucket
// isn't reachable yet (e.g. it doesn't exist), which is the exact moment a
// user clicks this button. Resolving without the cluster keeps this endpoint
// on the same presence-based heuristic the dashboard uses to decide what to
// display/enable, so both sides always agree on the target bucket.
func (cluster *Cluster) ResticEnsureS3Bucket() (ResticEnsureBucketResult, error) {
	res, err := resolveResticS3(cluster.Conf, cluster.Name, nil)
	if err != nil {
		return ResticEnsureBucketResult{}, err
	}
	if res.Bucket == "" {
		return ResticEnsureBucketResult{}, fmt.Errorf("no S3 bucket resolved from the saved restic configuration")
	}

	sessionToken := resticAdditionalEnvSessionToken(cluster.Conf.BackupResticAdditionalEnv, os.Environ())
	client, err := s3helper.NewClient(res.AccessKeyID, res.AccessSecret, sessionToken, res.Region, res.Endpoint)
	if err != nil {
		return ResticEnsureBucketResult{}, err
	}

	created, err := s3helper.EnsureBucket(client, res.Bucket)
	if err != nil {
		return ResticEnsureBucketResult{}, err
	}

	message := "Bucket already exists."
	if created {
		message = "Bucket created."
	}
	return ResticEnsureBucketResult{
		Bucket:   res.Bucket,
		Endpoint: res.Endpoint,
		Created:  created,
		Message:  message,
	}, nil
}

func isWithinParentPath(parent, child string) bool {
	parent = filepath.Clean(parent)
	child = filepath.Clean(child)
	if parent == "" || child == "" {
		return false
	}
	parentAbs, err := filepath.Abs(parent)
	if err == nil {
		parent = parentAbs
	}
	childAbs, err := filepath.Abs(child)
	if err == nil {
		child = childAbs
	}
	if parent == child {
		return true
	}
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && rel != ".."
}

func resolveResticRepoPolicy(conf *config.Config, localRepoPath string, cluster *Cluster) (string, bool) {
	appendCluster := conf.BackupResticRepoAppendCluster
	localRepoPath = strings.TrimSpace(localRepoPath)
	defaultParent := filepath.Clean(filepath.Join(conf.WorkingDir, config.ConstStreamingSubDir, "archive"))
	if localRepoPath != "" && isWithinParentPath(defaultParent, localRepoPath) {
		localRepoPath = ""
	}
	if !appendCluster && localRepoPath == "" {
		if conf.BackupResticAws {
			return localRepoPath, appendCluster
		}
		if cluster != nil {
			cluster.LogModulePrintf(conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
				"backup-restic-repo-append-cluster=false ignored: backup-restic-local-repository is empty or invalid")
		}
		appendCluster = true
	}
	return localRepoPath, appendCluster
}

func splitResticAdditionalEnvTokens(value string) ([]string, error) {
	parts := make([]string, 0)
	var current strings.Builder
	var quote rune
	escaped := false
	hadUnmatched := false
	hadInvalid := false
	seenEquals := false
	justClosedQuote := false

	for _, r := range value {
		if quote != 0 {
			if quote == '"' && !escaped && r == '\\' {
				escaped = true
				current.WriteRune(r)
				continue
			}
			if quote == '"' && escaped {
				current.WriteRune(r)
				escaped = false
				continue
			}
			if r == quote {
				quote = 0
				justClosedQuote = true
			}
			current.WriteRune(r)
			continue
		}

		if justClosedQuote {
			switch r {
			case ',', ' ', '\t', '\n', '\r':
				// ok: delimiter after quoted token
			case '=':
				if seenEquals {
					hadInvalid = true
				}
			default:
				hadInvalid = true
			}
			justClosedQuote = false
			if hadInvalid {
				break
			}
		}

		switch r {
		case '"', '\'':
			quote = r
			current.WriteRune(r)
		case ',', ' ', '\t', '\n', '\r':
			if current.Len() > 0 {
				parts = append(parts, current.String())
				current.Reset()
				seenEquals = false
			}
		case '=':
			seenEquals = true
			current.WriteRune(r)
		default:
			current.WriteRune(r)
		}
	}

	if hadInvalid {
		return nil, errors.New("restic additional env has invalid characters after quoted value")
	}
	if quote != 0 {
		hadUnmatched = true
	}
	if hadUnmatched {
		return nil, errors.New("restic additional env has unmatched quotes")
	}
	if current.Len() > 0 {
		parts = append(parts, current.String())
	}

	return parts, nil
}

func parseResticAdditionalEnvOverrides(raw string) (map[string]string, map[string]struct{}, error) {
	overrides := make(map[string]string)
	allowlist := make(map[string]struct{})

	parts, err := splitResticAdditionalEnvTokens(raw)
	if err != nil {
		return overrides, allowlist, err
	}
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		key, value, hasValue := strings.Cut(trimmed, "=")
		key = strings.TrimSpace(key)
		if unquotedKey, ok := unquoteResticTagLiteral(key); ok {
			key = strings.TrimSpace(unquotedKey)
		}
		if key == "" {
			continue
		}
		allowlist[key] = struct{}{}
		if hasValue {
			value = strings.TrimSpace(value)
			if unquotedValue, ok := unquoteResticTagLiteral(value); ok {
				value = unquotedValue
			}
			overrides[key] = value
		}
	}

	return overrides, allowlist, nil
}

// resticAdditionalEnvSessionToken extracts an optional AWS_SESSION_TOKEN for
// STS/temporary credentials from the same backup-restic-additional-env
// allowlist mechanism filterResticEnv uses for the restic subprocess env, so
// direct S3 API calls (e.g. ResticEnsureS3Bucket) honor the same
// session-token configuration as actual restic invocations. baseEnv mirrors
// filterResticEnv's source of truth (os.Environ()) for the case where the
// token is allowlisted by bare key and expected to come from the server's own
// process environment rather than an inline override value.
func resticAdditionalEnvSessionToken(additionalEnv string, baseEnv []string) string {
	const key = "AWS_SESSION_TOKEN"
	overrides, allowlist, err := parseResticAdditionalEnvOverrides(additionalEnv)
	if err != nil {
		return ""
	}
	if _, ok := allowlist[key]; !ok {
		return ""
	}
	if value, ok := overrides[key]; ok {
		return value
	}
	for _, env := range baseEnv {
		envKey, value, hasValue := strings.Cut(env, "=")
		if hasValue && envKey == key {
			return value
		}
	}
	return ""
}

func ValidateResticAdditionalEnvOverrides(raw string) error {
	_, _, err := parseResticAdditionalEnvOverrides(raw)
	return err
}

func filterResticEnv(cluster *Cluster, baseEnv []string, repoPath, password, cacheDir, awsAccessKey, awsSecretKey, awsRegion, additionalEnv string) []string {
	filtered := make([]string, 0, len(baseEnv)+6)
	overrides, allowlist, err := parseResticAdditionalEnvOverrides(additionalEnv)
	if err != nil {
		if cluster != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Ignoring restic additional env override: %s", err)
		}
		overrides = make(map[string]string)
		allowlist = make(map[string]struct{})
	}
	isS3 := config.IsS3ResticRepository(repoPath)
	defaultRegion := ""
	optionalAwsEnv := make(map[string]string)
	// Reserved env vars cannot be overridden via backup-restic-additional-env.
	// Add any new sensitive env vars here to prevent unintended injection.
	reserved := map[string]struct{}{
		"RESTIC_REPOSITORY":     {},
		"RESTIC_PASSWORD":       {},
		"RESTIC_CACHE_DIR":      {},
		"AWS_ACCESS_KEY_ID":     {},
		"AWS_SECRET_ACCESS_KEY": {},
	}
	for _, env := range baseEnv {
		key, val, hasValue := strings.Cut(env, "=")
		if !hasValue {
			continue
		}
		if key == "AWS_DEFAULT_REGION" {
			defaultRegion = val
		}
		if _, ok := allowlist[key]; ok {
			if _, blocked := reserved[key]; blocked {
				continue
			}
			if strings.HasPrefix(key, "AWS_") && !isS3 {
				continue
			}
			// AWS_DEFAULT_REGION from additional env is ignored for S3 repos; base env is used as fallback.
			if key == "AWS_DEFAULT_REGION" && isS3 {
				continue
			}
			if override, exists := overrides[key]; exists {
				optionalAwsEnv[key] = override
			} else {
				optionalAwsEnv[key] = val
			}
			if key == "AWS_DEFAULT_REGION" && !isS3 {
				defaultRegion = optionalAwsEnv[key]
			}
			continue
		}
		if strings.HasPrefix(key, "RESTIC_") || strings.HasPrefix(key, "AWS_") {
			continue
		}
		filtered = append(filtered, env)
	}

	for key, override := range overrides {
		if _, blocked := reserved[key]; blocked {
			continue
		}
		if strings.HasPrefix(key, "AWS_") && !isS3 {
			continue
		}
		if key == "AWS_DEFAULT_REGION" && isS3 {
			continue
		}
		if _, exists := optionalAwsEnv[key]; exists {
			continue
		}
		optionalAwsEnv[key] = override
		if key == "AWS_DEFAULT_REGION" && !isS3 {
			defaultRegion = override
		}
	}

	filtered = append(filtered, "RESTIC_PASSWORD="+password)
	filtered = append(filtered, "RESTIC_CACHE_DIR="+cacheDir)
	filtered = append(filtered, "RESTIC_REPOSITORY="+repoPath)

	if isS3 {
		filtered = append(filtered, "AWS_ACCESS_KEY_ID="+awsAccessKey)
		filtered = append(filtered, "AWS_SECRET_ACCESS_KEY="+awsSecretKey)
		region := strings.TrimSpace(awsRegion)
		if region == "" {
			region = strings.TrimSpace(defaultRegion)
		}
		if region != "" {
			filtered = append(filtered, "AWS_DEFAULT_REGION="+region)
		}
	}

	for key, value := range optionalAwsEnv {
		if _, blocked := reserved[key]; blocked {
			continue
		}
		if key == "AWS_DEFAULT_REGION" && isS3 {
			continue
		}
		filtered = append(filtered, key+"="+value)
	}

	return filtered
}

func (cluster *Cluster) ResticGetEnv() []string {
	return cluster.resticEnvFor(cluster.Conf)
}

// resticRepoPathFor is the repository conf runs: an S3 URL, an sftp path, or the local path
// after the repository policy (a path inside the default archive folder is the default
// one, the cluster's name appended). It logs nothing and creates nothing.
func (cluster *Cluster) resticRepoPathFor(conf *config.Config) string {
	if conf.BackupResticAws {
		res, err := resolveResticS3(conf, cluster.Name, nil)
		if err != nil {
			return ""
		}
		return res.RepoPath
	}
	localRepoPath, appendCluster := resolveResticRepoPolicy(conf, conf.BackupResticLocalRepository, nil)
	if localRepoPath == "" {
		return filepath.Join(conf.WorkingDir, config.ConstStreamingSubDir, "archive", cluster.Name)
	}
	if appendCluster && shouldAppendClusterNameLocal(localRepoPath, cluster.Name) {
		return filepath.Join(localRepoPath, cluster.Name)
	}
	return localRepoPath
}

// resticEnvFor is the restic environment of conf: the cluster's config, or a copy running
// another archive of its list (config.ConfigForArchive, #2091).
func (cluster *Cluster) resticEnvFor(conf *config.Config) []string {
	cacheDir := conf.WorkingDir + "/" + cluster.Name + "/.cache/restic"
	password := conf.GetDecryptedValue("backup-restic-password")
	repoPath := ""
	accessKeyID := ""
	accessSecret := ""
	region := ""
	if conf.BackupResticAws {
		// the S3 mode the startup probe resolved is the attached archive's only
		probed := cluster
		if conf != cluster.Conf {
			probed = nil
		}
		res, err := resolveResticS3(conf, cluster.Name, probed)
		if err != nil {
			cluster.LogModulePrintf(conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
				"Restic S3 resolution failed: %s", err)
		} else {
			repoPath = res.RepoPath
			accessKeyID = res.AccessKeyID
			accessSecret = res.AccessSecret
			region = res.Region
		}
	} else {
		localRepoPath, appendCluster := resolveResticRepoPolicy(conf, conf.BackupResticLocalRepository, cluster)
		accessKeyID = conf.BackupResticAwsAccessKeyId
		accessSecret = conf.GetDecryptedValue("backup-restic-aws-access-secret")
		region = conf.BackupResticAwsRegion
		if localRepoPath != "" {
			repoPath = localRepoPath
			if appendCluster && shouldAppendClusterNameLocal(repoPath, cluster.Name) {
				repoPath = filepath.Join(repoPath, cluster.Name)
			}
		} else {
			repoPath = filepath.Join(conf.WorkingDir, config.ConstStreamingSubDir, "archive", cluster.Name)
		}
		if !config.IsSftpResticRepository(repoPath) {
			if _, err := os.Stat(repoPath); os.IsNotExist(err) {
				err := os.MkdirAll(repoPath, os.ModePerm)
				if err != nil {
					cluster.LogModulePrintf(conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Create archive directory failed: %s,%s", repoPath, err)
				}
			}
		}
	}

	return filterResticEnv(
		cluster,
		os.Environ(),
		repoPath,
		password,
		cacheDir,
		accessKeyID,
		accessSecret,
		region,
		conf.BackupResticAdditionalEnv,
	)
}

// reloadResticEnvCore updates the restic environment from current configuration.
// When clearBackoff is true, the init error backoff counter is also reset
// (used when credentials/config may have changed). When false (manual check path),
// the backoff state is preserved to avoid resetting throttling unintentionally.
func (cluster *Cluster) reloadResticEnvCore(clearBackoff bool) error {
	if cluster.ResticManager == nil {
		return nil
	}
	var s3Res *resticS3Resolution
	if cluster.Conf.BackupResticAws {
		res, err := resolveResticS3(cluster.Conf, cluster.Name, cluster)
		if err != nil {
			return err // invalid S3 config — leave manager entirely unchanged
		}
		s3Res = &res
	}
	cluster.ResticManager.SetEnv(cluster.ResticGetEnv())
	if s3Res != nil {
		cluster.ResticManager.SetAwsConfig(
			s3Res.AccessKeyID,
			s3Res.AccessSecret,
			s3Res.Region,
			s3Res.Endpoint,
			s3Res.Bucket,
			s3Res.Prefix,
		)
	} else {
		cluster.ResticManager.SetAwsConfig("", "", "", "", "", "")
	}
	if clearBackoff {
		cluster.ResticManager.ClearInitErrorBackoffManual()
	}
	cluster.ResticManager.ClearRepoState()
	cluster.ResticManager.AutoInit = cluster.Conf.BackupResticAutoInit
	return nil
}

func (cluster *Cluster) ReloadResticEnv() error {
	// Invalidate the boot-probe S3 mode cache so that any config change applied
	// through the API is not silently overridden by a stale startup probe result.
	// The startup path calls reloadResticEnvCore directly and is unaffected.
	cluster.resolvedS3Mode = ""
	return cluster.reloadResticEnvCore(true)
}

func (cluster *Cluster) CheckResticInstallation() {
	if cluster.Conf.BackupRestic && cluster.VersionsMap.Get("restic") == nil {
		if err := cluster.RefreshResticVersion(); err != nil {
			cluster.SetState("WARN0121", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0121"], err), ErrFrom: "CLUSTER"})
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Restic version: %s", cluster.VersionsMap.Get("restic").ToString())
		}
	}
}

func (cluster *Cluster) CheckResticErrors() {
	if !cluster.Conf.BackupRestic {
		return
	}

	if cluster.ResticManager == nil {
		cluster.StartResticManager()
	}

	// Keep WARN0095 open persistently without consuming the error so it does not
	// reopen on every monitor cycle. GetInitIssue covers both fresh TaskErrors
	// and lastInitError that persists through backoff periods.
	if err, hasIssue := cluster.ResticManager.GetInitIssue(); hasIssue {
		cluster.SetState("WARN0095", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0095"], err), ErrFrom: "BACKUP"})
		return
	}

	// Transient non-init task errors are one-shot and cleared each cycle.
	for task, err := range cluster.ResticManager.FetchAndClearErrorsExcept(backupmgr.InitTask) {
		switch task {
		case backupmgr.FetchTask:
			cluster.SetState("WARN0093", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0093"], err), ErrFrom: "BACKUP"})
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Restic fetch error: %s", err)
		case backupmgr.PurgeTask:
			cluster.SetState("WARN0094", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0094"], err), ErrFrom: "BACKUP"})
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Restic purge error: %s", err)
		case backupmgr.UnlockTask:
			cluster.SetState("WARN0095", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0095"], err), ErrFrom: "BACKUP"})
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Restic unlock error: %s", err)
		case backupmgr.CopyTask:
			cluster.SetState("WARN0095", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0095"], err), ErrFrom: "BACKUP"})
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Restic repository copy error: %s", err)
		default:
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Unknown restic task error: %s", err)
		}
	}
}

// resticResolveSavedCopySource resolves the cluster's currently stored configuration
// for the given backend type into an effective ResticCopySourceOption. The resolved
// option is frozen in memory before queueing so later config changes cannot alter
// the already-queued task (Guardrail S6). Secrets are never exposed to the caller
// beyond the returned struct (Guardrail S0/S3).
//
// requestedMode must be config.ConstBackupArchiveModeResticLocal or
// config.ConstBackupArchiveModeResticAws. For Local/SFTP, the effective mode in the
// returned option may be upgraded to restic-sftp when the resolved path matches
// SFTP syntax. keyHint is passed through unchanged.
func (cluster *Cluster) resticResolveSavedCopySource(requestedMode, keyHint string) (backupmgr.ResticCopySourceOption, error) {
	return cluster.resticResolveCopySourceFrom(cluster.Conf, requestedMode, keyHint)
}

// resticResolveArchiveCopySource resolves an archive of the list as a copy source (#2091),
// from a config copy running it. The attached archive is the destination, never a source.
func (cluster *Cluster) resticResolveArchiveCopySource(name, keyHint string) (backupmgr.ResticCopySourceOption, error) {
	list, attached := cluster.Conf.ArchiveList()
	if name == attached {
		return backupmgr.ResticCopySourceOption{}, fmt.Errorf("archive %s is the attached archive: the copy goes into it", name)
	}
	for _, a := range list {
		if a.Name != name {
			continue
		}
		mode, ok := config.ArchiveModeForPlugin(a.Plugin)
		if !ok {
			return backupmgr.ResticCopySourceOption{}, fmt.Errorf("archive %s: plugin %s cannot be a copy source", name, a.Plugin)
		}
		if mode == config.ConstBackupArchiveModeResticSftp {
			mode = config.ConstBackupArchiveModeResticLocal // the path tells sftp
		}
		return cluster.resticResolveCopySourceFrom(cluster.Conf.ConfigForArchive(a), mode, keyHint)
	}
	return backupmgr.ResticCopySourceOption{}, fmt.Errorf("unknown archive %s", name)
}

// resticResolveCopySourceFrom resolves the repository conf runs as a copy source.
func (cluster *Cluster) resticResolveCopySourceFrom(conf *config.Config, requestedMode, keyHint string) (backupmgr.ResticCopySourceOption, error) {
	password := conf.GetDecryptedValue("backup-restic-password")
	if password == "" {
		return backupmgr.ResticCopySourceOption{}, fmt.Errorf("saved source config is incomplete: backup-restic-password is empty")
	}

	switch requestedMode {
	case config.ConstBackupArchiveModeResticLocal:
		localRepoPath, appendCluster := resolveResticRepoPolicy(conf, conf.BackupResticLocalRepository, cluster)
		var repoPath string
		if localRepoPath != "" {
			repoPath = localRepoPath
			if appendCluster && shouldAppendClusterNameLocal(repoPath, cluster.Name) {
				repoPath = filepath.Join(repoPath, cluster.Name)
			}
		} else {
			repoPath = filepath.Join(conf.WorkingDir, config.ConstStreamingSubDir, "archive", cluster.Name)
		}
		if repoPath == "" {
			return backupmgr.ResticCopySourceOption{}, fmt.Errorf("saved Local/SFTP source config is incomplete: effective repository path could not be resolved")
		}
		inferredMode := config.ConstBackupArchiveModeResticLocal
		if config.IsSftpResticRepository(repoPath) {
			inferredMode = config.ConstBackupArchiveModeResticSftp
		}
		return backupmgr.ResticCopySourceOption{
			Mode:       inferredMode,
			Repository: repoPath,
			Password:   password,
			KeyHint:    keyHint,
		}, nil

	case config.ConstBackupArchiveModeResticAws:
		// Use the shared S3 resolver so that copy/migration obeys the same
		// backup-restic-s3-mode selector as the active destination (Guardrail M3).
		// We resolve against the stored config directly rather than routing through
		// resolveResticRepoPolicy's BackupResticAws gate, because the operator may
		// have since switched the destination away from AWS while the saved-source
		// preset still points at an S3 repository.  We temporarily override the aws
		// flag to force S3 resolution.
		confCopy := *conf
		confCopy.BackupResticAws = true
		probeCache := cluster
		if conf != cluster.Conf {
			probeCache = nil // the S3 probe cache is the attached archive's
		}
		res, err := resolveResticS3(&confCopy, cluster.Name, probeCache)
		if err != nil {
			return backupmgr.ResticCopySourceOption{}, fmt.Errorf("saved S3 source config is incomplete: %w", err)
		}
		return backupmgr.ResticCopySourceOption{
			Mode:     config.ConstBackupArchiveModeResticAws,
			Password: password,
			KeyHint:  keyHint,
			AWS: &backupmgr.ResticCopySourceAWSOption{
				Endpoint:     res.Endpoint,
				Bucket:       res.Bucket,
				Prefix:       res.Prefix,
				AccessKeyID:  res.AccessKeyID,
				AccessSecret: res.AccessSecret,
				Region:       res.Region,
			},
		}, nil

	default:
		return backupmgr.ResticCopySourceOption{}, fmt.Errorf("saved-source preset is not supported for mode %q: use restic-local or restic-aws", requestedMode)
	}
}

// ResticCopyRepoWithOptions validates and enqueues a repository copy task.
// Static validation (mode, repo string, password, S3 credential mismatch) is
// performed before queueing. One destination-state case is also preflight-checked
// synchronously: init_destination+copy_chunker_params against an already-initialized
// repo (G4). Other destination failures (e.g. corrupt/inaccessible repo) are still
// detected asynchronously inside the worker.
func (cluster *Cluster) ResticCopyRepoWithOptions(opt backupmgr.ResticCopyOption) error {
	if !cluster.Conf.BackupRestic {
		return fmt.Errorf("restic backup is not enabled")
	}

	if cluster.ResticManager == nil {
		cluster.StartResticManager()
	}

	// When use_saved_config=true, resolve the cluster's stored config for the
	// requested backend type into a concrete source option before validation/queueing.
	// Hybrid payloads that mix use_saved_config with inline manual fields are rejected
	// to avoid ambiguous resolution (Guardrail S1/S3).
	if opt.Source.Archive != "" {
		src := opt.Source
		if src.UseSavedConfig || src.Repository != "" || src.Password != "" || src.AWS != nil {
			return fmt.Errorf("archive-source payload is invalid: name the archive only")
		}
		resolved, err := cluster.resticResolveArchiveCopySource(src.Archive, src.KeyHint)
		if err != nil {
			return err
		}
		opt.Source = resolved
	} else if opt.Source.UseSavedConfig {
		src := opt.Source
		hasInline := src.Repository != "" || src.Password != "" || src.AWS != nil
		if hasInline {
			return fmt.Errorf("saved-source payload is invalid: inline repository/password/aws fields are not allowed when use_saved_config=true")
		}
		resolved, err := cluster.resticResolveSavedCopySource(src.Mode, src.KeyHint)
		if err != nil {
			return err
		}
		opt.Source = resolved
	}

	if err := cluster.ResticManager.ValidateCopyOption(opt); err != nil {
		return err
	}

	// G4: applying copy_chunker_params to an already-initialized destination is an
	// error that can be detected synchronously, so reject it here rather than letting
	// it fail silently inside the worker after the HTTP handler has returned 200.
	if opt.InitDestination && opt.CopyChunkerParams {
		result := cluster.ResticManager.ValidateRepoConfigManual()
		if result.Status == backupmgr.ManualCheckStatusOK {
			return fmt.Errorf("destination repository is already initialized; copy_chunker_params cannot be applied to an existing repository")
		}
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlInfo,
		"Queuing restic repository copy from source mode %q", opt.Source.Mode)
	if err := cluster.ResticManager.AddCopyTask(opt); err != nil {
		return err
	}
	return nil
}

func (cluster *Cluster) CheckResticConfigBackup() {
	if !cluster.Conf.BackupRestic {
		return
	}

	if err := cluster.BackupResticConfig(); err != nil {
		cluster.SetState("WARN0145", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0145"], err), ErrFrom: "BACKUP"})
	}
}

// ensureResticManagerBase creates a fresh ResticManager, applies configuration, assigns it
// to cluster.ResticManager, and calls ReloadResticEnv. It has no startup side effects
// (no mount recovery, no unlock/fetch queuing, no auto-init).
func (cluster *Cluster) ensureResticManagerBase() error {
	resticManager := backupmgr.NewResticRepo(cluster.Conf.BackupResticBinaryPath, cluster.MessageChan, config.ConstLogModRestic)
	if err := cluster.Conf.ValidateResticPermissions(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Invalid restic permission config: %s", err)
	}
	resticManager.OnPurgeComplete = cluster.handleResticPurgeComplete
	resticManager.SetPermissions(cluster.Conf.GetResticDirMode(), cluster.Conf.GetResticFileMode())
	resticManager.SetOperationTimeout(cluster.Conf.GetResticTimeout())
	resticManager.SetDumpTimeout(cluster.Conf.GetResticDumpTimeout())
	resticManager.AllowUnsafeMount = cluster.Conf.BackupResticAllowUnsafeMount
	resticManager.MountRecoveryEnabled = cluster.Conf.BackupResticMountRecoveryEnabled
	resticManager.AutoDetectAndDisableMount()
	cluster.ResticManager = resticManager
	return cluster.ReloadResticEnv()
}

// resolveResticS3AutoProbe probes new and legacy S3 candidates in order and
// returns the first usable result.  "Usable" means the probe returned nil
// (repo initialized) or an "initialization required" error (bucket reachable
// but not yet initialized).  Called during StartResticManager when mode is auto
// so the runtime applies the actually-working config instead of guessing from
// field presence alone.
func (cluster *Cluster) resolveResticS3AutoProbe() (resticS3Resolution, error) {
	newConf := *cluster.Conf
	newConf.BackupResticS3Mode = config.ConstResticS3ModeNew
	newRes, newCandErr := resolveResticS3(&newConf, cluster.Name, nil)

	if newCandErr == nil {
		probeErr := cluster.ResticManager.ProbeS3Candidate(
			newRes.Bucket, newRes.Prefix, newRes.Endpoint,
			newRes.AccessKeyID, newRes.AccessSecret, newRes.Region)
		if backupmgr.S3ProbeUsable(probeErr) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlInfo,
				"Restic S3 auto-probe: new config is usable (bucket=%s)", newRes.Bucket)
			return newRes, nil
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlWarn,
			"Restic S3 auto-probe: new config not reachable (%v); trying legacy", probeErr)
	}

	legacyConf := *cluster.Conf
	legacyConf.BackupResticS3Mode = config.ConstResticS3ModeLegacy
	legacyRes, legacyCandErr := resolveResticS3(&legacyConf, cluster.Name, nil)

	if legacyCandErr == nil {
		probeErr := cluster.ResticManager.ProbeS3Candidate(
			legacyRes.Bucket, legacyRes.Prefix, legacyRes.Endpoint,
			legacyRes.AccessKeyID, legacyRes.AccessSecret, legacyRes.Region)
		if backupmgr.S3ProbeUsable(probeErr) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlInfo,
				"Restic S3 auto-probe: legacy config is usable (bucket=%s)", legacyRes.Bucket)
			return legacyRes, nil
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlWarn,
			"Restic S3 auto-probe: legacy config not reachable (%v)", probeErr)
	}

	return resticS3Resolution{}, fmt.Errorf(
		"S3 auto-probe: no usable configuration found (new: %v; legacy: %v)", newCandErr, legacyCandErr)
}

func (cluster *Cluster) StartResticManager() error {
	if !cluster.Conf.BackupRestic {
		return nil
	}

	if err := cluster.ensureResticManagerBase(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlWarn, "Restic env reload failed at startup: %s", err)
	}
	if cluster.ResticManager.RecoverMountStateOnStartup() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlInfo, "Recovered restic mount state on startup")
	}

	// For S3 auto mode, probe both candidates before committing to one so the
	// runtime uses the config that actually works, not just whichever fields
	// happen to be populated (Issue 2 fix).
	if cluster.Conf.BackupResticAws && cluster.Conf.BackupResticS3Mode == config.ConstResticS3ModeAuto {
		if res, err := cluster.resolveResticS3AutoProbe(); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlWarn,
				"Restic S3 auto-probe failed at startup: %s; falling back to presence-based resolution", err)
		} else {
			cluster.resolvedS3Mode = res.Mode
			// Reload env so the manager immediately uses the probe-winning config.
			if err := cluster.reloadResticEnvCore(true); err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlWarn,
					"Restic env reload failed after S3 auto-probe: %s", err)
			}
		}
	}

	// Register the boot-fetch success hook.  FetchRepo() fires it on the very
	// first successful call — regardless of which task path called FetchRepo()
	// (UnlockTask→FetchRepo or an explicit FetchTask).  The hook clears itself
	// after the first invocation (Issue 1 fix).
	if cluster.Conf.BackupResticAws {
		cluster.ResticManager.OnBootFetchSuccess = func() {
			cluster.promoteResticS3ModeOnBootSuccess()
		}
	}

	// the snapshots a restic purge deleted leave the backups recording them, as a forget (#2091)
	cluster.ResticManager.Mutex.Lock()
	cluster.ResticManager.OnSnapshotsPurged = cluster.dropResticSnapshotsFromCatalogue
	cluster.ResticManager.Mutex.Unlock()

	cluster.ResticManager.AddUnlockTask() // Queue unlock first to avoid fetch-before-unlock race on startup.
	go cluster.ResticFetchRepo()
	return nil
}

func (cluster *Cluster) ResticInitRepo(force bool) error {
	return cluster.ResticInitRepoWithOptions(backupmgr.ResticInitOption{Force: force})
}

// promoteResticS3ModeOnBootSuccess is called once when the startup fetch
// succeeds.  It promotes backup-restic-s3-mode from "auto" to the concrete
// mode determined during startup (either from the probe result stored in
// resolvedS3Mode, or from the current resolver as a fallback) and persists
// the change through ConfigManager (Guardrails M1, M2, M4).  The hook clears
// itself so later passive fetches cannot retrigger it.
func (cluster *Cluster) promoteResticS3ModeOnBootSuccess() {
	// Clear the hook first so it cannot fire again.
	if cluster.ResticManager != nil {
		cluster.ResticManager.Mutex.Lock()
		cluster.ResticManager.OnBootFetchSuccess = nil
		cluster.ResticManager.Mutex.Unlock()
	}

	// Only promote when the selector is still "auto".
	if cluster.Conf.BackupResticS3Mode != config.ConstResticS3ModeAuto {
		return
	}

	// Only applies to S3 repositories (Guardrail M2).
	if !cluster.Conf.BackupResticAws {
		return
	}

	// Prefer the mode that was determined by the startup probe; fall back to
	// the presence-based resolver only if no probe was run.
	promoteTo := cluster.resolvedS3Mode
	if promoteTo == "" {
		res, err := resolveResticS3(cluster.Conf, cluster.Name, cluster)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlWarn,
				"Restic S3 boot promotion skipped: could not resolve S3 mode: %s", err)
			return
		}
		promoteTo = res.Mode
	}

	cluster.Conf.BackupResticS3Mode = promoteTo
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlInfo,
		"Restic S3 mode promoted from auto to %q after successful startup fetch", promoteTo)

	if cluster.ConfigManager != nil && cluster.Conf.ConfRewrite {
		cluster.ConfigManager.SaveConfig(cluster, false)
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlInfo,
			"Restic S3 mode resolved to %q in memory; config rewrite is disabled, on-disk value remains auto", promoteTo)
	}
}

// ResticInitRepoWithOptions initializes the cluster's restic repository. For
// S3 repositories, it first attempts to pre-create the bucket via
// ResticEnsureS3Bucket so that init isn't blocked by a missing bucket that the
// user simply hasn't provisioned yet. That pre-check is best-effort: a failure
// is logged, not returned, so restic's own init still runs and surfaces its
// own (more specific) error if the bucket genuinely isn't usable.
func (cluster *Cluster) ResticInitRepoWithOptions(options backupmgr.ResticInitOption) error {
	if !cluster.Conf.BackupRestic {
		return nil
	}

	if cluster.Conf.BackupResticAws {
		if _, err := cluster.ResticEnsureS3Bucket(); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlWarn,
				"Restic S3 bucket pre-check before init failed (continuing; init will report its own error if the bucket is unusable): %s", err)
		}
	}

	if cluster.ResticManager == nil {
		cluster.StartResticManager()
	}

	err := cluster.ResticManager.InitRepoWithOptions(options)
	if err != nil {
		cluster.SetState("WARN0095", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0095"], err), ErrFrom: "BACKUP"})
	}

	return err
}

// ResticWipeRepoWithOptions destroys the contents of the cluster's configured restic repository.
// The repository is left empty and uninitialized; no automatic re-initialization is performed.
func (cluster *Cluster) ResticWipeRepoWithOptions(opt backupmgr.ResticWipeOption) error {
	if !cluster.Conf.BackupRestic {
		return fmt.Errorf("restic backup is not enabled")
	}
	if cluster.ResticManager == nil {
		return fmt.Errorf("restic manager is not initialized")
	}
	return cluster.ResticManager.WipeRepoWithOptions(opt)
}

// ResticWipePreview runs the non-destructive wipe preflight and returns a preview
// describing the effective target and whether the current state permits a wipe.
func (cluster *Cluster) ResticWipePreview() backupmgr.WipePreviewResult {
	if cluster.ResticManager == nil {
		return backupmgr.WipePreviewResult{
			CanWipe: false,
			Message: "restic manager is not initialized",
		}
	}
	return cluster.ResticManager.ComputeWipePreview()
}

func (cluster *Cluster) AddPurgeTask(snapshotID string) error {
	return cluster.ResticPurgeSnapshotWithOptions(snapshotID, true, false)
}

func (cluster *Cluster) ResticPurgeSnapshot(snapshotID string, now bool) error {
	return cluster.ResticPurgeSnapshotWithOptions(snapshotID, now, false)
}

func (cluster *Cluster) ResticPurgeSnapshotWithOptions(snapshotID string, now bool, dryRun bool) error {
	if !cluster.Conf.BackupRestic {
		return fmt.Errorf("Restic backup is not enabled")
	}
	if err := cluster.snapbackPurgeHold(strings.TrimSpace(snapshotID)); err != nil {
		return err
	}

	if cluster.ResticManager == nil {
		cluster.StartResticManager()
	}

	trimmed := strings.TrimSpace(snapshotID)
	if trimmed == "" {
		return fmt.Errorf("Unable to purge single snapshot: snapshot ID is empty")
	}

	cluster.ResticManager.AddPurgeTask(backupmgr.ResticPurgeOption{
		SnapshotID: trimmed,
		Compact:    cluster.Conf.BackupResticPurgePruneCompact,
		Prune:      cluster.Conf.BackupResticPurgePrune,
		PruneOption: backupmgr.ResticPruneOption{
			MaxUnused:           cluster.Conf.BackupResticPurgePruneMaxUnused,
			MaxRepackSize:       cluster.Conf.BackupResticPurgePruneMaxRepackSize,
			RepackCacheableOnly: cluster.Conf.BackupResticPurgePruneRepackCacheableOnly,
			RepackSmall:         cluster.Conf.BackupResticPurgePruneRepackSmall,
			RepackUncompressed:  cluster.Conf.BackupResticPurgePruneRepackUncompressed,
		},
		DryRun: dryRun,
	}, now)
	return nil
}

func (cluster *Cluster) ResticPurgeRepo(now bool) error {
	if !cluster.IsProvisioned() {
		return fmt.Errorf("cluster is not provisioned")
	}

	return cluster.ResticPurgeRepoWithOptions(now, false)
}

// ResticPurgeRepoWithOptions asks the attached archive to apply the cluster's retention
// policy (#2091): the policy is the user's (backup-keep-*), the plugin applies it its own way.
func (cluster *Cluster) ResticPurgeRepoWithOptions(now bool, dryRun bool) error {
	if a, ok := cluster.attachedExternalArchive(); ok {
		return cluster.purgeExternalArchive(a, dryRun)
	}
	if !cluster.Conf.BackupRestic {
		return nil
	}
	rules, policy, err := cluster.attachedArchivePurgePolicies()
	if err == nil && len(rules) == 0 {
		err = policy.Validate()
	}
	if err != nil {
		cluster.SetState("WARN0094", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0094"], err), ErrFrom: "BACKUP"})
		return err
	}
	if len(rules) == 0 && policy.IsEmpty() {
		err := fmt.Errorf("restic purge skipped: no keep-last/keep-within policy configured")
		cluster.SetState("WARN0094", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0094"], err), ErrFrom: "BACKUP"})
		return err
	}
	if name := cluster.Conf.AttachedArchive(); name != "" {
		for _, a := range cluster.Conf.Archives {
			if m, ok := config.ArchivePlugin(a.Plugin); a.Name == name && ok && !m.Can(config.ConstArchiveCapPurge) {
				return fmt.Errorf("archive %s (%s) cannot purge", name, a.Plugin)
			}
		}
	}
	return cluster.resticPurgeWithPolicy(policy, rules, now, dryRun)
}

// attachedArchivePurgePolicies is what the attached archive applies (#2091): its own purge
// policies when it has some, else the cluster's (backup-keep-tag-policies, backup-keep-*).
func (cluster *Cluster) attachedArchivePurgePolicies() ([]config.ArchivePurgeRule, config.ArchivePurgePolicy, error) {
	name := cluster.Conf.AttachedArchive()
	list, _ := cluster.Conf.ArchiveList()
	for i := range list {
		if list[i].Name == name {
			return cluster.Conf.ArchivePurgePolicies(&list[i])
		}
	}
	return cluster.Conf.ArchivePurgePolicies(nil)
}

// resticPurgeWithPolicy is the restic plugins' purge: the policy, applied with the attached
// archive's purge-* settings.
// rules: tagged purge policies, policy being the default one (#2091).
func (cluster *Cluster) resticPurgeWithPolicy(policy config.ArchivePurgePolicy, rules []config.ArchivePurgeRule, now bool, dryRun bool) error {
	if cluster.ResticManager == nil {
		cluster.StartResticManager()
	}

	groupBy := strings.TrimSpace(cluster.Conf.BackupResticPurgeGroupBy)
	if groupBy == "" || strings.EqualFold(groupBy, "default") {
		groupBy = ""
	} else if strings.EqualFold(groupBy, "none") {
		groupBy = "none"
	}

	keepTemplates := parseResticKeepTagTemplates(cluster.Conf.BackupResticPurgeKeepTag, cluster)
	keepValues := map[string]string{
		"tenant":  cluster.Conf.Cloud18GitUser,
		"cluster": cluster.Name,
	}
	keepTags := make([]string, 0, len(keepTemplates))
	for _, template := range keepTemplates {
		rendered, ok := renderResticKeepTagTemplate(template, keepValues, cluster)
		if !ok {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Failed to render restic keep-tag template %q", template)
			continue
		}
		if strings.TrimSpace(rendered) == "" {
			continue
		}
		keepTags = append(keepTags, rendered)
	}

	purgeHosts := splitResticPurgeFilterValues(cluster.Conf.BackupResticPurgeHost)
	purgeTags := parseResticTagFilterValues(cluster.Conf.BackupResticPurgeTag, cluster, "purge")
	purgePaths := filterResticAbsolutePaths(splitResticPurgeFilterValues(cluster.Conf.BackupResticPurgePath), cluster)
	cluster.ResticManager.AddPurgeTask(backupmgr.ResticPurgeOption{
		KeepLast:          policy.KeepLast,
		KeepHourly:        policy.KeepHourly,
		KeepDaily:         policy.KeepDaily,
		KeepWeekly:        policy.KeepWeekly,
		KeepMonthly:       policy.KeepMonthly,
		KeepYearly:        policy.KeepYearly,
		KeepWithin:        policy.KeepWithin,
		KeepWithinHourly:  policy.KeepWithinHourly,
		KeepWithinDaily:   policy.KeepWithinDaily,
		KeepWithinWeekly:  policy.KeepWithinWeekly,
		KeepWithinMonthly: policy.KeepWithinMonthly,
		KeepWithinYearly:  policy.KeepWithinYearly,
		GroupBy:           groupBy,
		Rules:             rules,
		KeepTag:           keepTags,
		Host:              purgeHosts,
		Tag:               purgeTags,
		Path:              purgePaths,
		Compact:           cluster.Conf.BackupResticPurgePruneCompact,
		Prune:             cluster.Conf.BackupResticPurgePrune,
		PruneOption: backupmgr.ResticPruneOption{
			MaxUnused:           cluster.Conf.BackupResticPurgePruneMaxUnused,
			MaxRepackSize:       cluster.Conf.BackupResticPurgePruneMaxRepackSize,
			RepackCacheableOnly: cluster.Conf.BackupResticPurgePruneRepackCacheableOnly,
			RepackSmall:         cluster.Conf.BackupResticPurgePruneRepackSmall,
			RepackUncompressed:  cluster.Conf.BackupResticPurgePruneRepackUncompressed,
		},
		DryRun: dryRun,
	}, now)
	return nil
}

func (cluster *Cluster) ResticFetchRepo() {
	// No need to add wait since it will be checked each monitor loop
	if !cluster.Conf.BackupRestic {
		return
	}

	if cluster.ResticManager == nil {
		cluster.StartResticManager()
	}

	// Do not queue passive fetches when the repo is known to be uninitialized.
	// The WARN0095 warning remains open via CheckResticErrors; fetch resumes
	// after a successful manual check or init.
	if cluster.ResticManager.GetRepoState() == backupmgr.ManualCheckStatusInitRequired {
		return
	}

	// Check if no other fetch task queued
	if !cluster.ResticManager.HasFetchQueue() {
		cluster.ResticManager.AddFetchTask()
	}
}

// ResticCheckConfigManual performs a manual validation of the current restic repository
// configuration. When cluster.ResticManager is nil it is created via ensureResticManagerBase
// (no mount recovery, no unlock/fetch tasks, no auto-init).
// When skipFetch is false and validation succeeds, a fetch task is queued.
// The returned ManualCheckResult includes additive wipe-preview fields (Backend,
// IsS3EmptyPrefix, CanWipe, WipeMessage) so the UI can render the wipe confirmation
// modal from a single call to this endpoint.
func (cluster *Cluster) ResticCheckConfigManual(skipFetch bool) backupmgr.ManualCheckResult {
	if !cluster.Conf.BackupRestic {
		return backupmgr.ManualCheckResult{
			Status:  backupmgr.ManualCheckStatusError,
			Message: "restic backup is not enabled",
		}
	}

	if cluster.ResticManager == nil {
		if err := cluster.ensureResticManagerBase(); err != nil {
			return backupmgr.ManualCheckResult{
				Status:  backupmgr.ManualCheckStatusError,
				Message: fmt.Sprintf("invalid restic configuration: %s", err),
			}
		}
	} else {
		// Refresh env config without clearing backoff: manual check is read-only
		// and should not inadvertently reset init throttling state.
		if err := cluster.reloadResticEnvCore(false); err != nil {
			return backupmgr.ManualCheckResult{
				Status:  backupmgr.ManualCheckStatusError,
				Message: fmt.Sprintf("invalid restic configuration: %s", err),
			}
		}
	}

	result := cluster.ResticManager.ValidateRepoConfigManual()

	// Compute wipe preview BEFORE queuing a fetch: ComputeWipePreview rejects
	// non-empty task queues, so computing it after ResticFetchRepo would make
	// can_wipe=false on a healthy idle repo — a self-blocking race.
	preview := cluster.ResticManager.ComputeWipePreview()
	result.Backend = preview.Backend
	result.IsS3EmptyPrefix = preview.IsS3EmptyPrefix
	result.CanWipe = preview.CanWipe
	result.WipeMessage = preview.Message
	if result.RepoPath == "" {
		result.RepoPath = preview.RepoPath
	}

	if result.Status == backupmgr.ManualCheckStatusOK && !skipFetch {
		cluster.ResticFetchRepo()
		result.FetchQueued = true
		result.Message = "Repository configuration verified. Snapshot refresh queued."
	}

	return result
}

func (cluster *Cluster) BackupResticConfig() error {
	if !cluster.Conf.BackupRestic {
		return nil
	}

	if _, err := os.Stat(filepath.Join(cluster.Conf.WorkingDir, cluster.Name, "restic.config.bak")); err == nil {
		// Backup already exists
		return nil
	}

	repopath := cluster.ResticManager.GetRepoPath()
	if repopath == "" {
		return fmt.Errorf("restic repo path is empty")
	}

	dest := filepath.Join(cluster.Conf.WorkingDir, cluster.Name, "restic.config.bak")
	src := filepath.Join(repopath, "config")

	err := misc.CopyFile(src, dest)
	if err != nil {
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Restic config file backed up to %s", dest)
	return nil
}

func (cluster *Cluster) RestoreResticConfig(force bool) error {
	if !cluster.Conf.BackupRestic {
		return nil
	}

	repopath := cluster.ResticManager.GetRepoPath()
	if repopath == "" {
		return fmt.Errorf("restic repo path is empty")
	}

	_, err := os.Stat(filepath.Join(repopath, "config"))
	if !os.IsNotExist(err) && !force {
		return fmt.Errorf("restic config file already exists in repo path %s", repopath)
	}

	dest := filepath.Join(repopath, "config")
	src := filepath.Join(cluster.Conf.WorkingDir, cluster.Name, "restic.config.bak")

	err = misc.CopyFile(src, dest)
	if err != nil {
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Restic config file restored from %s", src)
	return nil
}

func (cluster *Cluster) ResticUnlockRepo() {
	// No need to add wait since it will be checked each monitor loop
	if !cluster.Conf.BackupRestic {
		return
	}

	if cluster.ResticManager == nil {
		cluster.StartResticManager()
	}

	cluster.ResticManager.AddUnlockTask()

}

func (cluster *Cluster) ResticGetQueue() ([]*backupmgr.ResticTask, error) {
	// No need to add wait since it will be checked each monitor loop
	if !cluster.Conf.BackupRestic {
		return nil, nil
	}

	if cluster.ResticManager == nil {
		cluster.StartResticManager()
	}

	return cluster.ResticManager.TaskQueue, nil
}

func parseResticMountPathTemplates(value string) []string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	parts := strings.Split(trimmed, ",")
	templates := make([]string, 0, len(parts))
	for _, part := range parts {
		candidate := strings.TrimSpace(part)
		if candidate == "" {
			continue
		}
		templates = append(templates, candidate)
	}
	if len(templates) == 0 {
		return nil
	}
	return templates
}

type resticMountDirResolveOptions struct {
	requireAbs         bool
	rejectDotDot       bool
	enforceDefaultBase bool
	logSanitize        bool
}

const resticDefaultMountSubdir = "mount"

type resticMountOptionMeta struct {
	mountDirSource  string
	targetDirSource string
}

func hasDotDotComponent(path string) bool {
	for _, part := range strings.FieldsFunc(path, func(r rune) bool {
		return r == '/' || r == '\\'
	}) {
		if part == ".." {
			return true
		}
	}
	return false
}

func (cluster *Cluster) sanitizeResticMountDir(label, raw string, opts resticMountDirResolveOptions) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%s mount dir is empty", label)
	}
	if opts.rejectDotDot && hasDotDotComponent(trimmed) {
		return "", fmt.Errorf("%s mount dir contains '..' component: %s", label, trimmed)
	}
	cleaned := filepath.Clean(trimmed)
	if opts.requireAbs && !filepath.IsAbs(cleaned) {
		return "", fmt.Errorf("%s mount dir must be absolute: %s", label, cleaned)
	}
	if cleaned != trimmed && opts.logSanitize && cluster != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose,
			config.ConstLogModRestic,
			config.LvlWarn,
			"Sanitized restic mount dir (%s): %s -> %s", label, trimmed, cleaned)
	}
	return cleaned, nil
}

func (cluster *Cluster) resolveResticMountDirFromConfig(opts resticMountDirResolveOptions) (string, string, error) {
	if cluster == nil || cluster.Conf == nil {
		return "", "", fmt.Errorf("cluster config is nil")
	}

	baseDir := filepath.Join(cluster.WorkingDir, resticDefaultMountSubdir) // cluster.WorkingDir already has cluster name
	mountDir := baseDir
	mountDirSource := "default"
	if trimmed := strings.TrimSpace(cluster.Conf.BackupResticMountDir); trimmed != "" {
		mountDirSource = "config"
		if opts.rejectDotDot && hasDotDotComponent(trimmed) {
			return "", mountDirSource, fmt.Errorf("%s mount dir contains '..' component: %s", mountDirSource, trimmed)
		}
		if filepath.IsAbs(trimmed) {
			mountDir = trimmed
		} else {
			mountDir = filepath.Join(baseDir, trimmed)
			cluster.LogModulePrintf(cluster.Conf.Verbose,
				config.ConstLogModRestic,
				config.LvlInfo,
				"Resolved relative restic mount dir from config: %s -> %s (base %s)", trimmed, mountDir, baseDir)
		}
	}

	var err error
	mountDir, err = cluster.sanitizeResticMountDir(mountDirSource, mountDir, opts)
	if err != nil {
		return "", mountDirSource, err
	}
	if opts.enforceDefaultBase && mountDirSource == "default" {
		base := filepath.Clean(filepath.Join(cluster.WorkingDir, resticDefaultMountSubdir))
		// filepath.Rel does not resolve symlinks; callers should avoid untrusted bases.
		rel, relErr := filepath.Rel(base, mountDir)
		if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			mountErr := fmt.Errorf("default mount dir %s escapes base %s", mountDir, base)
			if relErr != nil {
				mountErr = fmt.Errorf("failed to resolve default mount dir %s under base %s: %w", mountDir, base, relErr)
			}
			return "", mountDirSource, mountErr
		}
	}

	return mountDir, mountDirSource, nil
}

// ResolveResticMountDirFromConfig returns the configured restic mount directory and source.
func (cluster *Cluster) ResolveResticMountDirFromConfig() (string, string, error) {
	return cluster.resolveResticMountDirFromConfig(resticMountDirResolveOptions{
		requireAbs:         false,
		rejectDotDot:       false,
		enforceDefaultBase: false,
		logSanitize:        false,
	})
}

// ResolveResticMountDirFromConfigStrict enforces extra safety for API usage.
func (cluster *Cluster) ResolveResticMountDirFromConfigStrict() (string, string, error) {
	return cluster.resolveResticMountDirFromConfig(resticMountDirResolveOptions{
		requireAbs:         false,
		rejectDotDot:       true,
		enforceDefaultBase: true,
		logSanitize:        true,
	})
}

func resticLogSnapshotID(cluster *Cluster, snapshotID string) string {
	trimmed := strings.TrimSpace(snapshotID)
	if trimmed == "" {
		return ""
	}
	if trimmed == "latest" {
		return trimmed
	}
	if cluster != nil && cluster.ResticManager != nil {
		snap := cluster.ResticManager.GetSnapshot(trimmed)
		if snap != nil {
			shortID := strings.TrimSpace(snap.ShortId)
			if shortID != "" {
				return shortID
			}
		}
	}
	if len(trimmed) > 8 {
		return trimmed[:8]
	}
	return trimmed
}

// getSnapshotSizeBytes returns the snapshot size (in bytes) when backup metadata is available.
func getSnapshotSizeBytes(cluster *Cluster, snapshotID string) (uint64, bool) {
	if cluster == nil || cluster.BackupMetaMap == nil || strings.TrimSpace(snapshotID) == "" {
		return 0, false
	}
	var selected *backupmgr.BackupMetadata
	cluster.BackupMetaMap.Range(func(_, value any) bool {
		meta, ok := value.(*backupmgr.BackupMetadata)
		if !ok || meta == nil {
			return true
		}
		if !meta.HoldsSnapshot(snapshotID) {
			return true
		}
		if selected == nil {
			selected = meta
			return true
		}
		if selected.EndTime.IsZero() && !meta.EndTime.IsZero() {
			selected = meta
			return true
		}
		if meta.EndTime.After(selected.EndTime) {
			selected = meta
			return true
		}
		if meta.EndTime.Equal(selected.EndTime) && meta.StartTime.After(selected.StartTime) {
			selected = meta
		}
		return true
	})
	if selected == nil || selected.Size <= 0 {
		return 0, false
	}
	return uint64(selected.Size), true
}

func (cluster *Cluster) parseResticMountOptionsFromConfig() (backupmgr.ResticMountOption, resticMountOptionMeta, error) {
	var mountOpt backupmgr.ResticMountOption
	var meta resticMountOptionMeta
	if cluster == nil || cluster.Conf == nil {
		return mountOpt, meta, fmt.Errorf("cluster config is nil")
	}

	mountDir, mountDirSource, err := cluster.resolveResticMountDirFromConfig(resticMountDirResolveOptions{
		requireAbs:         false,
		rejectDotDot:       false,
		enforceDefaultBase: false,
		logSanitize:        false,
	})
	if err != nil {
		return mountOpt, meta, err
	}
	meta.mountDirSource = mountDirSource

	targetDir := strings.TrimSpace(cluster.Conf.BackupResticMountTargetDir)
	targetDirSource := "default"
	if targetDir == "" {
		targetDir = mountDir
	} else {
		targetDirSource = "config"
	}
	meta.targetDirSource = targetDirSource

	mountOpt = backupmgr.NewResticMountOption(targetDir)
	mountOpt.AllowOther = cluster.Conf.BackupResticMountAllowOther
	mountOpt.NoDefaultPermissions = cluster.Conf.BackupResticMountNoDefaultPermissions
	mountOpt.OwnerRoot = cluster.Conf.BackupResticMountOwnerRoot
	mountOpt.NoLock = cluster.Conf.BackupResticMountNoLock
	mountOpt.Verbose = cluster.Conf.BackupResticMountVerbose
	mountOpt.Quiet = cluster.Conf.BackupResticMountQuiet
	mountOpt.Host = splitResticPurgeFilterValues(cluster.Conf.BackupResticMountHost)
	mountOpt.Tag = parseResticTagFilterValues(cluster.Conf.BackupResticMountTag, cluster, "mount")
	mountOpt.Path = filterResticAbsolutePaths(splitResticPurgeFilterValues(cluster.Conf.BackupResticMountPath), cluster)
	if templates := parseResticMountPathTemplates(cluster.Conf.BackupResticMountPathTemplate); len(templates) > 0 {
		mountOpt.PathTemplate = templates
	}
	if timeTemplate := strings.TrimSpace(cluster.Conf.BackupResticMountTimeTemplate); timeTemplate != "" {
		mountOpt.TimeTemplate = timeTemplate
	}

	return mountOpt, meta, nil
}

func (cluster *Cluster) sanitizeAndValidateResticMountOptions(mountOpt *backupmgr.ResticMountOption, meta resticMountOptionMeta) error {
	if cluster == nil || mountOpt == nil {
		return fmt.Errorf("restic mount options are nil")
	}
	if mountOpt.TargetDir == "" {
		return fmt.Errorf("restic mount target dir is empty")
	}

	cleaned := filepath.Clean(mountOpt.TargetDir)
	if cleaned != mountOpt.TargetDir {
		cluster.LogModulePrintf(cluster.Conf.Verbose,
			config.ConstLogModRestic,
			config.LvlWarn,
			"Sanitized restic mount target dir (%s): %s -> %s", meta.targetDirSource, mountOpt.TargetDir, cleaned)
		mountOpt.TargetDir = cleaned
	}
	if !filepath.IsAbs(mountOpt.TargetDir) {
		return fmt.Errorf("restic mount target dir must be absolute: %s", mountOpt.TargetDir)
	}
	if meta.targetDirSource == "default" && meta.mountDirSource == "default" {
		base := filepath.Clean(filepath.Join(cluster.WorkingDir, resticDefaultMountSubdir))
		rel, relErr := filepath.Rel(base, mountOpt.TargetDir)
		if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			mountErr := fmt.Errorf("default restic mount dir %s escapes base %s", mountOpt.TargetDir, base)
			if relErr != nil {
				mountErr = fmt.Errorf("failed to resolve default restic mount dir %s under base %s: %w", mountOpt.TargetDir, base, relErr)
			}
			return mountErr
		}
	}

	if err := mountOpt.Validate(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlErr, "Invalid restic mount options: %s", err)
		return err
	}

	return nil
}

var resticTagTemplateKeySet = map[string]struct{}{
	"tenant":      {},
	"cluster":     {},
	"engine":      {},
	"version":     {},
	"backup-type": {},
	"backup-tool": {},
	"method":      {},
}

var resticKeepTagTemplateKeySet = map[string]struct{}{
	"tenant":  {},
	"cluster": {},
}

var resticTagTemplatePattern = regexp.MustCompile(`\{([^}]+)\}`)

func normalizeResticTagCategory(value string) string {
	normalized := strings.ToLower(strings.TrimSpace(value))
	normalized = strings.ReplaceAll(normalized, "_", "-")
	normalized = strings.ReplaceAll(normalized, " ", "-")
	return normalized
}

func parseResticTagTemplates(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}

	parts := splitResticTagTemplates(value)
	templates := make([]string, 0, len(parts))
	seen := make(map[string]struct{})
	for _, part := range parts {
		template := strings.TrimSpace(part)
		if template == "" {
			continue
		}
		if _, ok := seen[template]; ok {
			continue
		}
		seen[template] = struct{}{}
		templates = append(templates, template)
	}
	return templates
}

func parseResticKeepTagTemplates(value string, cluster *Cluster) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}

	parts, hadUnmatched := splitResticKeepTagTemplates(value)
	if hadUnmatched && cluster != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Ignoring restic keep-tag with unmatched quotes in %q", value)
	}
	templates := make([]string, 0, len(parts))
	seen := make(map[string]struct{})
	for _, part := range parts {
		template := strings.TrimSpace(part)
		if template == "" {
			continue
		}
		if _, ok := seen[template]; ok {
			continue
		}
		seen[template] = struct{}{}
		templates = append(templates, template)
	}
	return templates
}

func parseResticTagFilterValues(value string, cluster *Cluster, scope string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}

	parts, hadUnmatched := splitResticTagFilterValues(value)
	if hadUnmatched && cluster != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
			"Ignoring restic %s tag filter with unmatched quotes in %q", scope, value)
	}
	values := make([]string, 0, len(parts))
	seen := make(map[string]struct{})
	for _, part := range parts {
		candidate := strings.TrimSpace(part)
		if candidate == "" {
			continue
		}
		if literal, ok := unquoteResticTagLiteral(candidate); ok {
			candidate = strings.TrimSpace(literal)
		}
		if candidate == "" {
			continue
		}
		if _, ok := seen[candidate]; ok {
			continue
		}
		seen[candidate] = struct{}{}
		values = append(values, candidate)
	}
	return values
}

func splitResticTagTemplates(value string) []string {
	var parts []string
	var current strings.Builder
	var quote rune
	escaped := false

	for _, r := range value {
		if quote != 0 {
			if quote == '"' && !escaped && r == '\\' {
				escaped = true
				current.WriteRune(r)
				continue
			}
			if quote == '"' && escaped {
				current.WriteRune(r)
				escaped = false
				continue
			}
			if r == quote {
				quote = 0
			}
			current.WriteRune(r)
			continue
		}

		switch r {
		case '"', '\'':
			quote = r
			current.WriteRune(r)
		case ',':
			parts = append(parts, current.String())
			current.Reset()
		default:
			current.WriteRune(r)
		}
	}

	if current.Len() > 0 || strings.HasSuffix(value, ",") {
		parts = append(parts, current.String())
	}

	return parts
}

func splitResticKeepTagTemplates(value string) ([]string, bool) {
	return splitResticSpaceSeparatedValues(value)
}

func splitResticTagFilterValues(value string) ([]string, bool) {
	return splitResticSpaceSeparatedValues(value)
}

func splitResticSpaceSeparatedValues(value string) ([]string, bool) {
	parts := make([]string, 0)
	var current strings.Builder
	var quote rune
	escaped := false
	hadUnmatched := false

	for _, r := range value {
		if quote != 0 {
			if quote == '"' && !escaped && r == '\\' {
				escaped = true
				current.WriteRune(r)
				continue
			}
			if quote == '"' && escaped {
				current.WriteRune(r)
				escaped = false
				continue
			}
			if r == quote {
				quote = 0
			}
			current.WriteRune(r)
			continue
		}

		switch r {
		case '"', '\'':
			quote = r
			current.WriteRune(r)
		case ' ', '\t', '\n', '\r':
			if current.Len() > 0 {
				parts = append(parts, current.String())
				current.Reset()
			}
		default:
			current.WriteRune(r)
		}
	}

	if quote != 0 {
		hadUnmatched = true
	} else if current.Len() > 0 {
		parts = append(parts, current.String())
	}

	return parts, hadUnmatched
}

// splitResticPurgeFilterValues splits host/path filters on commas and whitespace.
func splitResticPurgeFilterValues(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	parts := strings.FieldsFunc(value, func(r rune) bool {
		switch r {
		case ',', ' ', '\t', '\n', '\r':
			return true
		default:
			return false
		}
	})
	if len(parts) == 0 {
		return nil
	}
	return parts
}

func filterResticAbsolutePaths(values []string, cluster *Cluster) []string {
	if len(values) == 0 {
		return nil
	}
	filtered := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		if !filepath.IsAbs(trimmed) {
			if cluster != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Ignoring restic purge path (not absolute): %s", trimmed)
			}
			continue
		}
		filtered = append(filtered, trimmed)
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

func validateResticKeepTagTemplatesStrict(value string) error {
	if strings.TrimSpace(value) == "" {
		return nil
	}

	_, hadUnmatched := splitResticKeepTagTemplates(value)
	if hadUnmatched {
		return fmt.Errorf("restic keep-tag has unmatched quotes")
	}
	return nil
}

func isQuotedResticTagLiteral(value string) bool {
	if len(value) < 2 {
		return false
	}
	first := value[0]
	last := value[len(value)-1]
	return (first == '"' && last == '"') || (first == '\'' && last == '\'')
}

func unquoteResticTagLiteral(value string) (string, bool) {
	if !isQuotedResticTagLiteral(value) {
		return value, false
	}

	quote := value[0]
	raw := value[1 : len(value)-1]
	if quote == '\'' {
		// Single quotes preserve content literally (no escape processing).
		return raw, true
	}

	var b strings.Builder
	b.Grow(len(raw))
	escaped := false
	for _, r := range raw {
		if escaped {
			b.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' {
			escaped = true
			continue
		}
		b.WriteRune(r)
	}
	if escaped {
		b.WriteRune('\\')
	}
	// Double quotes allow \\ and \" escapes (backslash only affects the next rune).
	return b.String(), true
}

func renderResticTagTemplate(template string, values map[string]string, cluster *Cluster) (string, bool) {
	trimmed := strings.TrimSpace(template)
	if trimmed == "" {
		return "", false
	}

	if literal, ok := unquoteResticTagLiteral(trimmed); ok {
		literal = strings.TrimSpace(literal)
		if literal == "" {
			return "", false
		}
		return literal, true
	}

	if prefix, suffix, ok := strings.Cut(trimmed, ":"); ok && strings.TrimSpace(suffix) == "" {
		key := normalizeResticTagCategory(prefix)
		if key != "" {
			if _, ok := resticTagTemplateKeySet[key]; ok {
				value := strings.TrimSpace(values[key])
				if value == "" {
					return "", false
				}
				return key + ":" + value, true
			}
		}
	}

	matches := resticTagTemplatePattern.FindAllStringSubmatch(trimmed, -1)
	if len(matches) == 0 {
		if strings.Contains(trimmed, ":") {
			return trimmed, true
		}
		key := normalizeResticTagCategory(trimmed)
		if _, ok := resticTagTemplateKeySet[key]; ok {
			value := strings.TrimSpace(values[key])
			if value == "" {
				return "", false
			}
			return value, true
		}
		if cluster != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Unknown restic tag template %q", trimmed)
		}
		return trimmed, true
	}

	rendered := trimmed
	for _, match := range matches {
		raw := match[1]
		key := normalizeResticTagCategory(raw)
		if key == "" {
			if cluster != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Invalid restic tag template %q", template)
			}
			return "", false
		}
		if _, ok := resticTagTemplateKeySet[key]; !ok {
			if cluster != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Unknown restic tag template key %q in %q", raw, template)
			}
			return "", false
		}
		value := strings.TrimSpace(values[key])
		if value == "" {
			return "", false
		}
		rendered = strings.ReplaceAll(rendered, "{"+raw+"}", value)
	}

	rendered = strings.TrimSpace(rendered)
	if rendered == "" {
		return "", false
	}
	return rendered, true
}

func renderResticKeepTagTemplate(template string, values map[string]string, cluster *Cluster) (string, bool) {
	trimmed := strings.TrimSpace(template)
	if trimmed == "" {
		return "", false
	}

	if literal, ok := unquoteResticTagLiteral(trimmed); ok {
		literal = strings.TrimSpace(literal)
		if literal == "" {
			return "", false
		}
		return literal, true
	}

	if prefix, suffix, ok := strings.Cut(trimmed, ":"); ok && strings.TrimSpace(suffix) == "" {
		key := normalizeResticTagCategory(prefix)
		if key != "" {
			if _, ok := resticKeepTagTemplateKeySet[key]; ok {
				value := strings.TrimSpace(values[key])
				if value == "" {
					return "", false
				}
				return key + ":" + value, true
			}
		}
	}

	matches := resticTagTemplatePattern.FindAllStringSubmatch(trimmed, -1)
	if len(matches) == 0 {
		return trimmed, true
	}

	rendered := trimmed
	for _, match := range matches {
		raw := match[1]
		key := normalizeResticTagCategory(raw)
		if key == "" {
			if cluster != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Invalid restic keep-tag template %q", template)
			}
			return "", false
		}
		if _, ok := resticKeepTagTemplateKeySet[key]; !ok {
			if cluster != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Unsupported restic keep-tag template key %q in %q", raw, template)
			}
			return "", false
		}
		value := strings.TrimSpace(values[key])
		if value == "" {
			return "", false
		}
		rendered = strings.ReplaceAll(rendered, "{"+raw+"}", value)
	}

	rendered = strings.TrimSpace(rendered)
	if rendered == "" {
		return "", false
	}
	return rendered, true
}

func (server *ServerMonitor) BuildResticTags(backupType, backupTool string, meta *backupmgr.BackupMetadata) []string {
	cluster := server.ClusterGroup
	tagValues := map[string]string{
		"tenant":      cluster.Conf.Cloud18GitUser,
		"cluster":     cluster.Name,
		"engine":      server.DBVersion.Flavor,
		"version":     server.DBVersion.ToString(),
		"backup-type": backupType,
		"backup-tool": backupTool,
		"method":      strings.TrimSpace(backupType),
	}

	templates := parseResticTagTemplates(cluster.Conf.BackupResticTags)
	tagSet := make(map[string]struct{})
	tags := make([]string, 0, len(templates)+3)
	for _, template := range templates {
		// a "line" saved from an older default renders nothing: backups have no line (#2091)
		if normalizeResticTagCategory(strings.Trim(template, "{}:")) == "line" {
			continue
		}
		rendered, ok := renderResticTagTemplate(template, tagValues, cluster)
		if !ok || strings.TrimSpace(rendered) == "" {
			continue
		}
		if _, exists := tagSet[rendered]; exists {
			continue
		}
		tagSet[rendered] = struct{}{}
		tags = append(tags, rendered)
	}
	required := []string{}
	for _, tag := range required {
		if strings.HasSuffix(tag, ":") {
			continue
		}
		if _, exists := tagSet[tag]; exists {
			continue
		}
		tagSet[tag] = struct{}{}
		tags = append(tags, tag)
	}
	return tags
}

func (cluster *Cluster) ResticModifyQueue(moveType string, taskID, cmpID int) error {
	if !cluster.Conf.BackupRestic {
		return nil
	}

	if cluster.ResticManager == nil {
		cluster.StartResticManager()
	}

	return cluster.ResticManager.MoveTask(moveType, taskID, cmpID)
}

func (cluster *Cluster) ResticCancelTask(taskId int) error {
	// No need to add wait since it will be checked each monitor loop
	if !cluster.Conf.BackupRestic {
		return nil
	}

	if cluster.ResticManager == nil {
		cluster.StartResticManager()
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Cancelling restic task ID %d", taskId)

	cluster.ResticManager.CancelTask(taskId)

	return nil
}

func (cluster *Cluster) ResticClearQueue() error {
	// No need to add wait since it will be checked each monitor loop
	if !cluster.Conf.BackupRestic {
		return nil
	}

	if cluster.ResticManager == nil {
		cluster.StartResticManager()
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Clearing pending restic tasks from queue. Total tasks: %d", len(cluster.ResticManager.TaskQueue))

	cluster.ResticManager.ClearQueue()

	return nil
}

// ResticRunQueue starts processing the restic task queue
func (cluster *Cluster) ResticRunQueue() {

	if !cluster.Conf.BackupRestic {
		return
	}

	if cluster.ResticManager == nil {
		cluster.StartResticManager()
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Starting restic task queue processing. Total tasks: %d", len(cluster.ResticManager.TaskQueue))
	cluster.ResticManager.ResumeWorker()
	cluster.IsResticQueuePaused = false
}

// ResticPauseQueue pauses the next restic task queue processing
func (cluster *Cluster) ResticPauseQueue() {
	// No need to add wait since it will be checked each monitor loop
	if !cluster.Conf.BackupRestic {
		return
	}

	if cluster.ResticManager == nil {
		cluster.StartResticManager()
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Pausing restic task queue processing")
	cluster.ResticManager.PauseWorker()
	cluster.IsResticQueuePaused = true
}

func (cluster *Cluster) UpdateDiskStat(dirpath string) error {
	diskstat, err := disk.Usage(dirpath)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error getting disk usage for dir %s: %s", dirpath, err)
		return err
	}

	if diskstat == nil {
		err := fmt.Errorf("disk usage is nil for %s", dirpath)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error getting disk usage for dir %s: %s", dirpath, err)
		return err
	}

	cluster.DiskStatManager.UpdateStat(dirpath, diskstat)

	return nil
}

// TODO: Restic password change
func (cluster *Cluster) ChangeResticRepoPassword(newpass string) error {
	if !cluster.Conf.BackupRestic {
		return fmt.Errorf("Restic backup is not enabled")
	}

	if newpass == "" {
		return fmt.Errorf("New password is empty")
	}

	if newpass == cluster.Conf.GetDecryptedValue("backup-restic-password") {
		return fmt.Errorf("New password is the same as the current one")
	}

	// the new password must be storable before the repository gets its key: a refused change (no
	// encryption key, F9) would leave the repository on a password the config does not hold
	if err := cluster.CredentialChain().CanSet("backup-restic-password"); err != nil {
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlInfo, "Changing restic password for cluster %s", cluster.Name)

	if err := cluster.ReloadResticEnv(); err != nil {
		return fmt.Errorf("invalid restic configuration: %w", err)
	}

	keylist, err := cluster.ResticManager.GetRepoKeyList()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlErr, "Failed to list restic keys: %s", err)
		return err
	}

	keylen := len(keylist)
	if keylen == 0 {
		return fmt.Errorf("No keys found in the restic repository")
	}

	oldkeyid := ""
	for _, key := range keylist {
		if key.Current {
			oldkeyid = key.Id
			break
		}
	}

	if _, err := os.Stat(cluster.ResticManager.GetCacheDirPath()); os.IsNotExist(err) {
		err := os.MkdirAll(cluster.ResticManager.GetCacheDirPath(), os.ModePerm)
		if err != nil {
			return fmt.Errorf("Error creating restic cache directory: %s", err)
		}

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlInfo, "Restic cache directory created: %s", cluster.ResticManager.GetCacheDirPath())
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlInfo, "Adding new key to restic repository")

	newpassfile := filepath.Join(cluster.ResticManager.GetCacheDirPath(), "newpass.txt")
	err = os.WriteFile(newpassfile, []byte(newpass), 0600)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlErr, "Failed to write new password file: %s", err)
		return fmt.Errorf("failed to write new password file: %w", err)
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlInfo, "Temporary password file created: %s", newpassfile)

	defer func() {
		if _, err := os.Stat(newpassfile); err == nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlInfo, "Removing temporary password file")
			err := os.Remove(newpassfile)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlErr, "Failed to remove temporary password file: %s", err)
			}
		}
	}()

	err = cluster.ResticManager.AddRepoKey(newpassfile)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlErr, "Failed to add new key to restic repository: %s", err)
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlInfo, "New key added to restic repository successfully. Saving new password.")

	// Save new password in configuration
	if err := cluster.SetResticPassword(newpass); err != nil {
		// the old key stays in the repository: the old password, still the config's, opens it
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlErr, "New restic password not saved, the old key is kept in the repository: %s", err)
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlInfo, "New restic password saved in configuration successfully. Removing old key from repository using new password.")

	// Reload env with new password
	if err := cluster.ReloadResticEnv(); err != nil {
		return fmt.Errorf("invalid restic configuration after password change: %w", err)
	}

	// Remove old key using new password
	err = cluster.ResticManager.RemoveRepoKey(oldkeyid)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlErr, "Failed to remove old key from restic repository: %s", err)
		return nil
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModRestic, config.LvlInfo, "Restic password changed successfully. New key added and old key removed.")

	return nil
}

func (cluster *Cluster) normalizeSplitDumpOutputDir(destination *ServerMonitor, outputDir string) (string, error) {
	if destination == nil {
		return "", fmt.Errorf("splitdump destination is nil")
	}

	trimmedOutputDir := strings.TrimSpace(outputDir)
	if trimmedOutputDir == "" {
		trimmedOutputDir = filepath.Join(destination.GetMyBackupDirectory(), "splitdump")
	}

	baseDir := filepath.Clean(destination.GetMyBackupDirectory())
	baseDirAbs, err := filepath.Abs(baseDir)
	if err != nil {
		return "", fmt.Errorf("failed to resolve backup directory %s: %w", baseDir, err)
	}

	cleanOutputDir := filepath.Clean(trimmedOutputDir)
	if cleanOutputDir == "." || cleanOutputDir == string(filepath.Separator) {
		return "", fmt.Errorf("invalid splitdump output dir: %s", outputDir)
	}
	if !filepath.IsAbs(cleanOutputDir) {
		cleanOutputDir = filepath.Join(baseDirAbs, cleanOutputDir)
	}
	outputDirAbs, err := filepath.Abs(cleanOutputDir)
	if err != nil {
		return "", fmt.Errorf("failed to resolve splitdump output dir %s: %w", cleanOutputDir, err)
	}
	if outputDirAbs == baseDirAbs {
		return "", fmt.Errorf("splitdump output dir must be a subdirectory of %s", baseDirAbs)
	}

	defaultOutputDir := filepath.Join(baseDirAbs, "splitdump")
	// with backup-encryption the dump is written to the staging folder <dest>.partial
	// (prepareBackupStaging) and encrypted from there: the name rule applies to <dest>
	namedDir := outputDirAbs
	if cluster.Conf != nil && cluster.Conf.BackupEncryption {
		namedDir = strings.TrimSuffix(outputDirAbs, partialSuffixForCleanup)
	}
	outputBase := filepath.Base(namedDir)
	if namedDir != defaultOutputDir {
		if !strings.HasPrefix(outputBase, "splitdump.") {
			return "", fmt.Errorf("splitdump output dir must be %s or %s.<timestamp>", defaultOutputDir, defaultOutputDir)
		}
		suffix := strings.TrimPrefix(outputBase, "splitdump.")
		if suffix == "" || !splitDumpTimestampRegex.MatchString(suffix) {
			return "", fmt.Errorf("splitdump output dir must be %s or %s.<timestamp>", defaultOutputDir, defaultOutputDir)
		}
	}

	resolvedBaseDir, err := filepath.EvalSymlinks(baseDirAbs)
	if err != nil {
		if os.IsNotExist(err) {
			// Allow missing base dir; it may be created later during splitdump.
			parentDir := filepath.Dir(baseDirAbs)
			resolvedParentDir, parentErr := filepath.EvalSymlinks(parentDir)
			if parentErr != nil {
				return "", fmt.Errorf("failed to resolve backup directory parent %s: %w", parentDir, parentErr)
			}
			resolvedBaseDir = filepath.Join(resolvedParentDir, filepath.Base(baseDirAbs))
		} else {
			return "", fmt.Errorf("failed to resolve backup directory %s: %w", baseDirAbs, err)
		}
	}
	resolvedOutputDir, err := filepath.EvalSymlinks(outputDirAbs)
	if err != nil {
		if os.IsNotExist(err) {
			parentDir := filepath.Dir(outputDirAbs)
			resolvedParentDir, parentErr := filepath.EvalSymlinks(parentDir)
			if parentErr != nil {
				return "", fmt.Errorf("failed to resolve splitdump output dir parent %s: %w", parentDir, parentErr)
			}
			resolvedOutputDir = filepath.Join(resolvedParentDir, filepath.Base(outputDirAbs))
		} else {
			return "", fmt.Errorf("failed to resolve splitdump output dir %s: %w", outputDirAbs, err)
		}
	}
	rel, err := filepath.Rel(resolvedBaseDir, resolvedOutputDir)
	if err != nil {
		return "", fmt.Errorf("failed to resolve splitdump output dir %s relative to %s: %w", outputDirAbs, baseDirAbs, err)
	}
	if rel == "." {
		return "", fmt.Errorf("splitdump output dir must be a subdirectory of %s", baseDirAbs)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("splitdump output dir %s is outside backup directory %s", outputDirAbs, baseDirAbs)
	}

	return outputDirAbs, nil
}

func (cluster *Cluster) SplitDumpWithCli(ctx context.Context, destination *ServerMonitor, outputDir string, allowRotate bool, stdin io.Reader, stdout, stderr io.Writer) error {
	if cluster == nil || cluster.Conf == nil {
		return fmt.Errorf("cluster config is nil")
	}
	if destination == nil {
		return fmt.Errorf("splitdump destination is nil")
	}
	if stdin == nil {
		return fmt.Errorf("splitdump stdin is nil")
	}
	if stdout == nil {
		return fmt.Errorf("splitdump stdout is nil")
	}
	if stderr == nil {
		return fmt.Errorf("splitdump stderr is nil")
	}
	resolvedOutputDir, err := cluster.normalizeSplitDumpOutputDir(destination, outputDir)
	if err != nil {
		return err
	}
	outputDir = resolvedOutputDir

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
		"Starting splitdump for server %s to %s", destination.URL, outputDir)

	// Get CLI path and verify it's executable
	cliPath := cluster.GetReplicationManagerCliPath()
	if resolvedPath, err := exec.LookPath(cliPath); err == nil {
		cliPath = resolvedPath
	}
	if info, err := os.Stat(cliPath); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr,
			"replication-manager-cli not found at %s: %v", cliPath, err)
		return fmt.Errorf("replication-manager-cli not found at %s: %w", cliPath, err)
	} else if info.Mode().Perm()&0111 == 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr,
			"replication-manager-cli is not executable: %s", cliPath)
		return fmt.Errorf("replication-manager-cli is not executable: %s", cliPath)
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlDbg,
		"Using replication-manager-cli at %s", cliPath)

	info, err := os.Stat(outputDir)
	switch {
	case os.IsNotExist(err):
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
			"Creating splitdump output directory %s", outputDir)
		if err := os.MkdirAll(outputDir, os.ModePerm); err != nil {
			return fmt.Errorf("failed to create splitdump output dir %s: %w", outputDir, err)
		}
	case err != nil:
		return fmt.Errorf("failed to stat splitdump output dir %s: %w", outputDir, err)
	case !info.IsDir():
		return fmt.Errorf("splitdump output path is not a directory: %s", outputDir)
	default:
		entries, err := os.ReadDir(outputDir)
		if err != nil {
			return fmt.Errorf("failed to read splitdump output dir %s: %w", outputDir, err)
		}
		if len(entries) > 0 {
			if allowRotate {
				rotatedDir := fmt.Sprintf("%s.old.%d", outputDir, time.Now().UnixNano())
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
					"Rotating existing splitdump directory to %s", rotatedDir)
				if err := os.Rename(outputDir, rotatedDir); err != nil {
					return fmt.Errorf("failed to rotate splitdump output dir %s to %s: %w", outputDir, rotatedDir, err)
				}
			} else {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
					"Removing existing splitdump directory %s before backup", outputDir)
				if err := os.RemoveAll(outputDir); err != nil {
					return fmt.Errorf("failed to remove splitdump output dir %s: %w", outputDir, err)
				}
			}
			if err := os.MkdirAll(outputDir, os.ModePerm); err != nil {
				return fmt.Errorf("failed to recreate splitdump output dir %s: %w", outputDir, err)
			}
		}
	}

	// Use parent context for cancellation control
	// If caller wants a timeout, they should pass context.WithTimeout
	args := []string{"splitdump", "--outputdir", outputDir}
	// The per-table files follow the dump's compression level (compress-backups-compression-level)
	// through parallel pgzip; the stdlib writer held the whole dump at one core (#1892).
	args = append(args, "--compression-level", strconv.Itoa(cluster.getSanitizedCompressionLevel(config.ConstLogModTask)))
	trimmedFileSize := strings.TrimSpace(cluster.Conf.BackupSplitdumpFileSize)
	if trimmedFileSize != "" {
		if sizeBytes, err := splitdump.ParseSizeBytes(trimmedFileSize); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
				"Invalid backup-splitdump-file-size %q, using default sharding: %v", trimmedFileSize, err)
		} else {
			args = append(args, "--stream-size-max", trimmedFileSize)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
				"Splitdump file size set to %q (%d bytes)", trimmedFileSize, sizeBytes)
		}
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlDbg,
		"Executing splitdump command: %s %s", cliPath, strings.Join(args, " "))

	cmd := exec.CommandContext(ctx, cliPath, args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr,
				"Splitdump cancelled due to timeout or cancellation")
			return fmt.Errorf("splitdump cancelled: %w", err)
		} else if errors.Is(err, context.Canceled) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn,
				"Splitdump cancelled by parent context")
			return fmt.Errorf("splitdump cancelled: %w", err)
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr,
			"Splitdump command failed: %v", err)
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo,
		"Splitdump completed successfully for server %s", destination.URL)
	return nil
}

func (cluster *Cluster) CheckBackupToolVersions() {
	bcksrv := cluster.GetBackupServer()
	if bcksrv == nil {
		bcksrv = cluster.GetMaster()
		if bcksrv == nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "No backup server or master server found for cluster %s", cluster.Name)
			return
		}
	}

	cluster.CheckLogicalBackupToolVersion(bcksrv)
	cluster.CheckPhysicalBackupToolVersion(bcksrv)
}

// CheckBackupServerDumpClient runs CheckDumpClientCompatibility on the server the logical
// backup is taken from: it only compares the versions already known, so it runs %30 and a
// misconfigured client is reported soon after a start, not after the hourly tool refresh.
func (cluster *Cluster) CheckBackupServerDumpClient() {
	bcksrv := cluster.GetBackupServer()
	if bcksrv == nil {
		bcksrv = cluster.GetMaster()
	}
	cluster.CheckDumpClientCompatibility(bcksrv)
}

// CheckDumpClientCompatibility warns (WARN0247) when the cluster's local dump client can not
// back up the server: a backup with it fails at its first statement, or records no GTID.
// Not checked when the dump runs on the DB node, with the node's own client.
func (cluster *Cluster) CheckDumpClientCompatibility(server *ServerMonitor) {
	if server == nil || server.DBVersion == nil || cluster.Conf.BackupLogicalType != config.ConstBackupLogicalTypeMysqldump || server.mysqldumpExecRemote() {
		return
	}
	client := cluster.VersionsMap.Get("client-dump")
	if why := dumpClientIncompatibility(client, server.DBVersion); why != "" {
		cluster.SetState("WARN0247", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0247"], client.ToString(), cluster.GetMysqlDumpPath(), server.DBVersion.ToString(), why), ErrFrom: "CHECK", ServerUrl: server.URL})
	} else if cluster.IsInErrorState("WARN0247", server.URL) {
		cluster.GetStateMachine().DeleteState(fmt.Sprintf("WARN0247@%s", server.URL))
	}
}

// dumpClientIncompatibility is why a dump client can not back up a server, empty when it can.
// Only the cases seen failing: a MariaDB client for MySQL/Percona (no GTID_PURGED, MySQL 8.4
// not dumpable), an 8.0 client for 8.4 (SHOW MASTER STATUS, removed in 8.4), an 8.4 client
// for 8.0 (SHOW BINARY LOG STATUS, unknown to 8.0). An 8.4 client dumps 5.7.
func dumpClientIncompatibility(client, server *version.Version) string {
	if client == nil || server == nil || !server.IsMySQLOrPercona() {
		return ""
	}
	switch {
	case client.IsMariaDB():
		return "a MariaDB client writes no GTID_PURGED and can not dump MySQL 8.4: set backup-mysqldump-path to a MySQL client"
	case !client.IsMySQLOrPercona():
		return ""
	case server.GreaterEqual("8.2") && !client.GreaterEqual("8.2"):
		return "this client sends SHOW MASTER STATUS, removed in MySQL 8.4: set backup-mysqldump-path to an 8.4 client"
	case server.GreaterEqual("8.0") && !server.GreaterEqual("8.2") && client.GreaterEqual("8.2"):
		return "this client sends SHOW BINARY LOG STATUS, unknown to MySQL 8.0: set backup-mysqldump-path to an 8.0 client"
	}
	return ""
}

func (cluster *Cluster) CheckLogicalBackupToolVersion(server *ServerMonitor) error {
	if server == nil {
		return fmt.Errorf("Server is nil")
	}

	_, logical := server.GetLatestMeta("logical")
	if logical != nil {
		v, _ := cluster.GetToolsVersion(logical.BackupTool)
		if v != nil && logical.BackupToolVersion != "" {
			backupv, _ := version.NewVersionFromString(logical.BackupTool, logical.BackupToolVersion)
			if v.ToInt(2) != backupv.ToInt(2) { // Major and minor version must match
				cluster.SetState("WARN0156", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0156"], v.ToString(), logical.BackupToolVersion), ErrFrom: "CHECK", ServerUrl: server.URL})
				return fmt.Errorf("Node %s backup tool version is not compatible with restore version", server.URL)
			} else if cluster.IsInErrorState("WARN0156", server.URL) {
				// Remove state if version is now correct
				cluster.GetStateMachine().DeleteState(fmt.Sprintf("WARN0156@%s", server.URL))
			}
		}
	}
	return nil
}

func (cluster *Cluster) CheckPhysicalBackupToolVersion(server *ServerMonitor) error {
	if server == nil {
		return fmt.Errorf("Server is nil")
	}

	_, physical := server.GetLatestMeta("physical")
	if physical != nil {
		v, _ := cluster.GetToolsVersion(physical.BackupTool)
		if v != nil && physical.BackupToolVersion != "" {
			backupv, _ := version.NewVersionFromString(physical.BackupTool, physical.BackupToolVersion)
			if v.ToInt(2) != backupv.ToInt(2) { // Major and minor version must match
				cluster.SetState("WARN0157", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0157"], v.ToString(), physical.BackupToolVersion), ErrFrom: "CHECK", ServerUrl: server.URL})
				return fmt.Errorf("Node %s backup tool version is not same with restore version", server.URL)
			} else if cluster.IsInErrorState("WARN0157", server.URL) {
				// Remove state if version is now correct
				cluster.GetStateMachine().DeleteState(fmt.Sprintf("WARN0157@%s", server.URL))
			}
		}
	}
	return nil
}

// getSanitizedCompressionLevel validates and returns a safe compression level (1-9).
// If the configured value is out of range, it logs a warning and returns the default (6).
func (cluster *Cluster) getSanitizedCompressionLevel(logModule int) int {
	level := cluster.Conf.CompressBackupsCompressionLevel
	if level < 1 || level > 9 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, logModule, config.LvlWarn,
			"compress-backups-compression-level value %d is out of range (1-9), using default 6", level)
		return 6 // Default to standard compression
	}
	return level
}

// getSanitizedParallelBlocks validates and returns safe parallel blocks (1-32).
// If the configured value is <= 0, it returns the default (16) for performance.
// If the configured value is > 32, it logs a warning and caps to 32.
func (cluster *Cluster) getSanitizedParallelBlocks(logModule int) int {
	blocks := cluster.Conf.CompressBackupsParallelBlocks
	if blocks <= 0 {
		return 16 // Default for SST/restore performance
	}
	if blocks > 32 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, logModule, config.LvlWarn,
			"compress-backups-parallel-blocks value %d exceeds maximum 32, capping to 32", blocks)
		return 32 // Cap at maximum safe value
	}
	return blocks
}

// getSanitizedDecompressBufferSize returns a safe pgzip decompression block size.
// If the configured value is <= 0, it falls back to SSTSendBuffer, then 250000.
func (cluster *Cluster) getSanitizedDecompressBufferSize(logModule int) int {
	blockSize := cluster.Conf.CompressBackupsDecompressBufferSize
	if blockSize > 0 {
		return blockSize
	}
	if cluster.Conf.SSTSendBuffer > 0 {
		return cluster.Conf.SSTSendBuffer
	}
	return 250000
}
