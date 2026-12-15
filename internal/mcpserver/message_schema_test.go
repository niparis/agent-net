package mcpserver

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
)

func TestMessageOutputSchemaCoversOperatorFields(t *testing.T) {
	name := "agent_messages_find"
	value := roMessagesFindOut{
		Items:   []roMessageRow{{DeliveryDetail: "waiting for recipient"}},
		Message: &roMessageDetail{DeliveryDetail: "waiting for recipient"},
	}
	spec := roCatalogTool(t, name)
	var schema jsonschema.Schema
	if err := json.Unmarshal(spec.OutputSchema, &schema); err != nil {
		t.Fatal(err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var instance any
	if err := json.Unmarshal(raw, &instance); err != nil {
		t.Fatal(err)
	}
	if err := resolved.Validate(instance); err != nil {
		t.Errorf("output validation: %v", err)
	}

	var document struct {
		Defs map[string]struct{ Properties map[string]json.RawMessage } `json:"$defs"`
	}
	if err := json.Unmarshal(spec.OutputSchema, &document); err != nil {
		t.Fatal(err)
	}
	for _, typ := range []reflect.Type{reflect.TypeOf(roMessageRow{}), reflect.TypeOf(roMessageDetail{})} {
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			if !field.IsExported() {
				continue
			}
			key := strings.Split(field.Tag.Get("json"), ",")[0]
			if key == "-" {
				continue
			}
			if _, ok := document.Defs["Message"].Properties[key]; !ok {
				t.Errorf("Message schema missing operator field %s", key)
			}
		}
	}
}
