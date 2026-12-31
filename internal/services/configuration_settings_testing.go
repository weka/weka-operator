package services

// ResetSettingsForTest returns the process-wide settings to their never-resolved state. Tests only: settings resolved
// by one test otherwise stay in place for every later test in the same package binary. It is not in a _test.go file
// because the callers are other packages' tests, which do not compile this package's test files.
func ResetSettingsForTest() {
	settings.lock.Lock()
	defer settings.lock.Unlock()

	settings.resolved = ConfigurationSettings{}
	settings.lastErr = nil
	settings.ready = make(chan struct{})
	settings.attempted = make(chan struct{})
}
