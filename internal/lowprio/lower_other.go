//go:build !linux && !darwin

package lowprio

func argv(bin string, args []string) (string, []string) { return bin, args }

func lowerPlatform(int, bool) {}
