package daemon

import "testing"

// The executable path is the string after the argument count, before the
// padding and argv. A cut or short buffer gives "".
func TestParseProcArgs2Exe(t *testing.T) {
	buf := append([]byte{1, 0, 0, 0}, "/opt/homebrew/bin/opencode\x00\x00\x00opencode\x00HOME=/x\x00"...)
	if got := parseProcArgs2Exe(buf); got != "/opt/homebrew/bin/opencode" {
		t.Fatalf("exe %q", got)
	}
	for _, b := range [][]byte{nil, {1, 0, 0}, {1, 0, 0, 0}, buf[:12]} {
		if got := parseProcArgs2Exe(b); got != "" {
			t.Errorf("%q gave %q", b, got)
		}
	}
}
