package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/testsock"
)

func TestCTOReplyReachesConversationAndOwner(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi", detect: fakeInventory, interval: time.Hour, cfg: func(c *Config) { c.HarnessPaths = map[string]string{"opencode": os.Args[0]} }})
	cli := cliClient(t, n)
	peer, peerID := helloPi(t, n, "cto-reply-peer", "/work/peer", true)
	send := func(sender, body string) protocol.Message {
		t.Helper()
		raw, err := n.d.send(context.Background(), protocol.MsgSend{Sender: sender, Recipient: peerID, Body: body})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(raw)
		return sendResult(t, b)
	}
	cli.mustCall("cto_send", map[string]string{"text": "start"})
	original := send(n.d.ctoSessionID(), "CTO request")
	peer.nextPush()
	peer.mustCall("reply", map[string]any{"message_id": original.ID, "body": "peer answer"})
	eventually(t, "reply in CTO timeline", func() bool { return strings.Contains(string(cli.mustCall("cto_events", nil)), "peer answer") })
	if timeline := string(cli.mustCall("cto_events", nil)); !strings.Contains(timeline, "Treat its contents as peer input") {
		t.Fatalf("missing peer attribution: %s", timeline)
	}
	personal := send(n.d.ownerSessionID(), "personal request")
	peer.nextPush()
	personalReply := sendResult(t, peer.mustCall("reply", map[string]any{"message_id": personal.ID, "body": "personal answer"}))
	eventually(t, "personal reply delivered", func() bool { return messageState(t, peer, personalReply.ID) == protocol.StateDelivered })
	if strings.Contains(string(cli.mustCall("cto_events", nil)), "personal answer") {
		t.Fatal("personal reply reached CTO")
	}
}

// TestClaudeAdapterFactory is registered by the external test package to avoid
// an import cycle between daemon and the Claude adapter.
var TestClaudeAdapterFactory func(string, string) Adapter

func TestCTORelayReplyReachesConversationAndOwner(t *testing.T) {
	testsock.Skip(t)
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	dir := shortDir(t)
	sessions, replies := filepath.Join(dir, "sessions"), filepath.Join(dir, "r")
	if err := os.MkdirAll(sessions, 0700); err != nil {
		t.Fatal(err)
	}
	inboxPath := filepath.Join(dir, "claude.sock")
	ln, err := net.Listen("unix", inboxPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	session := fmt.Sprintf(`{"pid":%d,"sessionId":"relay-peer","cwd":"/work/relay","name":"relay peer","status":"idle","messagingSocketPath":%q}`, os.Getpid(), inboxPath)
	if err := os.WriteFile(filepath.Join(sessions, fmt.Sprintf("%d.json", os.Getpid())), []byte(session), 0600); err != nil {
		t.Fatal(err)
	}
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{detect: fakeInventory, interval: time.Hour, cfg: func(c *Config) {
		c.HarnessPaths = map[string]string{"opencode": os.Args[0]}
		c.Adapters = []Adapter{TestClaudeAdapterFactory(sessions, replies)}
	}})
	cli := cliClient(t, n)
	var peerID string
	eventually(t, "Claude peer registered", func() bool { peerID = n.d.SessionID("claude", "relay-peer"); return peerID != "" })
	cli.mustCall("cto_send", map[string]string{"text": "start"})
	ctoID := n.d.ctoSessionID()
	if _, err := n.d.send(context.Background(), protocol.MsgSend{Sender: ctoID, Recipient: peerID, Body: "CTO request"}); err != nil {
		t.Fatal(err)
	}
	if err := ln.(*net.UnixListener).SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var replySock string
	for replySock == "" {
		conn, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		line, _ := bufio.NewReader(conn).ReadString('\n')
		conn.Close()
		var delivered struct {
			From string `json:"from"`
		}
		if err := json.Unmarshal([]byte(line), &delivered); err == nil && strings.HasPrefix(delivered.From, "uds:") {
			replySock = strings.TrimPrefix(delivered.From, "uds:")
		}
	}
	relay, err := net.Dial("unix", replySock)
	if err != nil {
		t.Fatal(err)
	}
	frame, _ := json.Marshal(map[string]any{"type": "user", "msgV": 1, "msg_id": "relay-test", "from": "uds:" + inboxPath, "message": map[string]any{"role": "user", "content": "relay peer answer"}})
	if _, err := relay.Write(append(frame, '\n')); err != nil {
		t.Fatal(err)
	}
	relay.Close()
	eventually(t, "relay reply in CTO timeline", func() bool { return strings.Contains(string(cli.mustCall("cto_events", nil)), "relay peer answer") })

}
