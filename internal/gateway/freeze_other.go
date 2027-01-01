//go:build !linux

package gateway

func freezeSystemStats() (ioPressure, memInfo string) {
	return "", ""
}

func freezeSelfStatsSnapshot() (freezeSelfStats, bool) {
	return freezeSelfStats{}, false
}
