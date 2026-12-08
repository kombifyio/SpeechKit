//go:build linux

package voiceagent

// ServiceHTTPUsageReporter is the hosted accounting reporter. Standalone
// builds have no hosted accounting service and never construct one
// (buildVoiceUsageReporter refuses the service auth mode); the type exists so
// the shared handler can tell a hosted reporter from the generic bearer one.
type ServiceHTTPUsageReporter struct {
	*HTTPUsageReporter
}
