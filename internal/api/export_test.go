package api

// EnableTestPrincipal grants the legacy fixture identity without relying on Gin mode.
func EnableTestPrincipal() func() {
	resetAuthenticationFailures()
	previous := testPrincipal.Swap(&Principal{TenantID: "default", Admin: true, ActorID: "test-default"})
	return func() { testPrincipal.Store(previous) }
}

func resetAuthenticationFailures() {
	authFailures.Lock()
	authFailures.clients = make(map[string]authFailureBucket)
	authFailures.Unlock()
}
