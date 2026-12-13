package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestCTORetiredWindowScene(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		t.Run(fmt.Sprintf("%dx%d", size[0], size[1]), func(t *testing.T) {
			m := ctoPart8Model(size[0], size[1], "Atlas")
			m.focus = focusCTO
			view := m.testView()
			if strings.Contains(ansi.Strip(view), "drive 30m") {
				t.Fatal("retired drive hint")
			}
			golden(t, fmt.Sprintf("cto_retired_open_%dx%d", size[0], size[1]), view)
			t.Logf("open: focus CTO at %dx%d\n%s", size[0], size[1], ansi.Strip(view))
			next, cmd := m.ctoKey(tea.KeyPressMsg{Text: "w", Code: 'w'})
			if cmd != nil {
				t.Fatal("retired key scheduled a command")
			}
			t.Logf("type w: retired key leaves CTO visible at %dx%d\n%s", size[0], size[1], ansi.Strip(next.(Model).testView()))
			if next.(Model).testView() != view {
				t.Fatal("retired key changed the screen")
			}
		})
	}
}
