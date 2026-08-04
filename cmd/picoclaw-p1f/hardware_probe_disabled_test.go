//go:build p1f_minimal && !p1f_hardware_probe

package main

import (
	"bytes"
	"flag"
	"testing"
)

func TestHardwareProbeIsAbsentFromProductionBuild(t *testing.T) {
	previous := flag.CommandLine
	flag.CommandLine = flag.NewFlagSet("production", flag.ContinueOnError)
	defer func() { flag.CommandLine = previous }()

	registerHardwareProbeFlags()
	if flag.Lookup("hardware-probe") != nil || flag.Lookup("hardware-probe-action") != nil {
		t.Fatal("production build registered hardware probe flags")
	}
	var output bytes.Buffer
	handled, err := runHardwareProbeIfRequested(&output)
	if err != nil || handled || output.Len() != 0 {
		t.Fatalf("handled=%t err=%v output=%q", handled, err, output.String())
	}
}
