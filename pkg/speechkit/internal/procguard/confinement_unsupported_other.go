//go:build !linux && !windows && !darwin

package procguard

import "os/exec"

func adoptConfined(*exec.Cmd) error { return ErrNetworkConfinementRequired }
func shutdownConfined()             {}
