package toolcatalog

import (
	"encoding/json"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
)

// An older daemon or gateway answers without tags and reserved: the two fields
// came later than the machine row. The schema keeps them optional so that
// answer still validates, while a machine that sends them validates too.
func TestMachineRowTagsAndReservedAreOptional(t *testing.T) {
	tool, ok := toolNamed("agent_machines_find")
	if !ok {
		t.Fatal("missing tool")
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(tool.OutputSchema, &schema); err != nil {
		t.Fatal(err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, machine string }{
		{"without tags and reserved", `{"id":"test","name":"test","online":true,"version":"test","harnesses":[],"sessions_online":0,"workers_running":0}`},
		{"with tags and reserved", `{"id":"test","name":"test","online":true,"version":"test","harnesses":[],"sessions_online":0,"workers_running":0,"tags":["gpu"],"reserved":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output any
			if err := json.Unmarshal([]byte(`{"items":[`+tc.machine+`],"total":1,"machine":`+tc.machine+`}`), &output); err != nil {
				t.Fatal(err)
			}
			if err := resolved.Validate(output); err != nil {
				t.Fatalf("%s does not validate: %v", tc.name, err)
			}
		})
	}
}
