package toolcatalog

import (
	"strings"
	"testing"
)

// Agents read these texts, and the owner has no Desk (decision 0196). A
// mention makes them wait on it.
func TestNoToolTextMentionsADesk(t *testing.T) {
	for _, role := range []Role{RoleAgent, RoleWorker, RoleCTO, RoleBot} {
		for _, tool := range ForRole(role) {
			for field, text := range map[string]string{
				"description":      tool.Description,
				"input schema":     string(tool.InputSchema),
				"output schema":    string(tool.OutputSchema),
				"CTO input schema": string(tool.CTOInputSchema),
			} {
				// "desktop" is a different word.
				if strings.Contains(strings.ReplaceAll(strings.ToLower(text), "desktop", ""), "desk") {
					t.Errorf("%s %s for role %s mentions a Desk", tool.Name, field, role)
				}
			}
		}
	}
}
