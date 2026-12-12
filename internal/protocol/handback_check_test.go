package protocol

import (
	"strings"
	"testing"
)

func TestHandbackCheckValidate(t *testing.T) {
	for _, bad := range []HandbackCheck{
		{Status: "ok"},
		{Status: HandbackCheckFailed, ExitCode: 300},
		{Status: HandbackCheckPassed, DurationMS: -1},
		{Status: HandbackCheckPassed, OutputTail: strings.Repeat("x", MaxHandbackCheckOutputBytes+1)},
		{Status: HandbackCheckPassed, OutputTail: "bad\xff"},
	} {
		if err := bad.Validate(); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	good := HandbackCheck{Status: HandbackCheckFailed, ExitCode: 2, DurationMS: 1, OutputTail: "x"}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
}
