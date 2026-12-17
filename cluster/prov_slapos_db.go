package cluster

func (cluster *Cluster) SlapOSProvisionDatabaseService(s *ServerMonitor) error {
	s.SetProvisionCookie()
	// not needeed cause state cookie tracking generic method to all orchestrator
	return nil
}

func (cluster *Cluster) SlapOSUnprovisionDatabaseService(s *ServerMonitor) error {
	s.SetUnprovisionCookie()
	// not needeed cause state cookie tracking generic method to all orchestrator
	return nil

}

func (cluster *Cluster) SlapOSStopDatabaseService(s *ServerMonitor) error {
	s.Shutdown()
	return nil
}

func (cluster *Cluster) SlapOSStartDatabaseService(s *ServerMonitor) error {
	//	s.JobServerRestart()
	s.SetWaitStartCookie()
	return nil
}
