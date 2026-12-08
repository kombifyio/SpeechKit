// Package procguard exposes the shared host child-process lifecycle and environment policy.
// Root SDK providers and x callers share one registry, priority setting and OS guard.
//
// Stability: Beta — API-checked; may change with a changelog callout.
package procguard

import (
	core "github.com/kombifyio/SpeechKit/pkg/speechkit/internal/procguard"
	"io"
	"os/exec"
)

var ErrUnsupportedPlatform = core.ErrUnsupportedPlatform
var ErrNetworkConfinementRequired = core.ErrNetworkConfinementRequired

func RequireSpeechConfinement() error          { return core.RequireSpeechConfinement() }
func Start(cmd *exec.Cmd) error                { return core.Start(cmd) }
func Run(cmd *exec.Cmd) error                  { return core.Run(cmd) }
func PrepareChildRead(path string) error       { return core.PrepareChildRead(path) }
func ForwardOutput(writer io.Writer) io.Writer { return core.ForwardOutput(writer) }

type Process = core.Process

func Prepare(cmd *exec.Cmd)                           { core.Prepare(cmd) }
func Adopt(cmd *exec.Cmd) error                       { return core.Adopt(cmd) }
func AdoptOrReport(cmd *exec.Cmd, report func(error)) { core.AdoptOrReport(cmd, report) }
func Shutdown()                                       { core.Shutdown() }
func Sweep(root string) (int, error)                  { return core.Sweep(root) }
func SetSidecarEnvDrop(names []string)                { core.SetSidecarEnvDrop(names) }
func HostSidecarEnv() []string                        { return core.HostSidecarEnv() }
func HostToolEnv(keep ...string) []string             { return core.HostToolEnv(keep...) }
func ToolEnv(environ, keep []string, drop ...string) []string {
	return core.ToolEnv(environ, keep, drop...)
}
func SidecarEnv(environ []string, drop ...string) []string { return core.SidecarEnv(environ, drop...) }
func SetSubprocessPriorityLowered(lowered bool)            { core.SetSubprocessPriorityLowered(lowered) }
func SubprocessPriorityLowered() bool                      { return core.SubprocessPriorityLowered() }
func BundleHelpersDir(exe string) string                   { return core.BundleHelpersDir(exe) }
func ConfigureHiddenProcess(cmd *exec.Cmd, lowered bool)   { core.ConfigureHiddenProcess(cmd, lowered) }
func ConfigureHiddenProcessRaised(cmd *exec.Cmd)           { core.ConfigureHiddenProcessRaised(cmd) }
