package daemon

// parseProcArgs2Exe returns the executable path in the buffer that macOS gives
// for sysctl kern.procargs2.<pid>: the first string after the argument count.
// The kernel resolved it when the program started, so it names the real file
// even when argv[0] is a short name (see parseProcArgs2 for the layout).
func parseProcArgs2Exe(buf []byte) string {
	if len(buf) < 4 {
		return ""
	}
	rest := buf[4:]
	for i, b := range rest {
		if b == 0 {
			return string(rest[:i])
		}
	}
	return "" // the kernel cut the path
}
