package config

import "testing"

// TestLicencePaidFeaturesStopped: the open point of #2525 is off (today's behaviour): an expired
// licence keeps the enterprise plugins of an enterprise plan.
func TestLicencePaidFeaturesStopped(t *testing.T) {
	conf := &Config{LicencePlan: "support", LicenceExpired: true}
	if conf.LicencePaidFeaturesStopped() != LicenceExpiredStopsPaidFeatures {
		t.Fatalf("LicencePaidFeaturesStopped = %v with the decision %v", conf.LicencePaidFeaturesStopped(), LicenceExpiredStopsPaidFeatures)
	}
	if conf.EnterprisePluginsPlan() == LicenceExpiredStopsPaidFeatures {
		t.Fatalf("EnterprisePluginsPlan = %v after the grace with the decision %v", conf.EnterprisePluginsPlan(), LicenceExpiredStopsPaidFeatures)
	}
	conf.LicenceExpired = false
	if conf.LicencePaidFeaturesStopped() || !conf.EnterprisePluginsPlan() {
		t.Fatal("a licence in date stops the paid features")
	}
}
