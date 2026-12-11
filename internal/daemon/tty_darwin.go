//go:build darwin

package daemon

// processHasTerminal says whether pid has a controlling terminal. A process
// without one cannot show a session to a person, so its mode is unknown.
func processHasTerminal(pid int) bool {
	if kp, _ := kinfoProc(pid); kp != nil {
		return kp.Eproc.Tdev > 0
	}
	return false
}
