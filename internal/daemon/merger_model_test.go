package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"reflect"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// mergerPickDaemon is a daemon whose gateway knows one project and answers
// the role gate with a refusal, so a merger start stops at the gate and the
// test reads what the gate was asked.
func mergerPickDaemon(t *testing.T, asked *[]protocol.RolePickRequest) *Daemon {
	t.Helper()
	d := &Daemon{log: log.New(io.Discard, "", 0)}
	d.cfg.NodeID, d.cfg.Hostname = "node-1", "box"
	d.cfg.testGatewayCall = func(_ context.Context, typ string, params any) (json.RawMessage, bool, error) {
		switch typ {
		case "query.projects":
			raw, _ := json.Marshal(protocol.ProjectsResult{Projects: []protocol.ProjectView{{Name: "garden", NodeID: "node-1", Hostname: "box", Path: "/srv/garden"}}})
			return raw, true, nil
		case "query.machine_get":
			raw, _ := json.Marshal(protocol.MachineGetResult{Models: &protocol.MachineModelPage{Items: []protocol.MachineModelRow{{Harness: "claude", ID: "claude-sonnet-5-5"}, {Harness: "codex", ID: "gpt-fake"}}}})
			return raw, true, nil
		case "worker.role.pick":
			*asked = append(*asked, params.(protocol.RolePickRequest))
			raw, _ := json.Marshal(protocol.RolePickResult{Refused: "claude-sonnet-5-5 is not signed in"})
			return raw, true, nil
		}
		return nil, false, nil
	}
	return d
}

func TestMergerStartAsksGateForNamedModelOnly(t *testing.T) {
	for _, tc := range []struct {
		name  string
		args  string
		want  []protocol.RoleModel
		error string
	}{
		{"named", `{"project":"garden","model":"claude-sonnet-5-5"}`, []protocol.RoleModel{{Harness: "claude", Model: "claude-sonnet-5-5"}}, "merger model: claude-sonnet-5-5 is not signed in"},
		{"setting", `{"project":"garden"}`, nil, "merger model: claude-sonnet-5-5 is not signed in"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked []protocol.RolePickRequest
			d := mergerPickDaemon(t, &asked)
			ctx := context.WithValue(context.Background(), ctoActorKey{}, "cto")
			_, err := d.executeCTOAction(ctx, "merger_start", json.RawMessage(tc.args))
			if err == nil || err.Error() != tc.error || strings.Contains(err.Error(), "\n") {
				t.Fatalf("err = %v, want %q", err, tc.error)
			}
			if len(asked) != 1 || asked[0].Role != protocol.RoleMerger || !reflect.DeepEqual(asked[0].Candidates, tc.want) {
				t.Fatalf("gate asked %+v, want candidates %+v", asked, tc.want)
			}
		})
	}
}

func TestNamedStartModelHarness(t *testing.T) {
	for _, action := range []string{"merger_start", "session_start"} {
		for _, harness := range []string{"", "claude"} {
			t.Run(action+"/"+harness, func(t *testing.T) {
				var asked []protocol.RolePickRequest
				d := mergerPickDaemon(t, &asked)
				base := d.cfg.testGatewayCall
				d.cfg.testGatewayCall = func(ctx context.Context, typ string, params any) (json.RawMessage, bool, error) {
					if typ == "worker.role.pick" {
						pick := params.(protocol.RolePickRequest)
						if pick.Candidates[0].Harness != "codex" {
							t.Errorf("harness = %q, want codex", pick.Candidates[0].Harness)
						}
						return nil, true, errors.New("selected codex")
					}
					return base(ctx, typ, params)
				}
				p := protocol.SessionStartRequest{Project: "garden", Harness: harness, Model: "gpt-fake"}
				if action == "session_start" {
					p.MCPServers = protocol.MCPApprove
				}
				raw, _ := json.Marshal(p)
				_, err := d.executeCTOAction(context.Background(), action, raw)
				want := "codex"
				if action == "session_start" && harness == "" {
					want = "mcp_servers applies to Claude Code sessions only"
				}
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("error = %v, want codex", err)
				}
			})
		}
	}
}

func TestNamedModelHarnessCatalogFallback(t *testing.T) {
	for _, tc := range []struct{ name, harness, model, want, wantError string }{
		{"effort", "", "gpt-fake:medium", "codex", ""},
		{"explicit effort", "codex", "gpt-fake:medium", "codex", ""},
		{"effort mismatch", "claude", "gpt-fake:medium", "", "codex"},
		{"unlisted explicit", "codex", "unlisted:medium", "codex", ""},
		{"unlisted default", "", "unlisted", "claude", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked []protocol.RolePickRequest
			d := mergerPickDaemon(t, &asked)
			got, err := d.namedModelHarness(t.Context(), "node-1", tc.harness, tc.model)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("got %q, %v; want error naming %s", got, err, tc.wantError)
				}
			} else if err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
