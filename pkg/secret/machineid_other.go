//go:build !linux && !windows && !darwin

package secret

func machineID() string           { return "" }
func nativeListDisks() []diskInfo { return nil }
