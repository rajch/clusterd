package cmd

import "runtime"

// Platform int32 values mirror the proto Platform enum.
// Defined here to avoid importing the proto package in the CLI.
const (
	platformUnspecified   int32 = 0
	platformLinuxKVM      int32 = 1
	platformWindowsHyperV int32 = 2
)

// platformInt returns the Platform enum value for the current OS.
func platformInt() int32 {
	switch runtime.GOOS {
	case "linux":
		return platformLinuxKVM
	case "windows":
		return platformWindowsHyperV
	default:
		return platformUnspecified
	}
}
