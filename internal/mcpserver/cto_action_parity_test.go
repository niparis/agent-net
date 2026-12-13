package mcpserver

import (
	"encoding/json"
	"testing"

	"github.com/niparis/agent-net/internal/toolcatalog"
)

func ctoSchemaProperties(t *testing.T, tool toolcatalog.Tool) map[string]map[string]any {
	t.Helper()
	var schema struct {
		Properties map[string]map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
		t.Fatalf("%s: %v", tool.Name, err)
	}
	return schema.Properties
}

func ctoSchemaEnum(t *testing.T, props map[string]map[string]any, field string) []string {
	t.Helper()
	list, _ := props[field]["enum"].([]any)
	out := make([]string, 0, len(list))
	for _, item := range list {
		value, _ := item.(string)
		out = append(out, value)
	}
	return out
}

// TestCTOActionSpecsMatchCatalog is the parity guard: the action, area and kind
// enums the catalog advertises must be exactly the routed actions, and every
// field and value an action accepts must exist in its catalog schema.
func TestCTOActionSpecsMatchCatalog(t *testing.T) {
	specs := CTOActionSpecs()
	seen := map[string]bool{}
	concretes := map[string]bool{}
	for _, spec := range specs {
		key := spec.Tool + " " + spec.Action
		if seen[key] {
			t.Errorf("duplicate action %s", key)
		}
		seen[key] = true
		if concretes[spec.Concrete] {
			t.Errorf("concrete call %s is routed twice", spec.Concrete)
		}
		concretes[spec.Concrete] = true
		if spec.Field != CTOActionField(spec.Tool) {
			t.Errorf("%s: field %q, want %q", key, spec.Field, CTOActionField(spec.Tool))
		}
		if spec.Class != CTOActionMinor && spec.Class != CTOActionOwnerOnly {
			t.Errorf("%s: class %q", key, spec.Class)
		}
		for _, name := range spec.Required {
			found := false
			for _, field := range spec.Fields {
				found = found || field == name
			}
			if !found {
				t.Errorf("%s: required %q is not an allowed field", key, name)
			}
		}
	}

	for _, tool := range toolcatalog.ForRole(toolcatalog.RoleCTO) {
		field := CTOActionField(tool.Name)
		if field == "" {
			continue
		}
		props := ctoSchemaProperties(t, tool)
		var want []string
		for _, spec := range specs {
			if spec.Tool == tool.Name && !spec.Hidden {
				want = append(want, spec.Action)
			}
		}
		got := ctoSchemaEnum(t, props, field)
		if len(got) != len(want) {
			t.Errorf("%s.%s enum = %v, want %v", tool.Name, field, got, want)
			continue
		}
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("%s.%s enum = %v, want %v", tool.Name, field, got, want)
				break
			}
		}
		for _, spec := range specs {
			if spec.Tool != tool.Name || spec.Hidden {
				continue
			}
			fields := append([]string(nil), spec.Fields...)
			fields = append(fields, spec.Required...)
			for name := range spec.Enums {
				fields = append(fields, name)
			}
			checked := map[string]bool{}
			for _, name := range fields {
				if checked[name] {
					continue
				}
				checked[name] = true
				if _, ok := props[name]; !ok {
					t.Errorf("%s action %q accepts %q, which the schema does not list", tool.Name, spec.Action, name)
					continue
				}
				values := ctoSchemaEnum(t, props, name)
				for _, value := range spec.Enums[name] {
					found := len(values) == 0
					for _, advertised := range values {
						found = found || advertised == value
					}
					if !found {
						t.Errorf("%s.%s enum lacks %q, which action %q accepts (schema %v)", tool.Name, name, value, spec.Action, values)
					}
				}
			}
		}
	}
}
