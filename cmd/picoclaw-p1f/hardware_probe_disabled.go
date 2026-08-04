//go:build p1f_minimal && !p1f_hardware_probe

package main

import "io"

func registerHardwareProbeFlags() {}

func runHardwareProbeIfRequested(io.Writer) (bool, error) {
	return false, nil
}
